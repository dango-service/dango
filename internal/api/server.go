package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/catalogcache"
	"github.com/dango-service/dango/internal/config"
	jfconn "github.com/dango-service/dango/internal/connections/jellyfin"
	plexconn "github.com/dango-service/dango/internal/connections/plex"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/builtin"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/providers/registry"
	"github.com/dango-service/dango/web"
	"github.com/google/uuid"
)

var validUsernameRegex = regexp.MustCompile(`^[a-z0-9_-]{3,32}$`)

// Server encapsulates the HTTP API gateway and static web router.
type Server struct {
	cfg                   *config.Config
	db                    *database.DB
	mux                   *http.ServeMux
	authLimiter           *IPRateLimiter
	pinLimiter            *IPRateLimiter
	encKey                []byte
	plexSvc               *plexconn.Service
	jellyfinSvc           *jfconn.Service
	outboxRepo            *outbox.Repository
	outboxEngine          *outbox.Engine
	httpClient            *http.Client
	mappingsSvc           *mappings.Service
	catalogCache          *catalogcache.Store
	catalogCacheMu        sync.Mutex
	logBuf                *LogBuffer
	isPaused              atomic.Bool
	isDryRun              atomic.Bool
	posterCacheCleanupAt  atomic.Int64
	backgroundOnce        sync.Once
	backgroundWG          sync.WaitGroup
	backgroundTasksWG     sync.WaitGroup
	ratingsMu             sync.Mutex
	reviewResumeMu        sync.Mutex
	setupMu               sync.Mutex
	backupMu              sync.Mutex
	restorePending        atomic.Bool
	mappingRefreshRunning atomic.Bool
	catalogMetadataGate   *catalogMetadataGate
	consoleWriter         io.Writer
	providerRegistry      *registry.ProviderRegistry
	testScanPageBudget    int
	siloRequestGate       *siloRequestGate
	siloGateOnce          sync.Once
	clock                 func() time.Time
}

func (s *Server) now() time.Time {
	if s != nil && s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// NewServer initializes all API routes and embedded file servers.
func NewServer(cfg *config.Config, db *database.DB) *Server {
	encKey := crypto.DeriveKey(cfg.SecretKey)
	logBuf := NewLogBuffer(1000)
	logBuf.Add("INFO", "CORE", fmt.Sprintf("Dango daemon initialized (SQLite WAL path: %s)", cfg.DBPath))

	s := &Server{
		cfg:         cfg,
		db:          db,
		mux:         http.NewServeMux(),
		authLimiter: NewIPRateLimiter(10, time.Minute), // 10 attempts per minute
		pinLimiter:  NewIPRateLimiter(5, time.Minute),  // 5 PIN claim attempts per minute per IP
		encKey:      encKey,
		plexSvc:     plexconn.NewService("dango-sync-daemon"),
		jellyfinSvc: jfconn.NewService("dango-sync-daemon"),
		outboxRepo:  outbox.NewRepository(db.SQLDB()),
		httpClient:  &http.Client{Timeout: 15 * time.Second},
		mappingsSvc: mappings.NewService(cfg.DataDir, &http.Client{Timeout: 60 * time.Second}),
		logBuf:      logBuf,
		catalogMetadataGate: newCatalogMetadataGate(
			64,            // bound total queued and active metadata lookups across all users
			8,             // bound each user's queued and active metadata lookups
			2*time.Second, // keep AniList requests below typical public API rate limits
		),
	}
	if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
		s.Log("INFO", fmt.Sprintf("AniBridge/community mapping index loaded: %d entries from %q", s.mappingsSvc.Count(), cfg.DataDir))
	} else {
		s.Log("WARN", fmt.Sprintf("AniBridge/community mapping index is empty under %q; season remapping may require Review Queue", cfg.DataDir))
	}
	if raw, err := db.GetSetting(context.Background(), "sync_dry_run"); err == nil {
		s.isDryRun.Store(raw == "true")
	}
	if cfg != nil && strings.TrimSpace(cfg.DataDir) != "" {
		s.initCatalogCache(cfg.DataDir)
	}
	s.routes()
	return s
}

func (s *Server) initCatalogCache(dataDir string) *catalogcache.Store {
	if s == nil || strings.TrimSpace(dataDir) == "" {
		return nil
	}
	s.catalogCacheMu.Lock()
	defer s.catalogCacheMu.Unlock()
	if s.catalogCache != nil {
		return s.catalogCache
	}
	store, err := catalogcache.Open(filepath.Join(dataDir, "catalog_cache.db"))
	if err != nil {
		s.Log("WARN", fmt.Sprintf("Failed to open catalog_cache.db: %v", err))
		return nil
	}
	if s.db != nil {
		if migrated, err := store.MigrateLegacyPosters(context.Background(), s.db.SQLDB()); err == nil && migrated > 0 {
			s.Log("INFO", fmt.Sprintf("Migrated %d cached posters into catalog_cache.db", migrated))
		}
	}
	s.catalogCache = store
	return s.catalogCache
}

// CatalogCache returns the persistent catalog_cache.db store when a data directory is configured.
func (s *Server) CatalogCache() *catalogcache.Store {
	if s == nil {
		return nil
	}
	s.catalogCacheMu.Lock()
	existing := s.catalogCache
	s.catalogCacheMu.Unlock()
	if existing != nil {
		return existing
	}
	if s.cfg != nil && strings.TrimSpace(s.cfg.DataDir) != "" {
		return s.initCatalogCache(s.cfg.DataDir)
	}
	return nil
}

// Close releases background mapping and catalog cache database handles.
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	if s.authLimiter != nil {
		s.authLimiter.Close()
	}
	if s.pinLimiter != nil {
		s.pinLimiter.Close()
	}
	var errs []error
	if s.mappingsSvc != nil {
		if err := s.mappingsSvc.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	s.catalogCacheMu.Lock()
	cc := s.catalogCache
	s.catalogCache = nil
	s.catalogCacheMu.Unlock()
	if cc != nil {
		if err := cc.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// LogWriter returns an io.Writer that forwards logs into the daemon's in-memory ring buffer.
func (s *Server) LogWriter() io.Writer {
	if s.logBuf == nil {
		s.logBuf = NewLogBuffer(1000)
	}
	return &logWriter{buf: s.logBuf}
}

// Log records a structured message directly into the daemon log buffer.
// Supports both s.Log(lvl, msg) and s.Log(lvl, module, msg).
func (s *Server) Log(lvl string, args ...string) {
	if s.logBuf == nil {
		return
	}
	module := ""
	msg := ""
	if len(args) == 1 {
		msg = args[0]
	} else if len(args) >= 2 {
		module = args[0]
		msg = args[1]
	}
	s.logBuf.Add(lvl, module, msg)
	if s.consoleWriter != nil {
		now := time.Now().UTC().Format("2006-01-02 15:04:05")
		if module != "" {
			fmt.Fprintf(s.consoleWriter, "%s [%s] [%s] %s\n", now, lvl, module, msg)
		} else {
			fmt.Fprintf(s.consoleWriter, "%s [%s] %s\n", now, lvl, msg)
		}
	}
}

// SetConsoleWriter registers an output writer for live console logging.
func (s *Server) SetConsoleWriter(w io.Writer) {
	s.consoleWriter = w
}

// SetMappingsService sets or overrides the community mappings service.
func (s *Server) SetMappingsService(svc *mappings.Service) {
	if svc != nil {
		s.mappingsSvc = svc
	}
}

// SetProviderRegistry registers the central provider registry.
func (s *Server) SetProviderRegistry(reg *registry.ProviderRegistry) {
	s.providerRegistry = reg
	if s.outboxRepo != nil && reg != nil {
		s.outboxRepo.SetTrackerResolver(reg.ResolveTrackerID, reg.TrackerAliases())
	}
}

// ProviderRegistry returns the current registry or lazy-initializes a builtin registry.
func (s *Server) ProviderRegistry() *registry.ProviderRegistry {
	if s.providerRegistry != nil {
		return s.providerRegistry
	}
	reg := registry.New()
	modules, err := builtin.RegisterBuiltinTrackers(reg, s.db, s.encKey, s.liveHTTPClient(), s.mappingsSvc, nil, nil, nil, nil)
	if err != nil {
		s.Log("ERROR", fmt.Sprintf("register builtin trackers: %v", err))
	} else if modules != nil && modules.Catalog != nil {
		if cc := s.CatalogCache(); cc != nil {
			if sc, ok := modules.Catalog.(interface{ SetCacheStore(*catalogcache.Store) }); ok {
				sc.SetCacheStore(cc)
			}
		}
	}
	s.providerRegistry = reg
	if s.outboxRepo != nil {
		s.outboxRepo.SetTrackerResolver(reg.ResolveTrackerID, reg.TrackerAliases())
	}
	return s.providerRegistry
}

type liveServerTransport struct {
	server *Server
}

func (t liveServerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	transport := http.DefaultTransport
	if t.server != nil && t.server.httpClient != nil && t.server.httpClient.Transport != nil {
		transport = t.server.httpClient.Transport
	}
	if t.server != nil && req.Header.Get("X-Silo-Client") == "Dango" {
		return t.server.roundTripSilo(req, transport)
	}
	return transport.RoundTrip(req)
}

func (s *Server) liveHTTPClient() *http.Client {
	timeout := 15 * time.Second
	if s.httpClient != nil && s.httpClient.Timeout > 0 {
		timeout = s.httpClient.Timeout
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: liveServerTransport{server: s},
	}
}

// MappingsService returns the internal mappings service.
func (s *Server) MappingsService() *mappings.Service {
	return s.mappingsSvc
}

// SetHTTPClient overrides the internal HTTP client (primarily for deterministic unit testing).
func (s *Server) SetHTTPClient(client *http.Client) {
	if client != nil {
		s.httpClient = client
	}
}

// SetPlexService overrides the internal Plex connection service (primarily for testing).
func (s *Server) SetPlexService(svc *plexconn.Service) {
	if svc != nil {
		s.plexSvc = svc
	}
}

// SetJellyfinService overrides the internal Jellyfin connection service (primarily for testing).
func (s *Server) SetJellyfinService(svc *jfconn.Service) {
	if svc != nil {
		s.jellyfinSvc = svc
	}
}

// SetOutboxEngine connects the background processing engine to the API server.
func (s *Server) SetOutboxEngine(eng *outbox.Engine) {
	if eng != nil {
		s.outboxEngine = eng
		s.isPaused.Store(eng.IsPaused())
		if raw, err := s.db.GetSetting(context.Background(), "sync_dry_run"); err == nil && raw != "" {
			eng.SetDryRun(raw == "true")
		}
		s.isDryRun.Store(eng.IsDryRun())
	}
}

// ServeHTTP implements http.Handler with defensive security headers and auth context.
func (s *Server) basePath() string {
	if s.cfg == nil {
		return ""
	}
	return config.NormalizeBasePath(s.cfg.BasePath)
}

func injectBasePathHTML(data []byte, basePath string) []byte {
	if basePath == "" {
		return data
	}
	tag := []byte(fmt.Sprintf(`<head><meta name="dango-base-path" content="%s"><base href="%s/">`, basePath, basePath))
	if bytes.Contains(data, []byte("<head>")) {
		return bytes.Replace(data, []byte("<head>"), tag, 1)
	}
	return data
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Standard Defense-in-depth Security Headers
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; connect-src 'self';")

	if bp := s.basePath(); bp != "" {
		if r.URL.Path == bp {
			target := bp + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusPermanentRedirect)
			return
		}
		if !strings.HasPrefix(r.URL.Path, bp+"/") {
			http.NotFound(w, r)
			return
		}
		r = r.Clone(r.Context())
		r.URL.Path = strings.TrimPrefix(r.URL.Path, bp)
		if r.URL.Path == "" {
			r.URL.Path = "/"
		}
		if r.URL.RawPath != "" {
			r.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, bp)
			if r.URL.RawPath == "" {
				r.URL.RawPath = "/"
			}
		}
	}

	ctx := r.Context()

	if s.restorePending.Load() && r.URL.Path != "/api/v1/health" {
		writeError(w, http.StatusServiceUnavailable, "Database restored; restart Dango to resume")
		return
	}

	var token string
	var fromQuery bool
	// PIN claim authenticates solely via the single-use PIN in the request body,
	// so ignore ambient cookies or stale Bearer tokens when re-pairing a device.
	if r.URL.Path != "/api/v1/auth/pin/claim" {
		if cookie, err := r.Cookie(auth.SessionCookieName); err == nil && cookie.Value != "" {
			token = cookie.Value
		} else if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
			token = strings.TrimPrefix(authHeader, "Bearer ")
		} else if apiKey := r.Header.Get("X-API-Key"); apiKey != "" {
			token = apiKey
		} else if apiQueryTokenAllowed(r.URL.Path) {
			if qToken := r.URL.Query().Get("token"); qToken != "" {
				token = qToken
				fromQuery = true
			} else if qKey := r.URL.Query().Get("api_key"); qKey != "" {
				token = qKey
				fromQuery = true
			}
		}
	}

	if token != "" {
		tokenHash := auth.HashToken(token)
		var sess *model.UserSession
		if !fromQuery {
			if sRow, err := s.db.GetSession(ctx, tokenHash); err == nil && sRow != nil {
				sess = sRow
			}
		}
		if sess != nil {
			u, err := s.db.GetUserByID(ctx, sess.UserID)
			if err == nil && u != nil && u.Enabled {
				ctx = withUser(ctx, u)
				ctx = withAuthKind(ctx, authKindSession)
			}
		} else {
			// Check if token belongs to an active personal API token
			u, err := s.db.GetUserByTokenHash(ctx, tokenHash)
			if err == nil && u != nil && u.Enabled {
				ctx = withUser(ctx, u)
				ctx = withAuthKind(ctx, authKindAPIToken)
				ctx = withAPITokenHash(ctx, tokenHash)
				_ = s.db.TouchUserToken(ctx, tokenHash)
			}
		}
	}

	if AuthKindFromContext(ctx) == authKindSession &&
		strings.HasPrefix(r.URL.Path, "/api/") &&
		r.Method != http.MethodGet &&
		r.Method != http.MethodHead &&
		r.Method != http.MethodOptions &&
		!sameOriginSessionMutation(r) {
		drainRequestBody(r)
		writeError(w, http.StatusForbidden, "Cross-origin session request blocked")
		return
	}

	if u := UserFromContext(ctx); u != nil && u.MustChangePassword && strings.HasPrefix(r.URL.Path, "/api/") {
		allowed := (r.Method == http.MethodGet && r.URL.Path == "/api/v1/auth/me") ||
			(r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/login") ||
			(r.Method == http.MethodPost && r.URL.Path == "/api/v1/user/password") ||
			(r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/logout")
		if !allowed {
			writeError(w, http.StatusForbidden, "Password change required before accessing this resource")
			return
		}
	}

	if AuthKindFromContext(ctx) == authKindAPIToken &&
		!(s.cfg != nil && s.cfg.DevMode) &&
		strings.HasPrefix(r.URL.Path, "/api/") {
		isRead := r.Method == http.MethodGet || r.Method == http.MethodHead
		if isRead && !apiTokenReadAllowed(r.URL.Path) {
			drainRequestBody(r)
			writeError(w, http.StatusForbidden, "API tokens cannot access integration credentials or admin endpoints unless DANGO_DEV_MODE=true")
			return
		}
		if !isRead && r.Method != http.MethodOptions && !apiTokenMutationAllowed(r.URL.Path) {
			drainRequestBody(r)
			writeError(w, http.StatusForbidden, "API tokens cannot modify settings, routing, policies, or connections unless DANGO_DEV_MODE=true")
			return
		}
	}

	s.mux.ServeHTTP(w, r.WithContext(ctx))
	// Handlers that reject a request early (for example 403) leave its body
	// unread. Closing a connection with unread bytes makes the kernel send a
	// TCP RST that can discard the buffered error response, so drain it here
	// before net/http flushes the reply.
	drainRequestBody(r)
}

func drainRequestBody(r *http.Request) {
	if r != nil && r.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64*1024))
	}
}

func apiQueryTokenAllowed(path string) bool {
	switch path {
	case "/api/v1/webhook/reading",
		"/api/v1/webhooks/reading",
		"/api/v1/scrobble",
		"/api/v1/scrobble/reading":
		return true
	}
	return false
}

func sameOriginSessionMutation(r *http.Request) bool {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs == "cross-site" {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	if origin == "null" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	if strings.EqualFold(parsed.Host, strings.TrimSpace(r.Host)) {
		return true
	}
	if xfHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfHost != "" {
		first := strings.TrimSpace(strings.Split(xfHost, ",")[0])
		if first != "" && strings.EqualFold(parsed.Host, first) {
			return true
		}
	}
	return false
}

func apiTokenReadAllowed(path string) bool {
	switch path {
	case "/api/v1/status",
		"/api/v1/auth/me",
		"/api/v1/integrations/sync-options",
		"/api/v1/providers",
		"/api/v1/library",
		"/api/v1/events",
		"/api/v1/review",
		"/api/v1/overrides",
		"/api/v1/sync/routing",
		"/api/v1/rating-policies",
		"/api/v1/rating-conflicts":
		return true
	}
	return strings.HasPrefix(path, "/api/v1/library/") ||
		strings.HasPrefix(path, "/api/v1/events/") ||
		strings.HasPrefix(path, "/api/v1/poster/") ||
		strings.HasPrefix(path, "/api/v1/covers/")
}

func apiTokenMutationAllowed(path string) bool {
	switch path {
	case "/api/v1/scrobble",
		"/api/v1/scrobble/reading",
		"/api/v1/webhook/reading",
		"/api/v1/webhooks/reading",
		"/api/v1/catalog/resolve",
		"/api/v1/rating-parts",
		"/api/v1/rating-groups",
		"/api/v1/sync/watchlist":
		return true
	}
	return strings.HasPrefix(path, "/api/v1/library/") ||
		strings.HasPrefix(path, "/api/v1/rating-groups/") ||
		strings.HasPrefix(path, "/api/v1/rating-conflicts/")
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/v1/rating-policies", s.handleRatingPolicies)
	s.mux.HandleFunc("PUT /api/v1/rating-policies", s.handleRatingPolicies)
	s.mux.HandleFunc("POST /api/v1/rating-groups", s.handleRatingGroupSave)
	s.mux.HandleFunc("POST /api/v1/rating-groups/{id}/{action}", s.handleRatingGroupAction)
	s.mux.HandleFunc("POST /api/v1/rating-conflicts/{id}", s.handleRatingConflict)
	s.mux.HandleFunc("GET /api/v1/rating-conflicts", s.handleRatingConflicts)
	s.mux.HandleFunc("POST /api/v1/rating-parts", s.handleLocalRatingPart)
	// API Endpoints
	s.mux.HandleFunc("POST /api/v1/setup", s.handleSetup)
	s.mux.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/v1/auth/me", s.handleMe)
	s.mux.HandleFunc("PUT /api/v1/user/preferences", s.handleUserPreferences)
	s.mux.HandleFunc("GET /api/v1/system/backups", s.handleBackupsList)
	s.mux.HandleFunc("POST /api/v1/system/backups", s.handleBackupCreate)
	s.mux.HandleFunc("GET /api/v1/system/backups/{name}/download", s.handleBackupDownload)
	s.mux.HandleFunc("DELETE /api/v1/system/backups/{name}", s.handleBackupDelete)
	s.mux.HandleFunc("POST /api/v1/system/backups/restore", s.handleBackupRestore)
	s.mux.HandleFunc("GET /api/v1/system/update", s.handleUpdateCheck)
	s.mux.HandleFunc("GET /api/v1/users", s.handleUsersList)
	s.mux.HandleFunc("POST /api/v1/user/profile", s.handleUserProfile)
	s.mux.HandleFunc("POST /api/v1/user/password", s.handleUserPassword)

	// Admin User Management
	s.mux.HandleFunc("GET /api/v1/admin/users", s.handleAdminUsersList)
	s.mux.HandleFunc("POST /api/v1/admin/users", s.handleAdminUserCreate)
	s.mux.HandleFunc("POST /api/v1/admin/users/{username}/plex-home", s.handleLinkPlexHome)
	s.mux.HandleFunc("PUT /api/v1/admin/users/{username}", s.handleAdminUserUpdate)
	s.mux.HandleFunc("POST /api/v1/admin/users/{username}/toggle-status", s.handleAdminUserToggleStatus)
	s.mux.HandleFunc("POST /api/v1/admin/users/{username}/reset-password", s.handleAdminUserResetPassword)
	s.mux.HandleFunc("DELETE /api/v1/admin/users/{username}", s.handleAdminUserDelete)

	s.mux.HandleFunc("GET /api/v1/status", s.handleStatus)

	// Events & Timeline
	s.mux.HandleFunc("GET /api/v1/events", s.handleEvents)
	s.mux.HandleFunc("GET /api/v1/events/{id}", s.handleEventDetail)
	s.mux.HandleFunc("POST /api/v1/events/{id}/retry", s.handleEventRetry)
	s.mux.HandleFunc("POST /api/v1/events/{id}/undo", s.handleEventUndo)
	s.mux.HandleFunc("POST /api/v1/events/{id}/resync", s.handleEventResync)
	s.mux.HandleFunc("DELETE /api/v1/events/{id}", s.handleEventDelete)

	s.mux.HandleFunc("GET /api/v1/integrations", s.handleIntegrations)
	s.mux.HandleFunc("POST /api/v1/integrations/plex", s.handlePlexSaveSettings)
	s.mux.HandleFunc("POST /api/v1/integrations/plex/pin", s.handlePlexCreatePIN)
	s.mux.HandleFunc("GET /api/v1/integrations/plex/pin/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "Use POST to check a Plex PIN")
	})
	s.mux.HandleFunc("POST /api/v1/integrations/plex/pin/{id}", s.handlePlexCheckPIN)
	s.mux.HandleFunc("GET /api/v1/integrations/plex/servers", s.handlePlexServers)
	s.mux.HandleFunc("POST /api/v1/integrations/plex/servers", s.handlePlexServers)
	s.mux.HandleFunc("GET /api/v1/integrations/plex/libraries", s.handlePlexLibraries)
	s.mux.HandleFunc("POST /api/v1/integrations/plex/libraries", s.handlePlexLibraries)
	s.mux.HandleFunc("POST /api/v1/integrations/plex/test", s.handlePlexTest)
	s.mux.HandleFunc("GET /api/v1/integrations/plex/users", s.handlePlexUsers)
	s.mux.HandleFunc("POST /api/v1/integrations/plex/users", s.handlePlexUsers)
	s.mux.HandleFunc("POST /api/v1/integrations/plex/disconnect", s.handlePlexDisconnect)
	s.mux.HandleFunc("POST /api/v1/webhooks/plex/{secret}", s.handlePlexWebhook)
	s.mux.HandleFunc("GET /api/v1/integrations/profiles", s.handleProfiles)

	// User Personal Plex Profile Link
	s.mux.HandleFunc("GET /api/v1/user/plex/status", s.handleUserPlexStatus)
	s.mux.HandleFunc("POST /api/v1/user/plex/pin", s.handlePlexCreatePIN)
	s.mux.HandleFunc("POST /api/v1/user/plex/claim", s.handleUserPlexClaim)
	s.mux.HandleFunc("POST /api/v1/user/plex/disconnect", s.handlePlexDisconnect)
	s.mux.HandleFunc("POST /api/v1/integrations/jellyfin/connect", s.handleJellyfinConnect)
	s.mux.HandleFunc("GET /api/v1/integrations/jellyfin/libraries", s.handleJellyfinLibraries)
	s.mux.HandleFunc("POST /api/v1/integrations/jellyfin/libraries", s.handleJellyfinSelectLibraries)
	s.mux.HandleFunc("POST /api/v1/integrations/jellyfin/disconnect", s.handleJellyfinDisconnect)
	s.mux.HandleFunc("POST /api/v1/integrations/silo/connect", s.handleSiloConnect)
	s.mux.HandleFunc("GET /api/v1/integrations/silo/status", s.handleSiloStatus)
	s.mux.HandleFunc("GET /api/v1/integrations/silo/test", s.handleSiloTest)
	s.mux.HandleFunc("GET /api/v1/integrations/jellyfin/test", s.handleJellyfinTest)
	s.mux.HandleFunc("GET /api/v1/integrations/silo/libraries", s.handleSiloLibraries)
	s.mux.HandleFunc("POST /api/v1/integrations/silo/libraries", s.handleSiloLibraries)
	s.mux.HandleFunc("POST /api/v1/integrations/silo/disconnect", s.handleSiloDisconnect)
	s.mux.HandleFunc("POST /api/v1/webhooks/jellyfin/{secret}", s.handleJellyfinWebhook)
	s.mux.HandleFunc("POST /api/v1/integrations/oauth-direct-token", s.handleOAuthDirectToken)
	s.mux.HandleFunc("POST /api/v1/integrations/oauth-url", s.handleOAuthURL)
	s.mux.HandleFunc("POST /api/v1/integrations/oauth-exchange", s.handleOAuthExchange)
	s.mux.HandleFunc("GET /api/v1/integrations/oauth-callback", s.handleOAuthCallback)
	s.mux.HandleFunc("POST /api/v1/integrations/disconnect", s.handleGenericDisconnect)
	s.mux.HandleFunc("GET /api/v1/integrations/sync-options", s.handleSyncOptions)
	s.mux.HandleFunc("POST /api/v1/integrations/sync-options", s.handleSyncOptions)
	s.mux.HandleFunc("GET /api/v1/providers", s.handleProviders)

	// Media Library (Anime, Series, Reading)
	s.mux.HandleFunc("GET /api/v1/library", s.handleLibraryList)
	s.mux.HandleFunc("GET /api/v1/library/stats", s.handleLibraryStats)
	s.mux.HandleFunc("POST /api/v1/sync/watchlist", s.handleWatchlistSync)
	s.mux.HandleFunc("GET /api/v1/library/{id}", s.handleLibraryItemDetail)
	s.mux.HandleFunc("PUT /api/v1/library/{id}", s.handleLibraryItemUpdate)
	s.mux.HandleFunc("POST /api/v1/library/{id}", s.handleLibraryItemUpdate)
	s.mux.HandleFunc("DELETE /api/v1/library/{id}", s.handleLibraryItemDelete)

	// Ambiguous Match Review Queue
	s.mux.HandleFunc("GET /api/v1/review", s.handleReview)
	s.mux.HandleFunc("POST /api/v1/review/{id}/check-episodes", s.handleReviewCheckEpisodes)
	s.mux.HandleFunc("POST /api/v1/review/{id}/suggest-episodes", s.handleReviewSuggestEpisodes)
	s.mux.HandleFunc("POST /api/v1/review/{id}/approve", s.handleReviewApprove)
	s.mux.HandleFunc("POST /api/v1/review/approve-all", s.handleReviewApproveAll)
	s.mux.HandleFunc("POST /api/v1/review/{id}/reject", s.handleReviewReject)

	// Dead-Letter Queue
	s.mux.HandleFunc("GET /api/v1/dlq", s.handleDLQ)
	s.mux.HandleFunc("POST /api/v1/dlq/{id}/retry", s.handleDLQRetry)
	s.mux.HandleFunc("POST /api/v1/dlq/retry-all", s.handleDLQRetryAll)
	s.mux.HandleFunc("DELETE /api/v1/dlq", s.handleDLQDismissAll)
	s.mux.HandleFunc("DELETE /api/v1/dlq/{id}", s.handleDLQDelete)

	// Manual Overrides & Automatic Identity Cache
	s.mux.HandleFunc("GET /api/v1/overrides", s.handleOverrides)
	s.mux.HandleFunc("POST /api/v1/overrides", s.handleOverrideCreate)
	s.mux.HandleFunc("PUT /api/v1/overrides", s.handleOverrideUpdate)
	s.mux.HandleFunc("DELETE /api/v1/overrides", s.handleOverrideDelete)
	s.mux.HandleFunc("POST /api/v1/overrides/import", s.handleOverridesImport)
	s.mux.HandleFunc("GET /api/v1/overrides/export", s.handleOverridesExport)
	s.mux.HandleFunc("GET /api/v1/overrides/cache", s.handleOverridesCacheGet)
	s.mux.HandleFunc("DELETE /api/v1/overrides/cache", s.handleOverridesCacheDelete)

	// Sync Engine Controls
	s.mux.HandleFunc("GET /api/v1/sync/routing", s.handleSyncRoutingGet)
	s.mux.HandleFunc("POST /api/v1/sync/routing", s.handleSyncRoutingPost)
	s.mux.HandleFunc("POST /api/v1/sync/pause", s.handleSyncPause)
	s.mux.HandleFunc("POST /api/v1/sync/resume", s.handleSyncResume)
	s.mux.HandleFunc("POST /api/v1/sync/dry-run", s.handleSyncDryRun)
	s.mux.HandleFunc("POST /api/v1/sync/reinitialize", s.handleSyncReinitialize)
	s.mux.HandleFunc("POST /api/v1/sync/full-scan", s.handleSyncFullScan)
	s.mux.HandleFunc("POST /api/v1/sync/poll-scan", s.handleSyncPollScan)
	s.mux.HandleFunc("POST /api/v1/mappings/rebuild", s.handleMappingsRebuild)

	// User API Tokens & External Scrobble
	s.mux.HandleFunc("GET /api/v1/user/tokens", s.handleUserTokensGet)
	s.mux.HandleFunc("POST /api/v1/user/tokens", s.handleUserTokensCreate)
	s.mux.HandleFunc("POST /api/v1/user/tokens/pin", s.handleUserTokenPinCreate)
	s.mux.HandleFunc("DELETE /api/v1/user/tokens/{hash}", s.handleUserTokenDelete)
	s.mux.HandleFunc("POST /api/v1/auth/pin/claim", s.handlePinClaim)
	s.mux.HandleFunc("POST /api/v1/scrobble", s.handleScrobble)
	s.mux.HandleFunc("POST /api/v1/scrobble/reading", s.handleScrobble)
	s.mux.HandleFunc("POST /api/v1/webhook/reading", s.handleScrobble)
	s.mux.HandleFunc("POST /api/v1/webhooks/reading", s.handleScrobble)
	s.mux.HandleFunc("POST /api/v1/catalog/resolve", s.handleCatalogMetadataResolve)

	// Poster Proxy & Cache
	s.mux.HandleFunc("GET /api/v1/poster/media/{id}", s.handleMediaPosterProxy)
	s.mux.HandleFunc("GET /api/v1/poster/{tracker}/{id}", s.handlePosterProxy)
	s.mux.HandleFunc("GET /api/v1/covers/{hash}", s.handleCoverProxy)
	s.mux.HandleFunc("POST /api/v1/admin/cache/posters/purge", s.handlePosterCachePurge)
	s.mux.HandleFunc("POST /api/v1/cache/posters/purge", s.handlePosterCachePurge)

	s.mux.HandleFunc("GET /api/v1/logs", s.handleLogs)
	s.mux.HandleFunc("GET /api/v1/logs/stream", s.handleLogsStream)
	s.mux.HandleFunc("GET /api/v1/config", s.handleConfig)

	// Static Assets & UI Serving
	s.mux.HandleFunc("GET /", s.handleStatic)
}

// ============================================================================
// Auth & Setup Handlers
// ============================================================================

type setupRequest struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	DisplayName string `json:"display_name"`
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	clientIP := extractClientIP(r)
	if !s.authLimiter.Allow(clientIP) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "Too many setup attempts. Please try again later.")
		return
	}

	s.setupMu.Lock()
	defer s.setupMu.Unlock()

	count, err := s.db.CountUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to verify installation state")
		return
	}
	if count > 0 {
		writeError(w, http.StatusBadRequest, "Dango is already set up and configured")
		return
	}

	var req setupRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	req.Username = strings.ToLower(strings.TrimSpace(req.Username))
	if !validUsernameRegex.MatchString(req.Username) {
		writeError(w, http.StatusBadRequest, "Username must be between 3 and 32 characters, lowercase alphanumeric, underscore or hyphen only")
		return
	}

	if len(req.Password) < 8 || len([]byte(req.Password)) > auth.MaxPasswordBytes {
		writeError(w, http.StatusBadRequest, "Password must be between 8 and 72 bytes")
		return
	}

	pwHash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to hash password")
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = req.Username
	}
	if len(displayName) > 64 {
		displayName = displayName[:64]
	}

	user := &model.User{
		ID:           uuid.NewString(),
		Username:     req.Username,
		DisplayName:  displayName,
		PasswordHash: pwHash,
		Role:         "admin",
		Enabled:      true,
	}

	if err := s.db.CreateUser(r.Context(), user); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create administrator account")
		return
	}

	// Create default sync settings for admin
	_ = s.db.UpsertSyncSettings(r.Context(), &model.SyncSettings{
		UserID:              user.ID,
		AutoComplete:        true,
		AutoRewatch:         true,
		AutoResumeAbandoned: true,
		AllowRollback:       false,
		MirrorSeriesInAnime: false,
		CachePostersOnDisk:  true,
		UpdatedAt:           time.Now().UTC(),
	})

	// Create initial session with hashed digest
	sessionToken := auth.GenerateToken()
	expiresAt := time.Now().UTC().Add(30 * 24 * time.Hour)
	sess := &model.UserSession{
		TokenHash: auth.HashToken(sessionToken),
		UserID:    user.ID,
		ExpiresAt: expiresAt,
	}
	_ = s.db.CreateSession(r.Context(), sess)
	auth.SetSessionCookie(w, r, sessionToken, expiresAt)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "First boot setup completed successfully",
		"user":    user,
	})
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	clientIP := extractClientIP(r)
	if !s.authLimiter.Allow(clientIP) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "Too many login attempts. Please try again later.")
		return
	}

	var req loginRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	req.Username = strings.ToLower(strings.TrimSpace(req.Username))
	if len([]byte(req.Password)) > auth.MaxPasswordBytes {
		writeError(w, http.StatusUnauthorized, "Invalid username or password")
		return
	}

	u, err := s.db.GetUserByUsername(r.Context(), req.Username)
	if err != nil || u == nil {
		writeError(w, http.StatusUnauthorized, "Invalid username or password")
		return
	}

	if !auth.CheckPassword(u.PasswordHash, req.Password) {
		writeError(w, http.StatusUnauthorized, "Invalid username or password")
		return
	}

	if !u.Enabled {
		writeError(w, http.StatusForbidden, "This account is disabled")
		return
	}

	sessionToken := auth.GenerateToken()
	expiresAt := time.Now().UTC().Add(30 * 24 * time.Hour)
	sess := &model.UserSession{
		TokenHash: auth.HashToken(sessionToken),
		UserID:    u.ID,
		ExpiresAt: expiresAt,
	}
	if err := s.db.CreateSession(r.Context(), sess); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create session")
		return
	}

	auth.SetSessionCookie(w, r, sessionToken, expiresAt)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Authenticated successfully",
		"user":    u,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(auth.SessionCookieName); err == nil && cookie.Value != "" {
		_ = s.db.DeleteSession(r.Context(), auth.HashToken(cookie.Value))
	}
	auth.ClearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"message": "Logged out successfully",
	})
}

const (
	userThemeSettingPrefix = "user_theme_"
	userLangSettingPrefix  = "user_lang_"
)

var validUIThemes = map[string]bool{
	"dango-sakura":    true,
	"dango-dark":      true,
	"dango-mitarashi": true,
	"dango-daikazoku": true,
	"dango-modern":    true,
	"default":         true,
}

var validUILanguages = map[string]bool{
	"en": true,
	"es": true,
	"ca": true,
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	theme, _ := s.db.GetSetting(r.Context(), userThemeSettingPrefix+u.ID)
	if !validUIThemes[theme] {
		theme = ""
	}
	lang, _ := s.db.GetSetting(r.Context(), userLangSettingPrefix+u.ID)
	if !validUILanguages[lang] {
		lang = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"current_user": u,
		"theme":        theme,
		"language":     lang,
	})
}

func (s *Server) handleUserPreferences(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if !(s.cfg != nil && s.cfg.DevMode) && AuthKindFromContext(r.Context()) == authKindAPIToken {
		writeError(w, http.StatusForbidden, "API tokens cannot modify account preferences")
		return
	}
	var req struct {
		Theme    *string `json:"theme"`
		Language *string `json:"language"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	resp := map[string]string{"status": "ok"}
	if req.Theme != nil {
		theme := strings.TrimSpace(*req.Theme)
		if !validUIThemes[theme] {
			writeError(w, http.StatusBadRequest, "Unsupported theme")
			return
		}
		if err := s.db.SetSetting(r.Context(), userThemeSettingPrefix+u.ID, theme); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to save theme preference")
			return
		}
		resp["theme"] = theme
	}
	if req.Language != nil {
		lang := strings.ToLower(strings.TrimSpace(*req.Language))
		if !validUILanguages[lang] {
			writeError(w, http.StatusBadRequest, "Unsupported language")
			return
		}
		if err := s.db.SetSetting(r.Context(), userLangSettingPrefix+u.ID, lang); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to save language preference")
			return
		}
		resp["language"] = lang
	}
	writeJSON(w, http.StatusOK, resp)
}

// ============================================================================
// User & Admin Profile Management
// ============================================================================

func (s *Server) handleUsersList(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	users, err := s.db.GetAllUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load users")
		return
	}

	resp := make([]map[string]any, 0, len(users))
	for _, user := range users {
		if !user.Enabled && u.Role != "admin" {
			continue
		}
		trackers := []string{}
		if trks, err := s.db.GetTrackersByUserID(r.Context(), user.ID); err == nil {
			for _, t := range trks {
				if t.IsEnabled {
					trackers = append(trackers, t.Tracker)
				}
			}
		}

		resp = append(resp, map[string]any{
			"id":           user.ID,
			"username":     user.Username,
			"display_name": user.DisplayName,
			"role":         user.Role,
			"plex_user":    user.PlexUser,
			"trackers":     trackers,
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminUsersList(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	users, err := s.db.GetAllUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load users")
		return
	}

	resp := make([]map[string]any, 0, len(users))
	for _, user := range users {
		var hasPlexAuth bool
		sources := []string{}
		if conns, err := s.db.GetConnectionsByUserID(r.Context(), user.ID); err == nil {
			for _, c := range conns {
				if c.IsActive {
					sources = append(sources, c.ServerType)
					hasPlexAuth = hasPlexAuth || c.ServerType == "plex"
				}
			}
		}

		var aniConn, malConn, traktConn, simklConn bool
		var aniUser, malUser string
		if trks, err := s.db.GetTrackersByUserID(r.Context(), user.ID); err == nil {
			for _, t := range trks {
				expired := t.ExpiresAt != nil && time.Now().After(*t.ExpiresAt)
				needsReauth := strings.TrimSpace(t.AuthError) != "" || (expired && strings.TrimSpace(t.RefreshToken) == "")
				if t.IsEnabled && !needsReauth {
					switch t.Tracker {
					case "anilist":
						aniConn = true
						aniUser = t.TrackerUsername
					case "myanimelist", "mal":
						malConn = true
						malUser = t.TrackerUsername
					case "trakt":
						traktConn = true
					case "simkl":
						simklConn = true
					}
				}
			}
		}

		plexUser := user.PlexUser

		resp = append(resp, map[string]any{
			"id":                user.ID,
			"username":          user.Username,
			"display_name":      user.DisplayName,
			"role":              user.Role,
			"plex_user":         plexUser,
			"enabled":           user.Enabled,
			"has_plex_auth":     hasPlexAuth,
			"sources":           sources,
			"anilist_connected": aniConn,
			"anilist_username":  aniUser,
			"mal_connected":     malConn,
			"mal_username":      malUser,
			"trakt_connected":   traktConn,
			"simkl_connected":   simklConn,
			"trackers": map[string]bool{
				"anilist": aniConn,
				"mal":     malConn,
				"trakt":   traktConn,
				"simkl":   simklConn,
			},
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

type adminUserCreateReq struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	PlexUser    string `json:"plex_user"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

func (s *Server) handleAdminUserCreate(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	var req adminUserCreateReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if name := strings.TrimSpace(req.PlexUser); name != "" {
		writeError(w, 400, "Link the Plex source separately from the local profile")
		return
	}

	username := strings.ToLower(strings.TrimSpace(req.Username))
	if !validUsernameRegex.MatchString(username) {
		writeError(w, http.StatusBadRequest, "Username must be between 3 and 32 characters, lowercase alphanumeric, underscore or hyphen only")
		return
	}
	if req.Password != "" {
		writeError(w, http.StatusBadRequest, "Initial passwords are generated securely; omit the password field")
		return
	}

	existing, _ := s.db.GetUserByUsername(r.Context(), username)
	if existing != nil {
		writeError(w, http.StatusBadRequest, "Username is already registered")
		return
	}

	temporaryPassword := auth.GenerateToken()
	pwHash, err := auth.HashPassword(temporaryPassword)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to generate an initial password")
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = username
	}

	role := strings.ToLower(strings.TrimSpace(req.Role))
	if role != "admin" {
		role = "member"
	}

	newUser := &model.User{
		ID:                 uuid.NewString(),
		Username:           username,
		DisplayName:        displayName,
		PasswordHash:       pwHash,
		Role:               role,
		Enabled:            true,
		MustChangePassword: true,
	}

	if err := s.db.CreateUser(r.Context(), newUser); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create user account")
		return
	}

	_ = s.db.UpsertSyncSettings(r.Context(), &model.SyncSettings{
		UserID:              newUser.ID,
		AutoComplete:        true,
		AutoRewatch:         true,
		AutoResumeAbandoned: true,
		AllowRollback:       false,
		MirrorSeriesInAnime: false,
		CachePostersOnDisk:  true,
		UpdatedAt:           time.Now().UTC(),
	})

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"message":            "User profile created successfully",
		"user":               newUser,
		"temporary_password": temporaryPassword,
	})
}

type adminUserUpdateReq struct {
	Username    string `json:"username"`
	PlexUser    string `json:"plex_user"`
	DisplayName string `json:"display_name"`
}

func (s *Server) handleAdminUserUpdate(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	origUsername := r.PathValue("username")
	targetUser, err := s.db.GetUserByUsername(r.Context(), origUsername)
	if err != nil || targetUser == nil {
		writeError(w, http.StatusNotFound, "User not found")
		return
	}

	var req adminUserUpdateReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if name := strings.TrimSpace(req.PlexUser); name != "" && name != targetUser.PlexUser {
		writeError(w, 400, "Link the Plex source separately from the local profile")
		return
	}

	if req.Username != "" {
		newUsername := strings.ToLower(strings.TrimSpace(req.Username))
		if !validUsernameRegex.MatchString(newUsername) {
			writeError(w, http.StatusBadRequest, "Invalid username format")
			return
		}
		if newUsername != targetUser.Username {
			if existing, _ := s.db.GetUserByUsername(r.Context(), newUsername); existing != nil {
				writeError(w, http.StatusBadRequest, "Username is already taken")
				return
			}
			targetUser.Username = newUsername
		}
	}

	if req.DisplayName != "" {
		targetUser.DisplayName = strings.TrimSpace(req.DisplayName)
	}

	if err := s.db.UpdateUser(r.Context(), targetUser); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update user")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "User updated successfully",
		"user":    targetUser,
	})
}

type toggleStatusReq struct {
	Enabled bool `json:"enabled"`
}

func (s *Server) handleAdminUserToggleStatus(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	targetUsername := r.PathValue("username")
	if targetUsername == u.Username {
		writeError(w, http.StatusBadRequest, "Cannot toggle own administrator status")
		return
	}

	var req toggleStatusReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	if err := s.db.UpdateUserStatus(r.Context(), targetUsername, req.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update user status")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"enabled": req.Enabled,
	})
}

func (s *Server) handleAdminUserResetPassword(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	targetUsername := r.PathValue("username")
	targetUser, err := s.db.GetUserByUsername(r.Context(), targetUsername)
	if err != nil || targetUser == nil {
		writeError(w, http.StatusNotFound, "User not found")
		return
	}
	temporaryPassword := auth.GenerateToken()
	pwHash, err := auth.HashPassword(temporaryPassword)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to generate a temporary password")
		return
	}

	if err := s.db.UpdateUserPasswordAndRevokeSessions(r.Context(), targetUsername, pwHash, true, "", true); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to reset password")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"message":            "Password reset; the user must choose a new password when signing in",
		"temporary_password": temporaryPassword,
	})
}

func (s *Server) handleAdminUserDelete(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	targetUsername := r.PathValue("username")
	if targetUsername == u.Username {
		writeError(w, http.StatusBadRequest, "Cannot delete your own administrator account")
		return
	}

	if err := s.db.DeleteUser(r.Context(), targetUsername); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to delete user")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "User profile deleted",
	})
}

type userProfileReq struct {
	Username    string `json:"username"`
	PlexUser    string `json:"plex_user"`
	DisplayName string `json:"display_name"`
}

func (s *Server) handleUserProfile(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req userProfileReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if name := strings.TrimSpace(req.PlexUser); name != "" && name != u.PlexUser {
		writeError(w, 400, "Link the Plex source separately from the local profile")
		return
	}

	if req.Username != "" {
		newUsername := strings.ToLower(strings.TrimSpace(req.Username))
		if !validUsernameRegex.MatchString(newUsername) {
			writeError(w, http.StatusBadRequest, "Invalid username format")
			return
		}
		if newUsername != u.Username {
			if existing, _ := s.db.GetUserByUsername(r.Context(), newUsername); existing != nil {
				writeError(w, http.StatusBadRequest, "Username is already taken")
				return
			}
			u.Username = newUsername
		}
	}

	if req.DisplayName != "" {
		u.DisplayName = strings.TrimSpace(req.DisplayName)
	}

	if err := s.db.UpdateUser(r.Context(), u); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update profile")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Profile updated successfully",
		"user":    u,
	})
}

type userPasswordReq struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

func (s *Server) handleUserPassword(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req userPasswordReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	if u.PasswordHash != "" {
		if !u.MustChangePassword || req.OldPassword != "" {
			if !auth.CheckPassword(u.PasswordHash, req.OldPassword) {
				writeError(w, http.StatusBadRequest, "Current password does not match")
				return
			}
		}
	}

	if len(req.NewPassword) < 8 || len([]byte(req.NewPassword)) > auth.MaxPasswordBytes {
		writeError(w, http.StatusBadRequest, "New password must be between 8 and 72 bytes")
		return
	}

	pwHash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to hash new password")
		return
	}

	if err := s.db.UpdateUserPasswordAndRevokeSessions(r.Context(), u.Username, pwHash, false, currentSessionTokenHash(r), u.MustChangePassword); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to save new password")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Password updated successfully",
	})
}

func currentSessionTokenHash(r *http.Request) string {
	token := ""
	if cookie, err := r.Cookie(auth.SessionCookieName); err == nil {
		token = cookie.Value
	}
	if token == "" {
		if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
			token = strings.TrimPrefix(authHeader, "Bearer ")
		} else if apiKey := r.Header.Get("X-API-Key"); apiKey != "" {
			token = apiKey
		} else if queryToken := r.URL.Query().Get("token"); queryToken != "" {
			token = queryToken
		} else if queryKey := r.URL.Query().Get("api_key"); queryKey != "" {
			token = queryKey
		}
	}
	if token == "" {
		return ""
	}
	return auth.HashToken(token)
}

// ============================================================================
// Daemon Status & Operations
// ============================================================================

// Linux reports resident pages for this process independently of the Go heap.
func residentMemoryMiB() *float64 {
	if runtime.GOOS != "linux" {
		return nil
	}
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return nil
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return nil
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return nil
	}
	mib := float64(pages) * float64(os.Getpagesize()) / (1024 * 1024)
	return &mib
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	allocMiB := fmt.Sprintf("%.1f", float64(mem.Alloc)/(1024*1024))
	sysMiB := fmt.Sprintf("%.1f", float64(mem.Sys)/(1024*1024))

	metrics := map[string]int{
		"total_scrobbles": 0,
		"pending":         0,
		"processing":      0,
		"completed":       0,
		"failed":          0,
		"dead":            0,
	}

	profileStats := make(map[string]int)
	hasPlex, hasJellyfin, hasSilo := false, false, false
	if u != nil {
		if m, err := s.db.GetOutboxMetrics(r.Context(), u.ID); err == nil {
			metrics = m
			profileStats["pending"] = m["pending"]
			profileStats["processing"] = m["processing"]
		}
		if conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID); err == nil {
			count := 0
			for _, c := range conns {
				if c.IsActive {
					count++
				}
				if c.ServerType == "plex" && c.IsActive {
					hasPlex = true
				}
				if c.ServerType == "silo" && c.IsActive {
					hasSilo = true
				}
				if c.ServerType == "jellyfin" && c.IsActive {
					hasJellyfin = true
				}
			}
			profileStats["active_servers"] = count
		}
	}

	resp := map[string]any{
		"status":              "online",
		"version":             s.currentVersionString(),
		"sync_paused":         s.isPaused.Load(),
		"dry_run":             s.isDryRun.Load(),
		"plex_configured":     hasPlex,
		"jellyfin_configured": hasJellyfin,
		"silo_configured":     hasSilo,
		"current_user":        u,
		"metrics":             metrics,
		"profile_stats":       profileStats,
		"system_ram": map[string]any{
			"alloc_mib":    allocMiB,
			"resident_mib": residentMemoryMiB(),
			"sys_mib":      sysMiB,
		},
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := resolveUserScope(u, r)
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 100 {
		limit = 100
	}
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed > 0 {
			offset = parsed
		}
	}
	if offset > 10000 {
		writeError(w, http.StatusBadRequest, "Timeline offset is too large")
		return
	}

	// Candidate reviews created before an outbox task exists (for example, an
	// episode mapping that must be entered manually) also belong in the timeline.
	// Dispatcher-created reviews already have an outbox row, so deduplicate them.
	var reviewEvents []model.ReviewItem
	if reviews, reviewErr := s.db.GetReviews(r.Context(), scope); reviewErr == nil {
		reviewEvents = reviews
	} else {
		s.Log("WARN", fmt.Sprintf("Could not include candidate reviews in timeline: %v", reviewErr))
	}
	fetchCount := offset + limit + len(reviewEvents) + 1
	items, err := s.db.GetOutboxEvents(r.Context(), scope, fetchCount, 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load events")
		return
	}
	seenOutboxReviews := make(map[string]struct{}, len(items))
	outboxReviewCandidates := make(map[string]model.ReviewItem)
	readingReviewCandidates := make(map[string]model.ReviewItem)
	for _, item := range items {
		key := fmt.Sprintf("%s|%s|%s", item.UserID, item.Tracker, item.IdempotencyKey)
		seenOutboxReviews[key] = struct{}{}
	}
	reviewOnlyItems := make(map[string]model.ReviewItem)
	for _, review := range reviewEvents {
		var metadata struct {
			MediaType         string `json:"media_type"`
			SourceMediaItemID string `json:"source_media_item_id"`
			IdempotencyKey    string `json:"idempotency_key"`
			Year              int    `json:"source_year"`
		}
		_ = json.Unmarshal([]byte(review.SourceScope), &metadata)
		if model.IsReadingMediaType(metadata.MediaType) {
			sourceID := metadata.SourceMediaItemID
			if sourceID == "" {
				sourceID = review.SourceID
				if review.SourceProvider != "title" {
					sourceID = review.SourceProvider + ":" + sourceID
				}
			}
			readingReviewCandidates[readingReviewEventKey(review.UserID, review.TargetProvider, metadata.MediaType, sourceID, review.SeriesTitle)] = review
		}
		if metadata.IdempotencyKey != "" {
			trackers := []string{review.TargetProvider}
			if review.TargetProvider == "mal" {
				trackers = append(trackers, "myanimelist")
			} else if review.TargetProvider == "myanimelist" {
				trackers = append(trackers, "mal")
			}
			found := false
			for _, tracker := range trackers {
				key := fmt.Sprintf("%s|%s|%s", review.UserID, tracker, metadata.IdempotencyKey)
				if _, exists := seenOutboxReviews[key]; exists {
					outboxReviewCandidates[key] = review
					found = true
				}
			}
			if found {
				continue
			}
		}
		if metadata.MediaType == "" {
			metadata.MediaType = "anime"
		}
		if metadata.SourceMediaItemID == "" && review.SourceID != "" {
			metadata.SourceMediaItemID = review.SourceProvider + ":" + review.SourceID
		}
		targetID := review.CandidateTargetID
		if targetID == "" {
			targetID = review.TargetID
		}
		if targetID != "" {
			targetID = trackerIDPrefix(review.TargetProvider) + ":" + targetID
		} else {
			targetID = "unmapped"
		}
		eventID := "review:" + review.ID
		item := model.OutboxItem{
			ID: eventID, UserID: review.UserID, Tracker: review.TargetProvider,
			MediaType: metadata.MediaType, MediaItemID: metadata.SourceMediaItemID, Year: metadata.Year,
			TargetMediaID: targetID, SeriesTitle: review.SeriesTitle,
			SeasonNumber: review.Season, EpisodeNumber: review.Episode,
			Status: "review", CreatedAt: review.CreatedAt, UpdatedAt: review.CreatedAt,
		}
		items = append(items, item)
		reviewOnlyItems[eventID] = review
	}
	preferredReadingReview := make(map[string]int)
	for i, item := range items {
		if item.Status != "review" || !model.IsReadingMediaType(item.MediaType) {
			continue
		}
		tracker := strings.ToLower(item.Tracker)
		if tracker == "myanimelist" {
			tracker = "mal"
		}
		key := item.UserID + "|" + tracker + "|" + strings.ToLower(item.MediaItemID) + "|" + strings.ToLower(item.SeriesTitle) + "|" + model.ReadingFormatClass(item.MediaType)
		prior, exists := preferredReadingReview[key]
		if !exists || item.EpisodeNumber > items[prior].EpisodeNumber ||
			(item.EpisodeNumber == items[prior].EpisodeNumber && !strings.HasPrefix(item.ID, "review:")) {
			preferredReadingReview[key] = i
		}
	}
	visibleEvents := items[:0]
	readingSkipByUser := make(map[string]bool)
	for i, item := range items {
		if item.Status == "review" && model.IsReadingMediaType(item.MediaType) {
			tracker := strings.ToLower(item.Tracker)
			if tracker == "myanimelist" {
				tracker = "mal"
			}
			key := item.UserID + "|" + tracker + "|" + strings.ToLower(item.MediaItemID) + "|" + strings.ToLower(item.SeriesTitle) + "|" + model.ReadingFormatClass(item.MediaType)
			if preferredReadingReview[key] != i {
				continue
			}
		}
		if item.Status == "review" && model.IsReadingMediaType(item.MediaType) &&
			(item.TargetMediaID == "" || item.TargetMediaID == "unmapped") {
			key := fmt.Sprintf("%s|%s|%s", item.UserID, item.Tracker, item.IdempotencyKey)
			review := outboxReviewCandidates[key]
			if review.ID == "" {
				review = readingReviewCandidates[readingReviewEventKey(item.UserID, item.Tracker, item.MediaType, item.MediaItemID, item.SeriesTitle)]
			}
			if review.TargetID == "" && review.CandidateTargetID == "" {
				skip, known := readingSkipByUser[item.UserID]
				if !known {
					if rules, rulesErr := s.db.GetSyncRules(r.Context(), item.UserID); rulesErr == nil {
						skip = rules.NovelSkipMissingReview
					}
					readingSkipByUser[item.UserID] = skip
				}
				if skip && !readingReviewRequiresDecision(review.SourceScope) && !readingReviewRequiresDecision(reviewOnlyItems[item.ID].SourceScope) {
					continue
				}
			}
		}
		visibleEvents = append(visibleEvents, item)
	}
	items = visibleEvents
	sort.SliceStable(items, func(i, j int) bool {
		left, right := items[i].CreatedAt.Round(time.Millisecond), items[j].CreatedAt.Round(time.Millisecond)
		if left.Equal(right) {
			return items[i].ID > items[j].ID
		}
		return left.After(right)
	})
	hasMore := len(items) > offset+limit
	start := min(offset, len(items))
	end := min(start+limit, len(items))
	items = items[start:end]
	w.Header().Set("X-Timeline-Has-More", strconv.FormatBool(hasMore))
	w.Header().Set("X-Timeline-Next-Offset", strconv.Itoa(offset+len(items)))

	usersMap := make(map[string]string)
	if allUsers, err := s.db.GetAllUsers(r.Context()); err == nil {
		for _, usr := range allUsers {
			usersMap[usr.ID] = usr.Username
			if usr.PlexUser != "" {
				usersMap[usr.PlexUser] = usr.Username
			}
		}
	}

	resp := make([]map[string]any, 0, len(items))
	for _, it := range items {
		uName := usersMap[it.UserID]
		if uName == "" {
			uName = it.UserID
		}
		event := formatEventItem(it, uName)
		s.attachPreviousProgress(r.Context(), it.ID, event)
		if it.Status == "review" {
			key := fmt.Sprintf("%s|%s|%s", it.UserID, it.Tracker, it.IdempotencyKey)
			if review, ok := outboxReviewCandidates[key]; ok {
				candidateID := review.CandidateTargetID
				if candidateID == "" {
					candidateID = review.TargetID
				}
				if candidateID != "" {
					event["target_media_id"] = trackerIDPrefix(review.TargetProvider) + ":" + candidateID
				}
			}
		}
		if review, reviewOnly := reviewOnlyItems[it.ID]; reviewOnly {
			event["review_only"] = true
			event["review_id"] = review.ID
			event["confidence"] = review.Confidence
			reviewReason := "Candidate match requires review"
			var metadata struct {
				ManualEpisodeMap bool `json:"manual_episode_mapping"`
			}
			_ = json.Unmarshal([]byte(review.SourceScope), &metadata)
			if metadata.ManualEpisodeMap {
				reviewReason = "Episode mapping requires review"
			}
			rawPayload, _ := json.Marshal(map[string]any{
				"review_id": review.ID, "reason": reviewReason,
				"candidate_title":     review.CandidateTitle,
				"candidate_target_id": review.CandidateTargetID,
				"confidence":          review.Confidence,
			})
			event["raw_payload"] = string(rawPayload)
		}
		if work := model.ReadingWorkKey(it.IdempotencyKey); work != "" {
			for _, source := range []string{it.MediaItemID, it.TargetMediaID} {
				if entry, err := s.db.GetReadingLibraryEntryByTrackerID(r.Context(), it.UserID, source, it.MediaType); err == nil && entry != nil {
					event["image_url"] = "/api/v1/poster/media/" + url.PathEscape(entry.ID) + "?v=reading-cover-v3"
					break
				}
			}
			resp = append(resp, event)
			continue
		}
		readingType := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(it.MediaType)), "plan_"), "rate_"), "edit_")
		posterType := readingType
		if posterType == "episode" || posterType == "series" {
			posterType = "show"
		}
		posterQuery := url.Values{}
		if posterType != "" {
			posterQuery.Set("type", posterType)
		}
		if it.SeriesTitle != "" {
			posterQuery.Set("title", it.SeriesTitle)
		}
		appendPosterQuery := func(base string) string {
			if len(posterQuery) == 0 {
				return base
			}
			return base + "?" + posterQuery.Encode()
		}
		if model.IsReadingMediaType(readingType) {
			for _, source := range []string{it.MediaItemID, it.TargetMediaID} {
				if entry, err := s.db.GetReadingLibraryEntryByTrackerID(r.Context(), it.UserID, source, readingType); err == nil && entry != nil {
					event["image_url"] = "/api/v1/poster/media/" + url.PathEscape(entry.ID) + "?v=reading-cover-v3"
					break
				}
			}
		} else if mediaID, _, err := s.db.GetLibraryPosterReference(r.Context(), it.UserID, it.SeriesTitle, it.MediaItemID); err == nil && mediaID != "" {
			// Always use the local media proxy so the dashboard and timeline share
			// the same on-disk cache and provider fallback behavior.
			browserPolicy := "poster-policy-v3"
			version := fmt.Sprintf("%s-%s-%s-s%d", browserPolicy, it.MediaItemID, it.TargetMediaID, it.SeasonNumber)
			event["image_url"] = "/api/v1/poster/media/" + url.PathEscape(mediaID) + "?v=" + url.QueryEscape(version)
		}
		if event["image_url"] == nil {
			imageURL := ""
			if prefix, value, ok := strings.Cut(it.MediaItemID, ":"); ok && value != "" {
				switch strings.ToLower(prefix) {
				case "tvdb", "tmdb", "imdb", "anilist":
					imageURL = appendPosterQuery("/api/v1/poster/" + strings.ToLower(prefix) + "/" + url.PathEscape(value))
				case "mal", "myanimelist":
					imageURL = appendPosterQuery("/api/v1/poster/mal/" + url.PathEscape(value))
				}
			}
			if imageURL == "" {
				if prefix, value, ok := strings.Cut(it.TargetMediaID, ":"); ok && value != "" && value != "unmapped" {
					switch strings.ToLower(prefix) {
					case "anilist", "mal":
						imageURL = appendPosterQuery("/api/v1/poster/" + strings.ToLower(prefix) + "/" + url.PathEscape(value))
					case "myanimelist":
						imageURL = appendPosterQuery("/api/v1/poster/mal/" + url.PathEscape(value))
					}
				}
			}
			if imageURL == "" && it.SeriesTitle != "" {
				imageURL = appendPosterQuery("/api/v1/poster/tvdb/0")
			}
			if imageURL != "" {
				event["image_url"] = imageURL
			}
		}
		resp = append(resp, event)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleEventDetail(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Event ID required")
		return
	}

	it, err := s.db.GetOutboxItemByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load event")
		return
	}
	if it == nil {
		writeError(w, http.StatusNotFound, "Event not found")
		return
	}

	if u.Role != "admin" && it.UserID != u.ID && it.UserID != u.Username {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}

	uName := it.UserID
	if userObj, err := s.db.GetUserByID(r.Context(), it.UserID); err == nil && userObj != nil && userObj.Username != "" {
		uName = userObj.Username
	}
	event := formatEventItem(*it, uName)
	s.attachPreviousProgress(r.Context(), it.ID, event)
	writeJSON(w, http.StatusOK, event)
}

func (s *Server) handleEventRetry(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Event ID required")
		return
	}

	it, err := s.db.GetOutboxItemByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to find event")
		return
	}
	if it == nil {
		writeError(w, http.StatusNotFound, "Event not found")
		return
	}
	if u.Role != "admin" && it.UserID != u.ID && it.UserID != u.Username {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}

	if err := s.db.RetryOutboxItem(r.Context(), id); err != nil {
		if errors.Is(err, database.ErrEventNotRetryable) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to retry event")
		return
	}
	if retried, err := s.db.GetOutboxItemByID(r.Context(), id); err == nil && retried != nil &&
		(retried.MediaItemID != it.MediaItemID || retried.TargetMediaID != it.TargetMediaID) {
		s.Log("INFO", fmt.Sprintf("Retry corrected anime IDs for %q: source %s -> %s; target %s -> %s", it.SeriesTitle, it.MediaItemID, retried.MediaItemID, it.TargetMediaID, retried.TargetMediaID))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Event re-queued for sync",
	})
}

func (s *Server) handleEventDelete(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Event ID required")
		return
	}

	it, err := s.db.GetOutboxItemByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to find event")
		return
	}
	if it != nil && u.Role != "admin" && it.UserID != u.ID && it.UserID != u.Username {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}

	if err := s.db.DeleteOutboxItem(r.Context(), id); err != nil {
		if errors.Is(err, database.ErrEventProcessing) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to delete event")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Event retained as Deleted in timeline history; tracker progress was not changed",
	})
}

func (s *Server) handleIntegrations(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	resp := map[string]any{
		"current_user": u,
		"plex": map[string]any{
			"connected": false,
		},
		"jellyfin": map[string]any{
			"connected": false,
		},
		"anilist": map[string]any{
			"connected": false,
		},
		"mal": map[string]any{
			"connected": false,
		},
		"trakt": map[string]any{
			"connected": false,
		},
		"simkl": map[string]any{
			"connected": false,
		},
	}

	profileOAuthMode, err := s.db.GetSetting(r.Context(), "profile_oauth_mode")
	if err != nil || profileOAuthMode == "" {
		profileOAuthMode = "shared"
	}
	resp["profile_oauth_mode"] = profileOAuthMode

	if conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID); err == nil {
		proto := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			proto = "https"
		}
		baseURL := fmt.Sprintf("%s://%s", proto, r.Host)
		for _, c := range conns {
			var allowedLibs []string
			if c.AllowedLibs != "" {
				_ = json.Unmarshal([]byte(c.AllowedLibs), &allowedLibs)
			}

			if c.ServerType == "plex" {
				fullWebhookURL := fmt.Sprintf("%s/api/v1/webhooks/plex/%s", baseURL, c.WebhookSecret)
				pUsername := c.RemoteUsername
				if pUsername == "" {
					pUsername = u.PlexUser
				}
				resp["plex"] = map[string]any{
					"configured":        c.IsActive,
					"connected":         c.IsActive,
					"url":               c.ServerURL,
					"server_url":        c.ServerURL,
					"server_name":       c.ServerName,
					"username":          pUsername,
					"webhook_url":       fullWebhookURL,
					"webhook_secret":    c.WebhookSecret,
					"allowed_libraries": allowedLibs,
					"token_configured":  c.ServerToken != "",
				}
				resp["webhook_url"] = fullWebhookURL
			}
			if c.ServerType == "jellyfin" {
				fullWebhookURL := fmt.Sprintf("%s/api/v1/webhooks/jellyfin/%s", baseURL, c.WebhookSecret)
				resp["jellyfin"] = map[string]any{
					"configured":        c.IsActive,
					"connected":         c.IsActive,
					"url":               c.ServerURL,
					"server_url":        c.ServerURL,
					"server_name":       c.ServerName,
					"username":          c.RemoteUsername,
					"webhook_url":       fullWebhookURL,
					"webhook_secret":    c.WebhookSecret,
					"allowed_libraries": allowedLibs,
					"token_configured":  c.ServerToken != "",
				}
			}
		}
	}
	if trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID); err == nil {
		for _, t := range trackers {
			var refreshErr error
			if (t.Tracker == "trakt" || t.Tracker == "simkl") && t.IsEnabled && t.ExpiresAt != nil && time.Now().After(*t.ExpiresAt) &&
				strings.TrimSpace(t.AuthError) == "" && strings.TrimSpace(t.RefreshToken) != "" && strings.TrimSpace(t.ClientID) != "" {
				if mod, ok := s.ProviderRegistry().GetTracker(t.Tracker); ok {
					if binding, bindErr := s.buildTrackerAccountBinding(r.Context(), t.Tracker, t.Tracker, u.ID); bindErr == nil {
						refreshCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
						_, refreshErr = mod.OpenAccount(refreshCtx, binding)
						cancel()
						if fresh, loadErr := s.db.GetTrackerAuth(r.Context(), u.ID, t.Tracker); loadErr == nil && fresh != nil {
							t = *fresh
						}
					}
				}
			}

			tUsername := t.TrackerUsername
			if tUsername == "authenticated" {
				tUsername = ""
			}
			expired := t.ExpiresAt != nil && time.Now().After(*t.ExpiresAt)
			authErr := strings.TrimSpace(t.AuthError)
			needsReauth := t.IsEnabled && (authErr != "" || (expired && strings.TrimSpace(t.RefreshToken) == ""))
			if !needsReauth && refreshErr != nil && expired {
				needsReauth = true
				authErr = refreshErr.Error()
			}
			connected := t.IsEnabled && !needsReauth
			status := "disconnected"
			if needsReauth {
				status = "expired"
			} else if connected {
				status = "connected"
			}

			trackerInfo := map[string]any{
				"connected":    connected,
				"needs_reauth": needsReauth,
				"status":       status,
				"username":     tUsername,
				"client_id":    t.ClientID,
				"sync_ready":   connected && ((t.Tracker != "simkl" && t.Tracker != "trakt") || strings.TrimSpace(t.ClientID) != ""),
			}
			if t.ExpiresAt != nil {
				trackerInfo["expires_at"] = t.ExpiresAt.UTC().Format(time.RFC3339)
			}
			if needsReauth {
				msg := authErr
				if msg == "" {
					msg = "Session expired — reconnect required"
				}
				trackerInfo["last_error"] = msg
				trackerInfo["sync_warning"] = msg
			} else if connected && (t.Tracker == "simkl" || t.Tracker == "trakt") && strings.TrimSpace(t.ClientID) == "" {
				trackerInfo["sync_warning"] = "Client ID missing; enter it in Connections and authorize again"
			}
			resp[t.Tracker] = trackerInfo
			if t.Tracker == "myanimelist" {
				resp["mal"] = trackerInfo
			} else if t.Tracker == "mal" {
				resp["myanimelist"] = trackerInfo
			}
		}
	}

	syncData := map[string]any{
		"dry_run":                     s.isDryRun.Load(),
		"excluded_collections":        []string{},
		"excluded_tags":               []string{},
		"excluded_genres":             []string{},
		"cache_posters_on_disk":       true,
		"poster_cache_retention_days": s.posterCacheRetentionDays(r.Context()),
		"trakt_episode_suggestions":   false,
	}
	triggers := s.loadSyncTriggerSettings(r.Context(), u.ID)
	syncData["scan_modes"] = triggers.ScanModes
	syncData["poll_interval"] = triggers.PollInterval
	syncData["scan_interval"] = triggers.ScanInterval
	maintenance := s.loadSyncMaintenanceSettings(r.Context(), u.ID)
	refresh := s.loadMappingRefreshSettings(r.Context())
	syncData["completed_retention"] = maintenance.CompletedRetention
	syncData["dead_retention"] = maintenance.DeadRetention
	syncData["backup_retention_days"] = maintenance.BackupRetentionDays
	syncData["rebuild_schedule"] = refresh.Schedule
	syncData["anime_mappings_url"] = refresh.AnimeURL
	syncData["manga_mappings_url"] = refresh.MangaURL
	syncData["mappings_url"] = refresh.MangaURL
	if settings, err := s.db.GetSyncSettings(r.Context(), u.ID); err == nil && settings != nil {
		syncData["auto_complete"] = settings.AutoComplete
		syncData["auto_rewatch"] = settings.AutoRewatch
		syncData["auto_resume_abandoned"] = settings.AutoResumeAbandoned
		syncData["allow_rollback"] = false
		syncData["mirror_series_in_anime"] = false
		syncData["cache_posters_on_disk"] = true
		syncData["backfill_previous_episodes"] = settings.BackfillPreviousEpisodes
		syncData["trakt_episode_suggestions"] = settings.TraktEpisodeSuggestions
	}
	if rules, err := s.db.GetSyncRules(r.Context(), u.ID); err == nil && rules != nil {
		if rules.ExcludedCollections != nil {
			syncData["excluded_collections"] = rules.ExcludedCollections
		}
		if rules.ExcludedTags != nil {
			syncData["excluded_tags"] = rules.ExcludedTags
		}
		if rules.ExcludedGenres != nil {
			syncData["excluded_genres"] = rules.ExcludedGenres
		}
		syncData["search_fallback_threshold"] = rules.SearchFallbackThreshold
		syncData["novel_catalog_lookup"] = rules.NovelCatalogLookup
		syncData["novel_skip_missing_review"] = rules.NovelSkipMissingReview
		syncData["private_adult_anime"] = rules.PrivateAdultAnime
		syncData["private_adult_reading"] = rules.PrivateAdultReading
		syncData["rule_progress"] = rules.ProgressEnabled()
		syncData["rule_status"] = rules.StatusEnabled()
		syncData["watchlist_sync"], _ = s.db.WatchlistSyncEnabled(r.Context(), u.ID, rules)
		syncData["rule_user_rating"] = rules.UserRating
		syncData["rule_rating_requires_completed"] = rules.RatingRequiresCompleted
		syncData["rule_started_at"] = rules.StartedAt
		syncData["rule_finished_at"] = rules.FinishedAt
		syncData["rule_update_dates_on_rewatch"] = rules.UpdateDatesOnRewatch
		syncData["rule_update_dates_on_reread"] = rules.UpdateDatesOnReread
		syncData["rule_repeats"] = rules.Repeats
		syncData["scrobble_threshold"] = rules.ScrobbleThreshold
	}
	resp["sync"] = syncData

	writeJSON(w, http.StatusOK, resp)
}

// ============================================================================
// Ambiguous Match Review Queue Handlers
// ============================================================================

func (s *Server) handleReview(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	items, err := s.db.GetReviews(r.Context(), scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load review items")
		return
	}
	if items == nil {
		items = []model.ReviewItem{}
	}
	visible := items[:0]
	readingSkipByUser := make(map[string]bool)
	for _, item := range items {
		var scope struct {
			MediaType string `json:"media_type"`
		}
		_ = json.Unmarshal([]byte(item.SourceScope), &scope)
		if model.IsReadingMediaType(scope.MediaType) && item.TargetID == "" && item.CandidateTargetID == "" {
			skip, known := readingSkipByUser[item.UserID]
			if !known {
				if rules, rulesErr := s.db.GetSyncRules(r.Context(), item.UserID); rulesErr == nil {
					skip = rules.NovelSkipMissingReview
				}
				readingSkipByUser[item.UserID] = skip
			}
			if skip && !readingReviewRequiresDecision(item.SourceScope) {
				continue
			}
		}
		visible = append(visible, item)
	}
	items = visible
	for i := range items {
		provider := strings.ToLower(items[i].TargetProvider)
		if provider == "myanimelist" {
			provider = "mal"
		}
		id := items[i].CandidateTargetID
		if id == "" {
			id = items[i].TargetID
		}
		if id == "" || (provider != "mal" && provider != "anilist") {
			continue
		}
		if cached, err := s.db.GetCatalogEpisodeCount(r.Context(), provider, id); err == nil && cached != nil {
			items[i].CatalogEpisodes = &cached.TotalEpisodes
			items[i].CatalogStatus = cached.ReleaseStatus
		}
	}
	items = s.groupTraktEpisodeSuggestions(r.Context(), items)
	writeJSON(w, http.StatusOK, items)
}

func parseEpisodeRange(value string) (int, int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, errors.New("range is empty")
	}
	parts := strings.Split(value, "-")
	start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || start < 0 {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	if len(parts) == 1 {
		return start, start, nil
	}
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	endText := strings.TrimSpace(parts[1])
	if endText == "" {
		return start, 2147483647, nil
	}
	end, err := strconv.Atoi(endText)
	if err != nil || end < start {
		return 0, 0, fmt.Errorf("invalid range %q", value)
	}
	return start, end, nil
}

func (s *Server) requeueApprovedReview(ctx context.Context, review *model.ReviewItem) error {
	if review == nil || review.Status != "approved" || strings.TrimSpace(review.TargetID) == "" {
		return nil
	}
	if strings.TrimSpace(review.TargetProvider) == "" {
		return fmt.Errorf("cannot requeue review %s without a target tracker", review.ID)
	}
	var metadata struct {
		MediaType         string `json:"media_type"`
		VideoFormat       string `json:"video_format"`
		SourceMediaItemID string `json:"source_media_item_id"`
		IdempotencyKey    string `json:"idempotency_key"`
		TargetSeason      *int   `json:"target_season"`
		WatchedAt         string `json:"watched_at"`
		Historical        bool   `json:"historical"`
		Year              int    `json:"source_year"`
		Volume            *int   `json:"volume_number"`
		UntypedScrobble   bool   `json:"untyped_scrobble"`
	}
	if json.Unmarshal([]byte(review.SourceScope), &metadata) != nil || s.outboxRepo == nil {
		return nil
	}
	if metadata.MediaType == "" {
		return nil
	}
	if metadata.IdempotencyKey == "" {
		metadata.IdempotencyKey = "review:" + review.ID
	}
	targetMediaID := trackerIDPrefix(review.TargetProvider) + ":" + review.TargetID
	if model.IsReadingMediaType(metadata.MediaType) && !metadata.UntypedScrobble {
		resumed, err := s.db.ResumeReadingReviews(ctx, review, metadata.SourceMediaItemID, targetMediaID)
		if err != nil || resumed {
			return err
		}
	}
	resumed, err := s.db.ResumeApprovedReview(ctx, review.UserID, review.TargetProvider, metadata.IdempotencyKey, targetMediaID)
	if err != nil {
		return err
	}
	if resumed {
		return nil
	}

	if exists, err := s.db.ReviewTaskExists(ctx, review.UserID, review.TargetProvider,
		metadata.IdempotencyKey, metadata.IdempotencyKey+":review:"+review.ID); err != nil {
		return fmt.Errorf("check resumed review task: %w", err)
	} else if exists {
		return nil
	}

	season := review.Season
	if season < 0 {
		season = 1
	}

	episode := review.Episode
	if strings.TrimSpace(review.ProposedSrcRange) != "" {
		if start, _, err := parseEpisodeRange(review.ProposedSrcRange); err == nil && start > 0 {
			episode = start
		}
	}
	if episode < 1 {
		episode = 1
	}

	mediaItemID := metadata.SourceMediaItemID
	if mediaItemID == "" {
		if review.SourceProvider != "" && review.SourceID != "" && review.SourceProvider != "title" {
			mediaItemID = review.SourceProvider + ":" + review.SourceID
		} else {
			mediaItemID = review.SourceID
		}
	}

	item := &model.OutboxItem{
		ID:             uuid.NewString(),
		IdempotencyKey: metadata.IdempotencyKey + ":review:" + review.ID,
		UserID:         review.UserID,
		Tracker:        review.TargetProvider,
		MediaType:      metadata.MediaType,
		VideoFormat:    metadata.VideoFormat,
		MediaItemID:    mediaItemID,
		TargetMediaID:  targetMediaID,
		SeriesTitle:    review.SeriesTitle,
		Year:           metadata.Year,
		VolumeNumber:   metadata.Volume,
		SeasonNumber:   season,
		EpisodeNumber:  episode,
		Status:         "pending",
		MaxRetries:     5,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}

	origObs, err := s.db.GetPlaybackObservation(ctx, review.ID)
	if err != nil {
		return fmt.Errorf("load review playback observation: %w", err)
	}
	if origObs != nil {
		taskObs := *origObs
		taskObs.MediaType = metadata.MediaType
		taskObs.MediaItemID = mediaItemID
		taskObs.SeriesTitle = review.SeriesTitle
		taskObs.SeasonNumber = season
		taskObs.EpisodeNumber = episode
		if err := s.db.SavePlaybackObservation(ctx, item.ID, &taskObs); err != nil {
			return fmt.Errorf("persist task playback observation: %w", err)
		}
	} else if metadata.WatchedAt != "" || metadata.Historical {
		var watchedAt *time.Time
		if metadata.WatchedAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, metadata.WatchedAt); err == nil {
				watchedAt = &t
			}
		}
		fallbackObs := &model.PlaybackObservation{
			SourceKey:     review.SourceID,
			MediaType:     metadata.MediaType,
			MediaItemID:   mediaItemID,
			SeriesTitle:   review.SeriesTitle,
			SeasonNumber:  season,
			EpisodeNumber: episode,
			WatchedAt:     watchedAt,
			Historical:    metadata.Historical,
		}
		if err := s.db.SavePlaybackObservation(ctx, item.ID, fallbackObs); err != nil {
			return fmt.Errorf("persist task fallback observation: %w", err)
		}
	}

	return s.outboxRepo.Enqueue(ctx, item)
}

type reviewApproveReq struct {
	VideoFormat      string `json:"video_format"`
	MediaType        string `json:"media_type"`
	TargetID         string `json:"target_id"`
	SourceRange      string `json:"source_range"`
	TargetRange      string `json:"target_range"`
	TargetSeason     *int   `json:"target_season"`
	ApproveSiblings  bool   `json:"approve_siblings"`
	AcceptSuggestion bool   `json:"accept_suggestion"`
}

func (s *Server) normalizeTrackerID(tracker, raw string) (string, error) {
	canonicalTracker := trackerIDPrefix(tracker)
	raw = strings.TrimSpace(raw)
	if prefix, value, ok := strings.Cut(raw, ":"); ok && (strings.EqualFold(prefix, canonicalTracker) || strings.EqualFold(prefix, tracker)) {
		raw = strings.TrimSpace(value)
	}
	if raw == "" {
		return "", fmt.Errorf("target ID cannot be empty")
	}

	if reg := s.ProviderRegistry(); reg != nil {
		if mod, ok := reg.GetTracker(tracker); ok {
			if validator, ok := mod.(contracts.TargetIDValidator); ok {
				return validator.ValidateTargetID(context.Background(), raw)
			}
			for _, ch := range raw {
				if !(ch >= 'a' && ch <= 'z') && !(ch >= 'A' && ch <= 'Z') && !(ch >= '0' && ch <= '9') && ch != '-' && ch != '_' && ch != '.' {
					return "", fmt.Errorf("invalid identifier for %s: contains unsupported characters", tracker)
				}
			}
			return raw, nil
		}
	}

	return normalizeManualTrackerID(tracker, raw)
}

func (s *Server) handleReviewApprove(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Review ID required")
		return
	}
	review, err := s.db.GetReviewByID(r.Context(), id)
	if err != nil || review == nil {
		writeError(w, http.StatusNotFound, "Review not found")
		return
	}
	if u.Role != "admin" && review.UserID != u.ID {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}

	var req reviewApproveReq
	_ = readJSON(r, &req)
	if database.IsWatchlistImportReview(review) {
		s.handleWatchlistImportApproval(w, r, review, req.TargetID)
		return
	}
	if req.AcceptSuggestion && req.VideoFormat == "" {
		s.handleTraktSuggestionApproval(w, r, review)
		return
	}
	if req.VideoFormat == "" && s.traktEpisodeSuggestionsEnabled(r.Context(), review.UserID) && database.ReviewEpisodeSuggestion(review) != nil {
		s.handleTraktSuggestionEditedApproval(w, r, review, req)
		return
	}
	if strings.TrimSpace(review.TargetProvider) == "" {
		writeError(w, http.StatusBadRequest, "Review has no target tracker")
		return
	}
	targetInput := strings.TrimSpace(req.TargetID)
	if targetInput == "" {
		targetInput = review.TargetID
	}
	targetID, err := s.normalizeTrackerID(review.TargetProvider, targetInput)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sourceRange := strings.TrimSpace(req.SourceRange)
	if sourceRange == "" {
		sourceRange = review.ProposedSrcRange
	}
	targetRange := strings.TrimSpace(req.TargetRange)
	if targetRange == "" {
		targetRange = review.ProposedTargetRange
	}
	if req.TargetSeason != nil && *req.TargetSeason < 0 {
		writeError(w, http.StatusBadRequest, "Target season cannot be negative")
		return
	}
	toRequeue := []*model.ReviewItem{review}
	var siblingReviews []model.ReviewItem
	skippedSiblings := 0
	if req.ApproveSiblings {
		reviewOrig := strings.TrimSpace(review.CandidateTargetID)
		if reviewOrig == "" {
			reviewOrig = strings.TrimSpace(review.TargetID)
		}
		reviewOrigNorm, origErr := s.normalizeTrackerID(review.TargetProvider, reviewOrig)
		if siblings, err := s.db.GetReviews(r.Context(), review.UserID); err == nil {
			for i := range siblings {
				sibling := siblings[i]
				if sibling.ID != review.ID && sibling.Status == "pending" && sibling.SeriesTitle == review.SeriesTitle && sibling.SourceProvider == review.SourceProvider && sibling.SourceID == review.SourceID && sibling.Season == review.Season && sibling.Episode == review.Episode && strings.TrimSpace(sibling.CandidateTargetID) != "" {
					if database.ReviewEpisodeSuggestion(&sibling) != nil {
						// Trakt episode proposals require their own visible decision.
						skippedSiblings++
						continue
					}
					if sibling.TargetProvider != review.TargetProvider && (reviewOrig == "" || origErr != nil || reviewOrigNorm != targetID) {
						// Overriding a wrong candidate ID on one tracker must not
						// auto-approve the rejected candidate's counterpart elsewhere.
						skippedSiblings++
						continue
					}
					// A sibling proposed for the same source episode as this review
					// shares the user's (possibly widened) range. Only siblings that
					// were proposed a different range need their own decision.
					if (sibling.ProposedSrcRange != "" && sibling.ProposedSrcRange != review.ProposedSrcRange && sibling.ProposedSrcRange != sourceRange) ||
						(sibling.ProposedTargetRange != "" && sibling.ProposedTargetRange != review.ProposedTargetRange && sibling.ProposedTargetRange != targetRange) {
						skippedSiblings++
						continue
					}
					siblingReviews = append(siblingReviews, sibling)
				}
			}
		}
	}

	if err := s.db.ApproveReviewWithFormat(r.Context(), id, targetID, sourceRange, targetRange, req.TargetSeason, false, req.MediaType, req.VideoFormat); err != nil {
		if errors.Is(err, database.ErrVideoReviewConflict) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to approve review: %v", err))
		return
	}
	var approvalErrors []string
	for i := range siblingReviews {
		sibling := &siblingReviews[i]
		siblingID, err := s.normalizeTrackerID(sibling.TargetProvider, sibling.CandidateTargetID)
		if err == nil {
			var siblingSeason *int
			if sibling.TargetProvider == review.TargetProvider {
				siblingSeason = req.TargetSeason
			}
			err = s.db.ApproveReviewWithMapping(r.Context(), sibling.ID, siblingID, sourceRange, targetRange, siblingSeason, false)
		}
		if err != nil {
			approvalErrors = append(approvalErrors, fmt.Sprintf("%s: %v", sibling.TargetProvider, err))
			continue
		}
		toRequeue = append(toRequeue, sibling)
	}
	for _, approved := range toRequeue {
		if refreshed, refreshErr := s.db.GetReviewByID(r.Context(), approved.ID); refreshErr == nil && refreshed != nil {
			approved = refreshed
		}
		if err := s.resumeReviewDecision(r.Context(), approved); err != nil {
			approvalErrors = append(approvalErrors, fmt.Sprintf("%s retry: %v", approved.TargetProvider, err))
		}
	}

	status := "ok"
	if len(approvalErrors) > 0 || skippedSiblings > 0 {
		status = "partial"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           status,
		"approved_count":   len(toRequeue),
		"skipped_siblings": skippedSiblings,
		"errors":           approvalErrors,
		"message":          "Review approved and sync task resumed",
	})
}

func (s *Server) handleReviewApproveAll(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	count, err := s.db.ApproveAllReviews(r.Context(), scope)
	resumed, requeueErrors := s.resumePendingReviewDecisions(r.Context(), scope, true)
	if err != nil {
		requeueErrors = append(requeueErrors, err.Error())
	}
	status := "ok"
	if len(requeueErrors) > 0 {
		status = "partial"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         status,
		"count":          count,
		"resumed_count":  resumed,
		"requeue_errors": requeueErrors,
	})
}

func (s *Server) handleReviewReject(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Review ID required")
		return
	}
	review, err := s.db.GetReviewByID(r.Context(), id)
	if err != nil || review == nil {
		writeError(w, http.StatusNotFound, "Review not found")
		return
	}
	if u.Role != "admin" && review.UserID != u.ID {
		writeError(w, http.StatusForbidden, "Access denied")
		return
	}
	if database.IsWatchlistImportReview(review) {
		if err := s.db.RejectWatchlistImport(r.Context(), review.UserID, review.ID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if s.traktEpisodeSuggestionsEnabled(r.Context(), review.UserID) && database.ReviewEpisodeSuggestion(review) != nil {
		s.handleTraktSuggestionRejection(w, r, review)
		return
	}

	if err := s.db.RejectReview(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to reject review")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": "Review rejected",
	})
}

// ============================================================================
// Dead-Letter Queue (DLQ) Handlers
// ============================================================================

func (s *Server) handleDLQ(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	items, err := s.db.GetDLQItems(r.Context(), scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load DLQ")
		return
	}

	usersMap := make(map[string]string)
	if allUsers, err := s.db.GetAllUsers(r.Context()); err == nil {
		for _, usr := range allUsers {
			usersMap[usr.ID] = usr.Username
		}
	}

	resp := make([]map[string]any, 0, len(items))
	for _, it := range items {
		uName := usersMap[it.UserID]
		if uName == "" {
			uName = it.UserID
		}
		resp = append(resp, formatEventItem(it, uName))
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDLQRetry(w http.ResponseWriter, r *http.Request) {
	if !s.ownsDLQEvent(w, r) {
		return
	}
	s.handleEventRetry(w, r)
}

func (s *Server) handleDLQRetryAll(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	count, err := s.db.RetryAllDLQItems(r.Context(), scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to retry all DLQ items")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"retried_count": count,
		"message":       fmt.Sprintf("Re-queued %d failed events", count),
	})
}

func (s *Server) handleDLQDelete(w http.ResponseWriter, r *http.Request) {
	if !s.ownsDLQEvent(w, r) {
		return
	}
	s.handleEventDelete(w, r)
}

func (s *Server) ownsDLQEvent(w http.ResponseWriter, r *http.Request) bool {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return false
	}
	item, err := s.db.GetOutboxItemByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to find event")
		return false
	}
	if item == nil || (item.UserID != u.ID && item.UserID != u.Username) {
		writeError(w, http.StatusNotFound, "Event not found")
		return false
	}
	return true
}

func (s *Server) handleDLQDismissAll(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	count, err := s.db.DismissDLQ(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to dismiss DLQ items")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "dismissed_count": count})
}

// ============================================================================
// Manual Overrides Handlers
// ============================================================================

func (s *Server) handleOverrides(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	scope := u.ID
	items, err := s.db.GetOverrides(r.Context(), scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load overrides")
		return
	}
	if items == nil {
		items = []model.OverrideRule{}
	}
	for i := range items {
		if title, lookupErr := s.db.GetOverrideSourceTitle(r.Context(), items[i]); lookupErr == nil {
			items[i].SourceTitle = title
		}
		if items[i].SourceTitle == "" && s.mappingsSvc != nil {
			var mapped *mappings.Entry
			var scope struct {
				MediaType    string `json:"media_type"`
				SourceSeason *int   `json:"source_season"`
			}
			_ = json.Unmarshal([]byte(items[i].SourceScope), &scope)
			switch items[i].SourceProvider {
			case "tvdb", "tvdb_show":
				if scope.SourceSeason != nil {
					mapped = s.mappingsSvc.FindByTVDB(items[i].SourceID, *scope.SourceSeason)
				} else {
					mapped = s.mappingsSvc.FindByTVDB(items[i].SourceID, 1)
				}
			case "tmdb", "tmdb_show":
				if scope.SourceSeason != nil {
					mapped = s.mappingsSvc.FindByTMDB(items[i].SourceID, *scope.SourceSeason)
				} else {
					mapped = s.mappingsSvc.FindByTMDB(items[i].SourceID, 1)
				}
			case "anilist":
				if id, parseErr := strconv.Atoi(items[i].SourceID); parseErr == nil {
					if scope.MediaType != "" {
						mapped = s.mappingsSvc.FindByAniListForType(id, scope.MediaType)
					} else {
						mapped = s.mappingsSvc.FindByAniList(id)
					}
				}
			case "mal", "myanimelist":
				if id, parseErr := strconv.Atoi(items[i].SourceID); parseErr == nil {
					if scope.MediaType != "" {
						mapped = s.mappingsSvc.FindByMALForType(id, scope.MediaType)
					} else {
						mapped = s.mappingsSvc.FindByMAL(id)
					}
				}
			}
			if mapped != nil {
				items[i].SourceTitle = mapped.Title
			}
		}
	}
	writeJSON(w, http.StatusOK, items)
}

// ============================================================================
// Formatting & Scoping Helpers
// ============================================================================

func resolveUserScope(u *model.User, r *http.Request) string {
	if u == nil {
		return ""
	}
	if u.Role == "admin" {
		userParam := strings.TrimSpace(r.URL.Query().Get("user"))
		if userParam == "" || userParam == "all" {
			return ""
		}
		if strings.EqualFold(userParam, "me") || strings.EqualFold(userParam, "current") {
			return u.ID
		}
		return userParam
	}
	return u.ID
}

func formatEventItem(it model.OutboxItem, username ...string) map[string]any {
	outcome := "PENDING"
	if it.Status == "completed" {
		outcome = "SYNCED"
	} else if it.Status == "dead" {
		outcome = "FAILED"
	} else if it.Status == "review" {
		outcome = "REVIEW"
	} else if it.Status == "review_rejected" {
		outcome = "REJECTED"
	} else if it.Status == "simulated" {
		outcome = "SIMULATED"
	} else if it.Status == "deleted" {
		outcome = "DELETED"
	} else if it.Status == "undone" {
		outcome = "UNDONE"
	} else if it.Status == "superseded" {
		outcome = "SUPERSEDED"
	}

	var lastErrStr string
	if it.LastError != nil {
		lastErrStr = *it.LastError
	}

	isReading := it.MediaType == "manga" || it.MediaType == "manhwa" || it.MediaType == "manhua" || it.MediaType == "novel" || it.MediaType == "oneshot" || it.MediaType == "chapter" || it.MediaType == "reading" || it.MediaType == "plan_manga" || it.MediaType == "edit_manga" || it.MediaType == "rate_manga"
	serverName := "Unknown"
	libraryName := "Anime"
	progressDiff := fmt.Sprintf("E%d", it.EpisodeNumber)
	if isReading {
		serverName = "Reading Webhook"
		libraryName = "Manga"
		if it.VolumeNumber != nil && *it.VolumeNumber > 0 {
			progressDiff = fmt.Sprintf("Ch.%d (Vol.%d)", it.EpisodeNumber, *it.VolumeNumber)
		} else {
			progressDiff = fmt.Sprintf("Ch.%d", it.EpisodeNumber)
		}
	} else if it.MediaType == "show" || it.MediaType == "series" {
		libraryName = "Series"
		season := it.SeasonNumber
		if season < 0 {
			season = 1
		}
		progressDiff = fmt.Sprintf("S%dE%d", season, it.EpisodeNumber)
	} else if it.MediaType == "movie" {
		libraryName = "Movies"
	}
	if !isReading && strings.HasPrefix(it.IdempotencyKey, model.DirectVideoKeyPrefix) {
		serverName = "Scrobble API"
	}
	if strings.HasPrefix(it.MediaType, "plan_") {
		serverName = watchlistSourceLabel(it.IdempotencyKey)
		progressDiff = "Planning"
		if it.MediaType == "plan_show" {
			libraryName = "Series"
		} else if it.MediaType == "plan_movie" {
			libraryName = "Movies"
		}
	}
	if strings.HasPrefix(it.MediaType, "edit_") {
		serverName = "Dango Library"
	}
	if strings.HasPrefix(it.MediaType, "rate_") {
		serverName = "Dango Library"
		if strings.HasPrefix(it.IdempotencyKey, "plex-rating:") {
			serverName = "Plex"
		} else if strings.HasPrefix(it.IdempotencyKey, "jellyfin-rating:") {
			serverName = "Jellyfin"
		}
		progressDiff = "Rating"
		if it.MediaType == "rate_show" {
			libraryName = "Series"
		} else if it.MediaType == "rate_movie" {
			libraryName = "Movies"
		}
	}

	displayName := it.UserID
	if len(username) > 0 && username[0] != "" {
		displayName = username[0]
	}

	event := map[string]any{
		"id":                        it.ID,
		"user_id":                   it.UserID,
		"user":                      displayName,
		"username":                  displayName,
		"series_title":              it.SeriesTitle,
		"year":                      it.Year,
		"episode":                   it.EpisodeNumber,
		"episode_number":            it.EpisodeNumber,
		"season":                    it.SeasonNumber,
		"season_number":             it.SeasonNumber,
		"completion_check_required": it.CompletionCheckRequired,
		"season_fully_watched":      it.SeasonFullyWatched,
		"total_episodes":            0,
		"volume_number":             it.VolumeNumber,
		"status":                    it.Status,
		"tracker":                   it.Tracker,
		"target_media_id":           resolvedTrackerID(it.Tracker, it.TargetMediaID),
		"source_media_id":           it.MediaItemID,
		"media_item_id":             it.MediaItemID,
		"media_type":                it.MediaType,
		"rating_group":              it.IdempotencyKey,
		"outcome":                   outcome,
		"server":                    serverName,
		"source_type":               eventSourceType(serverName),
		"library":                   libraryName,
		"latency_ms":                42,
		"retry_count":               it.RetryCount,
		"attempts":                  it.RetryCount,
		"max_retries":               it.MaxRetries,
		"max_attempts":              it.MaxRetries,
		"last_error":                lastErrStr,
		"next_retry_at":             it.NextRetryAt,
		"created_at":                it.CreatedAt.Format(time.RFC3339),
		"updated_at":                it.UpdatedAt.Format(time.RFC3339),
		"progress_diff":             progressDiff,
		"raw_payload":               fmt.Sprintf(`{"series_title":%q,"year":%d,"episode":%d,"season":%d,"tracker":%q,"completion_check_required":%t,"season_fully_watched":%t}`, it.SeriesTitle, it.Year, it.EpisodeNumber, it.SeasonNumber, it.Tracker, it.CompletionCheckRequired, it.SeasonFullyWatched),
		"payload_kind":              "event_summary",
	}
	if key := model.ReadingWorkKey(it.IdempotencyKey); key != "" {
		event["reading_work_key"] = key
		event["reading_epoch"] = strings.SplitN(it.IdempotencyKey, ":", 3)[1]
	}
	return event
}

func (s *Server) attachPreviousProgress(ctx context.Context, eventID string, event map[string]any) {
	if event == nil || s.db == nil {
		return
	}
	if format, err := s.db.GetVideoFormat(ctx, eventID); err == nil && format != "" {
		event["video_format"] = format
	}
	if obs, err := s.db.GetPlaybackObservation(ctx, eventID); err == nil && obs != nil {
		if strings.HasPrefix(obs.SourceKey, "silo:") {
			event["server"] = "Silo"
		} else if strings.HasPrefix(obs.SourceKey, "jellyfin:") {
			event["server"] = "Jellyfin"
		} else if strings.HasPrefix(obs.SourceKey, "plex:") {
			event["server"] = "Plex"
		} else if strings.HasPrefix(obs.SourceKey, model.DirectVideoKeyPrefix) {
			event["server"] = "Scrobble API"
		}
	}
	if fmt.Sprint(event["server"]) == "Unknown" && !model.IsReadingMediaType(fmt.Sprint(event["media_type"])) {
		if tokenHash, err := s.db.ScrobbleEventTokenHash(ctx, eventID); err == nil && tokenHash != "" {
			event["server"] = "Scrobble API"
		}
	}
	event["source_type"] = eventSourceType(fmt.Sprint(event["server"]))
	mediaType := fmt.Sprint(event["media_type"])
	if model.IsReadingMediaType(mediaType) {
		var raw string
		if err := s.db.SQLDB().QueryRowContext(ctx, "SELECT input_json FROM reading_snapshot_inputs WHERE event_id=?", eventID).Scan(&raw); err == nil {
			event["reading_input"] = json.RawMessage(raw)
		}
		if prefix := trackerIDPrefix(fmt.Sprint(event["tracker"])); prefix == "mal" {
			event["unsupported_fields"] = []string{"num_times_reread"}
		}
		if title := s.readingCatalogTitle(ctx, fmt.Sprint(event["user_id"]), fmt.Sprint(event["media_item_id"]), mediaType); title != "" {
			event["media_title"] = title
		}
	}
	if previous, err := s.db.GetPreviousProgress(ctx, eventID); err == nil && previous != nil {
		event["previous_progress"] = *previous
	}
	if strings.HasPrefix(fmt.Sprint(event["media_type"]), "rate_") {
		if change, err := s.db.GetRatingChange(ctx, eventID); err == nil && change != nil {
			event["score"] = change.Score
			event["progress_diff"] = fmt.Sprintf("Rating %.1f/10", change.Score)
			if change.Score == 0 {
				event["progress_diff"] = "Rating removed"
			}
		}
	}
	if snapshot, err := s.db.GetUndoSnapshot(ctx, eventID); err == nil && snapshot != nil {
		undoBlocked := snapshot.UndoBlockedBy != ""
		event["undo_blocked"] = undoBlocked
		if undoBlocked {
			event["undo_blocked_by"] = snapshot.UndoBlockedBy
		}
		event["can_undo"] = event["status"] == "completed" && snapshot.UndoneAt == nil && !undoBlocked && s.isUndoSupported(fmt.Sprint(event["tracker"]), fmt.Sprint(event["media_type"]), snapshot)
		event["undo_before"] = snapshot.Before
		// History writes save an empty After until the tracker confirms the
		// result. That placeholder is unknown, rather than progress reset to 0.
		// An observed absence and a removed rating still have explicit markers.
		if (event["status"] == "completed" || event["status"] == "undone" || event["status"] == "deleted" || event["status"] == "superseded") && (snapshot.After.Exists || snapshot.After.WatchStateComplete || snapshot.After.Score != nil) {
			event["sync_after"] = snapshot.After
		}
	}
	if state, err := s.db.GetEventStates(ctx, eventID); err == nil && state != nil {
		event["sync_before"] = state.Before
		event["sync_after"] = state.After
		if model.IsReadingMediaType(mediaType) && event["status"] == "completed" && event["undo_before"] == nil && state.Before.Exists && reflect.DeepEqual(state.Before, state.After) {
			event["sync_result"] = "already_current"
		}
	}
	mediaType = strings.ToLower(mediaType)
	if mediaType != "show" && mediaType != "series" && mediaType != "edit_show" {
		return
	}
	// Timeline states describe one native season. The persisted snapshots stay
	// complete for Undo; SIMKL's series-wide counter has its own explicit name.
	type seasonState struct {
		database.TrackerState
		Progress           *int                      `json:"progress"`
		ProgressSeason     *int                      `json:"progress_season,omitempty"`
		ProgressScope      string                    `json:"progress_scope"`
		SeriesWatchedCount *int                      `json:"series_watched_count,omitempty"`
		Episodes           []database.TrackerEpisode `json:"episodes"`
	}
	keys := []string{"sync_after", "sync_before", "undo_before"}
	states := make(map[string]database.TrackerState)
	for _, key := range keys {
		if state, ok := event[key].(database.TrackerState); ok {
			states[key] = state
		}
	}
	var fallbackSeason *int
	seasons := make(map[int]bool)
	for _, key := range keys {
		state, exists := states[key]
		if !exists {
			continue
		}
		if fallbackSeason == nil && state.ProgressSeason != nil && *state.ProgressSeason >= 0 {
			fallbackSeason = state.ProgressSeason
		}
		for _, episode := range state.Episodes {
			if episode.Season >= 0 && episode.Number > 0 {
				seasons[episode.Season] = true
			}
		}
	}
	if fallbackSeason == nil {
		sourceSeason, ok := event["season_number"].(int)
		if !ok {
			sourceSeason, _ = event["season"].(int)
		}
		if sourceSeason < 0 {
			sourceSeason = 1
		}
		var deltaSeason *int
		beforeState, hasBefore := states["sync_before"]
		if !hasBefore {
			beforeState, hasBefore = states["undo_before"]
		}
		afterState, hasAfter := states["sync_after"]
		if hasBefore && hasAfter {
			deltaSeasons := make(map[int]bool)
			beforeMap := make(map[database.TrackerEpisode]bool, len(beforeState.Episodes))
			for _, ep := range beforeState.Episodes {
				beforeMap[ep] = true
			}
			for _, ep := range afterState.Episodes {
				if !beforeMap[ep] {
					deltaSeasons[ep.Season] = true
				}
			}
			afterMap := make(map[database.TrackerEpisode]bool, len(afterState.Episodes))
			for _, ep := range afterState.Episodes {
				afterMap[ep] = true
			}
			for _, ep := range beforeState.Episodes {
				if !afterMap[ep] {
					deltaSeasons[ep.Season] = true
				}
			}
			if len(deltaSeasons) == 1 {
				for s := range deltaSeasons {
					sCopy := s
					deltaSeason = &sCopy
				}
			}
		}
		if deltaSeason != nil {
			if seasons[sourceSeason] || len(seasons) == 1 {
				fallbackSeason = deltaSeason
			}
		} else if len(seasons) == 1 {
			// Older mapped events can name source S2 while their native
			// snapshot contains only destination S1 episodes.
			for season := range seasons {
				sCopy := season
				fallbackSeason = &sCopy
			}
		} else if !hasAfter && seasons[sourceSeason] {
			fallbackSeason = &sourceSeason
		} else if len(seasons) == 0 {
			// An observed empty list still has zero progress in any season.
			empty := len(states) > 0
			for _, state := range states {
				empty = empty && state.Progress == 0
			}
			if empty {
				fallbackSeason = &sourceSeason
			}
		}
	}
	for _, key := range keys {
		state, exists := states[key]
		if !exists {
			continue
		}
		season := fallbackSeason
		if state.ProgressSeason != nil && *state.ProgressSeason >= 0 {
			season = state.ProgressSeason
		}
		projected := seasonState{TrackerState: state, ProgressSeason: season, ProgressScope: "season"}
		if strings.EqualFold(fmt.Sprint(event["tracker"]), "simkl") {
			count := state.Progress
			projected.SeriesWatchedCount = &count
		}
		if season != nil {
			progress := 0
			episodes := make([]database.TrackerEpisode, 0)
			seen := make(map[int]bool)
			for _, episode := range state.Episodes {
				if episode.Season == *season && episode.Number > 0 && !seen[episode.Number] {
					seen[episode.Number] = true
					episodes = append(episodes, episode)
					progress = max(progress, episode.Number)
				}
			}
			known := !state.Exists || len(episodes) > 0 || state.WatchStateComplete && (len(state.Episodes) > 0 || state.Progress == 0)
			if known {
				projected.Progress, projected.Episodes = &progress, episodes
			}
		}
		event[key] = projected
	}
	// Never leave an unscoped legacy count as a competing episode value.
	delete(event, "previous_progress")
	for _, key := range []string{"sync_before", "undo_before"} {
		if state, ok := event[key].(seasonState); ok {
			if state.Progress != nil {
				event["previous_progress"] = *state.Progress
			}
			break
		}
	}
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	if s.logBuf == nil {
		writeJSON(w, http.StatusOK, []LogEntry{})
		return
	}

	lvl := r.URL.Query().Get("level")
	mod := r.URL.Query().Get("module")
	if lvl != "" || mod != "" {
		writeJSON(w, http.StatusOK, s.logBuf.GetFiltered(lvl, mod))
		return
	}

	writeJSON(w, http.StatusOK, s.logBuf.GetAll())
}

func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if !(s.cfg != nil && s.cfg.DevMode) && AuthKindFromContext(r.Context()) == authKindAPIToken {
		writeError(w, http.StatusForbidden, "API tokens cannot access live logs")
		return
	}
	if u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "Streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Send initial comment to flush headers immediately through proxies.
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	if s.logBuf == nil {
		return
	}
	ch, unsubscribe := s.logBuf.Subscribe()
	defer unsubscribe()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case entry, ok := <-ch:
			if !ok {
				return
			}
			payload, err := json.Marshal(entry)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: log\ndata: %s\n\n", payload); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}
	rules, err := s.db.GetSyncRules(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load sync matching settings")
		return
	}

	settings, err := s.db.GetSyncSettings(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Failed to load sync settings")
		return
	}
	settings.AllowRollback, settings.MirrorSeriesInAnime = false, false
	// JSON is valid YAML 1.2. This is an honest diagnostic export, not a file
	// that the environment/flag based daemon pretends to load at startup.
	encoded, err := json.MarshalIndent(map[string]any{
		"kind": "dango-settings-diagnostic", "import_supported": false,
		"server":   map[string]any{"port": s.cfg.Port, "data_dir": s.cfg.DataDir, "debug": s.cfg.Debug, "dev_mode": s.cfg.DevMode},
		"database": map[string]any{"engine": "sqlite-wal", "path": s.cfg.DBPath},
		"sync":     settings, "rules": rules, "dry_run": s.isDryRun.Load(),
		"triggers":  s.loadSyncTriggerSettings(r.Context(), u.ID),
		"retention": s.loadSyncMaintenanceSettings(r.Context(), u.ID),
		"mappings":  s.loadMappingRefreshSettings(r.Context()),
	}, "", "  ")
	if err != nil {
		writeError(w, 500, "Failed to encode settings export")
		return
	}
	yamlConfig := "# Diagnostic snapshot; configure Dango through Settings and environment variables.\n" + string(encoded) + "\n"

	w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(yamlConfig))
}

// ============================================================================
// Sync Engine Control Handlers
// ============================================================================

func (s *Server) handleSyncPause(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	s.isPaused.Store(true)
	if s.outboxEngine != nil {
		s.outboxEngine.Pause()
	}
	if err := s.db.SetSetting(r.Context(), "sync_paused", "true"); err != nil {
		s.Log("ERROR", fmt.Sprintf("Could not persist sync pause for user %q: %v", u.Username, err))
		writeError(w, http.StatusInternalServerError, "Sync is paused for this process but its pause state could not be persisted")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"message":     "Sync engine paused",
		"sync_paused": true,
	})
}

func (s *Server) handleSyncResume(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	if err := s.db.SetSetting(r.Context(), "sync_paused", "false"); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not persist sync resume; synchronization remains paused")
		return
	}
	s.isPaused.Store(false)
	if s.outboxEngine != nil {
		s.outboxEngine.Resume()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"message":     "Sync engine resumed",
		"sync_paused": false,
	})
}

type dryRunRequest struct {
	Enabled bool `json:"enabled"`
}

func (s *Server) handleSyncDryRun(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	var req dryRunRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid dry-run request")
		return
	}

	if err := s.db.SetSetting(r.Context(), "sync_dry_run", strconv.FormatBool(req.Enabled)); err != nil {
		writeError(w, 500, "Could not persist simulation mode")
		return
	}
	s.isDryRun.Store(req.Enabled)
	if s.outboxEngine != nil {
		s.outboxEngine.SetDryRun(req.Enabled)
	}

	mode := "disabled"
	if req.Enabled {
		mode = "enabled"
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"dry_run": req.Enabled,
		"message": fmt.Sprintf("Simulation mode (dry-run) %s", mode),
	})
}

func (s *Server) handleSyncReinitialize(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	mappingsReloaded := false
	if s.mappingsSvc != nil {
		if err := s.mappingsSvc.LoadFromDisk(); err == nil {
			mappingsReloaded = true
		} else if !errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("Could not reload AniBridge mappings: %v", err))
			return
		}
	}

	recovered := int64(0)
	if s.outboxRepo != nil {
		count, err := s.outboxRepo.RecoverStaleProcessing(r.Context(), time.Now().UTC().Add(-5*time.Minute))
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("Could not recover stale sync tasks: %v", err))
			return
		}
		recovered = count
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":                "ok",
		"message":               fmt.Sprintf("Mappings reloaded: %t; stale tasks recovered: %d", mappingsReloaded, recovered),
		"mappings_reloaded":     mappingsReloaded,
		"stale_tasks_recovered": recovered,
	})
}

func (s *Server) handleSyncFullScan(w http.ResponseWriter, r *http.Request) {
	s.runSyncFullScan(w, r, false)
}

func (s *Server) runSyncFullScan(w http.ResponseWriter, r *http.Request, scheduled bool) {
	u := UserFromContext(r.Context())
	recentHistoryOnly := r.URL.Query().Get("recent_history") == "1"
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	trigger := ScanTriggerFromContext(r.Context())
	if scheduled {
		trigger = TriggerScheduled
	}
	r = r.WithContext(WithScanTrigger(r.Context(), trigger))
	isScheduled := (trigger == TriggerScheduled)
	isNested := IsNestedScan(r.Context())
	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load media server connections")
		return
	}

	targetSource := strings.TrimSpace(r.URL.Query().Get("source"))
	if conn, libMod, ok := s.matchModularLibraryScan(conns, targetSource); ok {
		s.runModularLibraryScan(w, r, u, libMod.Describe().ID, trigger, conn, libMod)
		return
	}
	var plexConn *model.MediaConnection
	for i := range conns {
		if (targetSource == "" || targetSource == "plex") && conns[i].IsActive && conns[i].ServerType == "plex" {
			plexConn = &conns[i]
			break
		}
	}

	if plexConn == nil {
		for i := range conns {
			if (targetSource == "" || targetSource == "jellyfin") && conns[i].IsActive && conns[i].ServerType == "jellyfin" {
				s.runJellyfinScan(w, r, &conns[i], recentHistoryOnly)
				return
			}
		}
		s.Log("WARN", fmt.Sprintf("Full scan requested by user %s but no active media server connection found", u.Username))
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "message": "Full scan did not run: connect an active media server first"})
		return
	}
	expectedPlexUser := configuredPlexUsername(plexConn, u)
	if expectedPlexUser == "" {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "message": "Full scan did not run: select the Plex profile that belongs to this Dango user"})
		return
	}
	rules, err := s.db.GetSyncRules(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load sync exclusion rules")
		return
	}

	trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load tracker configuration")
		return
	}
	enabledTrackers, allMissingClientID := s.enabledTrackerNames(trackers)
	if len(enabledTrackers) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "message": "Full scan did not run: no enabled trackers have valid credentials", "missing_client_id": allMissingClientID})
		return
	}
	rawToken, err := crypto.Decrypt(plexConn.ServerToken, s.encKey)
	if err != nil || rawToken == "" {
		writeError(w, http.StatusBadGateway, "Unable to decrypt Plex connection credentials")
		return
	}
	if !recentHistoryOnly {
		if removed, err := s.outboxRepo.RemoveExactPendingDuplicates(r.Context(), u.ID); err != nil {
			s.Log("WARN", fmt.Sprintf("Plex full scan could not remove exact pending duplicates: %v", err))
		} else if removed > 0 {
			s.Log("INFO", fmt.Sprintf("Plex full scan removed %d exact pending playback duplicates", removed))
		}
	}
	r = s.refreshScanWatchlist(r, "plex")
	r = s.refreshScanServerRatings(r, "plex")
	profileIdentity := s.boundPlexIdentity(r.Context(), rawToken, plexConn, expectedPlexUser)
	if len(profileIdentity.Aliases) > 1 || len(profileIdentity.AccountIDs) > 0 {
		s.Log("DEBUG", fmt.Sprintf("Resolved configured Plex profile %q to Plex identity aliases=%q account_ids=%v", expectedPlexUser, profileIdentity.Aliases, profileIdentity.AccountIDs))
	}

	manualProfileMatches, plexTokenUser := s.plexTokenMatchesProfile(r.Context(), rawToken, profileIdentity)
	if !manualProfileMatches {
		s.Log("WARN", fmt.Sprintf("Full scan will ignore Plex viewCount/lastViewedAt because token account %q does not match selected profile %q; matching playback history is still usable", plexTokenUser, profileIdentity.Aliases))
	}

	libConn, connErr := s.openPlexLibraryConn(r.Context(), plexConn, rawToken, profileIdentity, manualProfileMatches)
	if connErr != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Full scan failed while connecting to Plex provider: %v", connErr))
		return
	}

	module := "SCAN"
	scanName := "Full scan"
	scanLabel := "full scan"
	if recentHistoryOnly {
		module = "POLL"
		scanName = "Poll scan"
		scanLabel = "poll scan"
	}
	if !isNested {
		if isScheduled {
			s.Log("DEBUG", module, fmt.Sprintf("Scheduled %s started on %s for user %q", scanName, plexConn.ServerName, u.Username))
		} else {
			s.Log("INFO", module, fmt.Sprintf("Manual %s started on %s for user %q", scanName, plexConn.ServerName, u.Username))
			s.Log("DEBUG", module, fmt.Sprintf("Manual %s initialization: server=%s, user=%q", scanName, plexConn.ServerName, u.Username))
		}
	}

	minViewedAt := int64(0)
	pollStartedAt := time.Now().UTC()
	var watermarks playbackCheckpoints
	baseCheckpointUnix := int64(0)
	pollCheckpointUnix := int64(0)
	if recentHistoryOnly {
		// Poll scans use a durable per-user/per-Plex-connection checkpoint. Keep
		// a small overlap for Plex's timestamp granularity and delayed history
		// writes; the outbox idempotency key makes that overlap safe to replay.
		pollCheckpointKey := fmt.Sprintf("poll_history_checkpoint_%s_%s", u.ID, plexConn.ID)
		watermarks, err = s.playbackCheckpoints(r.Context(), pollCheckpointKey, plexConn, trackers)
		if err != nil {
			writeError(w, 500, "Could not load Plex playback routes")
			return
		}
		storedCheckpoint, checkpointErr := watermarks.load(r.Context(), s.db)
		if checkpointErr != nil {
			s.Log("ERROR", fmt.Sprintf("Poll scan could not read its Plex history checkpoint for %q: %v", expectedPlexUser, checkpointErr))
			writeError(w, http.StatusInternalServerError, "Could not read Poll Scan checkpoint")
			return
		}
		if storedCheckpoint != "" {
			pollCheckpointUnix, _ = strconv.ParseInt(storedCheckpoint, 10, 64)
			if pollCheckpointUnix > 0 {
				baseCheckpointUnix = pollCheckpointUnix
			}
		}
		if pollCheckpointUnix <= 0 {
			// On first use, only seed the recent activity window. Never backfill
			// the Plex account's entire history just because no cursor exists yet.
			pollCheckpointUnix = pollStartedAt.Add(-5 * time.Minute).Unix()
		}
		const pollHistoryOverlap = 10 * time.Minute
		minViewedAt = pollCheckpointUnix - int64(pollHistoryOverlap.Seconds())
		s.Log("DEBUG", fmt.Sprintf("Poll scan querying Plex history since %s for profile %q (checkpoint=%s, overlap=%s)",
			time.Unix(minViewedAt, 0).UTC().Format(time.RFC3339), expectedPlexUser,
			time.Unix(pollCheckpointUnix, 0).UTC().Format(time.RFC3339), pollHistoryOverlap))
	}

	scanMode := "full"
	if recentHistoryOnly {
		scanMode = "recent_history"
	}
	contScope := scanContinuationScope{
		DestinationScope:   watermarks.signature,
		Provider:           "plex",
		UserID:             u.ID,
		ConnectionID:       plexConn.ID,
		ServerURL:          plexConn.ServerURL,
		ProfileID:          plexConn.RemoteUserID,
		ProfileUser:        expectedPlexUser,
		Mode:               scanMode,
		AllowedLibs:        plexConn.AllowedLibs,
		BaseCheckpointUnix: baseCheckpointUnix,
	}
	contKey := scanContinuationKey("plex", scanMode, u.ID, plexConn.ID)
	contState, resumeCursor, contSince, contUntil, resumed, contStatus, contErrMsg := s.loadScanContinuation(r.Context(), contKey, contScope, r.URL.Query().Get("cursor"))
	if contErrMsg != "" {
		writeError(w, contStatus, contErrMsg)
		return
	}

	var sinceTime time.Time
	if minViewedAt > 0 {
		sinceTime = time.Unix(minViewedAt, 0).UTC()
	}
	untilTime := pollStartedAt
	originUnix := pollStartedAt.Unix()
	initialCursor := ""
	if resumed {
		initialCursor = resumeCursor
		if contSince > 0 {
			minViewedAt = contSince
			sinceTime = time.Unix(contSince, 0).UTC()
		} else {
			minViewedAt = 0
			sinceTime = time.Time{}
		}
		if contUntil > 0 {
			originUnix = contUntil
			untilTime = time.Unix(contUntil, 0).UTC()
		}
	}
	sinceUnix := int64(0)
	if !sinceTime.IsZero() {
		sinceUnix = sinceTime.Unix()
	}

	scanPageBudget := s.scanPageLimit()
	var allObs []model.PlaybackObservation
	var manualScanFailures []string
	var verifiedAnchors []scanAnchor
	var attemptAnchors []scanAnchor
	metaIncompleteCoverage := false
	sourceExhausted := false
	if resumed {
		baseReq := contracts.ScanRequest{
			Trigger:               string(trigger),
			Since:                 sinceTime,
			Until:                 untilTime,
			Limit:                 500,
			RecentHistoryOnly:     recentHistoryOnly,
			IncludeManualSections: true,
			IncludeActiveSessions: false,
			PlaybackThreshold:     playbackThreshold(rules),
			VerifyExclusions:      syncRulesHaveExclusions(rules),
		}
		var realignWarns []string
		var realignCode int
		var realignErr string
		var anchorIncomplete bool
		initialCursor, verifiedAnchors, anchorIncomplete, realignWarns, realignCode, realignErr = s.realignScanContinuation(r.Context(), libConn, baseReq, contState, initialCursor)
		if realignErr != "" {
			writeError(w, realignCode, realignErr)
			return
		}
		if anchorIncomplete {
			metaIncompleteCoverage = true
		}
		if len(realignWarns) > 0 {
			metaIncompleteCoverage = true
			manualScanFailures = append(manualScanFailures, realignWarns...)
		}
	}
	secCount := 0
	serverHistoryCount := 0
	staleHistoryRecords := 0
	matchingIdentityRecords := 0
	matchingIdentityPlayableRecords := 0
	historyUserNamesCount := 0
	var plexAccountIDs []int
	cursor := initialCursor
	nextCursor := ""
	overlapCursor := ""
	seenCursors := make(map[string]struct{})
	if cursor != "" {
		seenCursors[cursor] = struct{}{}
	}
	for pageIdx := 0; pageIdx < scanPageBudget; pageIdx++ {
		if err := r.Context().Err(); err != nil {
			writeError(w, http.StatusRequestTimeout, "Plex scan cancelled")
			return
		}
		page, readErr := libConn.ReadObservations(r.Context(), contracts.ScanRequest{
			Trigger:               string(trigger),
			Since:                 sinceTime,
			Until:                 untilTime,
			Cursor:                cursor,
			Limit:                 500,
			RecentHistoryOnly:     recentHistoryOnly,
			IncludeManualSections: true,
			IncludeActiveSessions: false,
			PlaybackThreshold:     playbackThreshold(rules),
			VerifyExclusions:      syncRulesHaveExclusions(rules),
		})
		if readErr != nil {
			s.Log("ERROR", fmt.Sprintf("Full scan could not load Plex watch history for profile %q: %v", expectedPlexUser, readErr))
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Full scan failed while reading Plex watch history: %v", readErr))
			return
		}
		if anc, ok := makeScanAnchor(cursor, page); ok {
			attemptAnchors = append(attemptAnchors, anc)
		}
		if pageIdx == 0 {
			secCount = page.SectionCount
			serverHistoryCount = page.RawHistoryCount
			matchingIdentityRecords = page.MatchingIdentityHistory
			matchingIdentityPlayableRecords = page.MatchingIdentityPlayable
			historyUserNamesCount = page.HistoryUserNamesCount
			plexAccountIDs = append([]int(nil), page.HistoryAccountIDs...)
		}
		staleHistoryRecords += page.StaleRecords
		if page.IncompleteCoverage {
			metaIncompleteCoverage = true
		}
		if len(page.CoverageWarnings) > 0 {
			metaIncompleteCoverage = true
			manualScanFailures = append(manualScanFailures, page.CoverageWarnings...)
		}
		allObs = append(allObs, page.Observations...)
		if !page.HasMore {
			sourceExhausted = true
			break
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Full scan failed: stalled Plex cursor %q", page.NextCursor))
			return
		}
		if _, dup := seenCursors[page.NextCursor]; dup {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("Full scan failed: repeated Plex cursor %q", page.NextCursor))
			return
		}
		seenCursors[page.NextCursor] = struct{}{}
		if pageIdx == scanPageBudget-1 {
			nextCursor = page.NextCursor
			if cursor != "" && cursor != initialCursor {
				overlapCursor = cursor
			}
			break
		}
		cursor = page.NextCursor
	}
	truncatedByPageBudget := !sourceExhausted
	incompleteCoverage := metaIncompleteCoverage || truncatedByPageBudget
	if truncatedByPageBudget {
		manualScanFailures = append(manualScanFailures, fmt.Sprintf("Plex scan reached %d-page limit with unread items remaining", scanPageBudget))
	}
	coverageComplete := sourceExhausted && !metaIncompleteCoverage
	if !recentHistoryOnly && !resumed {
		if err := s.writeLibrarySnapshot(r.Context(), u); err != nil {
			s.Log("WARN", fmt.Sprintf("Could not create pre-reconciliation library snapshot for %q: %v", u.Username, err))
		}
	}

	totalQueued := 0
	matchedHistory := 0
	matchedManual := 0
	reviewCount := 0
	var queueFailures []string
	libraryFailures := append([]string(nil), manualScanFailures...)
	missingClientIDs := make(map[string]struct{})
	skippedMediaTypes := make(map[string]int)
	skippedLibraries := make(map[string]int)
	skippedExclusions := make(map[string]int)

	type scanItem struct {
		stateKey           string
		ratingKey          string
		seriesTitle        string
		originalTitle      string
		seasonNum          int
		maxEpNum           int
		year               int
		libraryYear        int
		duration           int64
		libraryID          string
		libraryTitle       string
		lastViewedAt       time.Time
		isAnime            bool
		mediaType          string
		videoFormat        string
		seriesIDs          map[string]string
		posterURL          string
		seasonFullyWatched bool
	}

	groups := make(map[string]*scanItem)
	var genericObs []model.PlaybackObservation

	// Keep occurrences, including episode 1 and native catalog boundaries.
	for _, obs := range allObs {
		if obs.ScanMeta == nil {
			matchedHistory++
			genericObs = append(genericObs, obs)
			continue
		}
		if obs.ScanMeta.OriginKind == "manual" {
			matchedManual++
		} else {
			matchedHistory++
		}

		ratingKey := obs.ScanMeta.ExternalItemID
		if ratingKey == "" {
			ratingKey = obs.SourceKey
		}
		libraryAllowed, libraryErr := plexLibraryAllowed(plexConn.AllowedLibs, obs.ScanMeta.LibraryID, obs.ScanMeta.LibraryTitle)
		if libraryErr != nil {
			skippedLibraries["invalid Plex library selection"]++
			s.Log("ERROR", fmt.Sprintf("Full scan skipped %q because the saved Plex library selection is invalid: %v", obs.SeriesTitle, libraryErr))
			continue
		}
		if !libraryAllowed {
			skippedLibraries[obs.ScanMeta.LibraryTitle]++
			continue
		}
		if syncRulesHaveExclusions(rules) {
			if !obs.ScanMeta.MetadataVerified {
				skippedExclusions["metadata unavailable"]++
				s.Log("WARN", fmt.Sprintf("Full scan skipped %q because configured exclusion metadata could not be verified", obs.SeriesTitle))
				continue
			}
			if reason := syncExclusionReason(rules, obs.ScanMeta.Collections, obs.ScanMeta.Tags, obs.ScanMeta.Genres); reason != "" {
				skippedExclusions[reason]++
				s.Log("INFO", fmt.Sprintf("Full scan skipped excluded item %q (%s)", obs.SeriesTitle, reason))
				isAnime := plexLibraryIsAnime(obs.ScanMeta.LibraryTitle, obs.ScanMeta.Genres) || strings.EqualFold(obs.MediaType, "anime") || s.isCatalogAnimeSeries(obs.MediaType, obs.ScanMeta.SeriesProviderIDs, obs.SeasonNumber, obs.EpisodeNumber)
				mediaType := obs.MediaType
				if isAnime {
					mediaType = "anime"
				}
				targetTrackers := s.routedTrackersForConnection(r.Context(), plexConn, plexConn.UserID, obs.ScanMeta.LibraryTitle, obs.ScanMeta.LibraryID, mediaType, isAnime)
				sourceObs := obs
				if sourceObs.SourceKey == "" {
					sourceObs.SourceKey = plexConn.ServerType + ":" + plexConn.ID + ":" + ratingKey
				}
				s.recordExcludedTimelineEvents(r.Context(), plexConn.UserID, targetTrackers, mediaType, obs.MediaItemID, obs.SeriesTitle, obs.Year, obs.SeasonNumber, obs.EpisodeNumber, sourceVideoFormat(obs.ScanMeta.SourceMediaType), reason, canonicalScanIdempotencyKey(plexConn.UserID, plexConn.ID, plexConn.ServerType, sourceObs.SourceKey, "", obs.WatchedAt), &sourceObs)
				continue
			}
		}

		seriesTitle := obs.SeriesTitle
		seasonNum := obs.SeasonNumber
		epNum := obs.EpisodeNumber
		isMovie := strings.EqualFold(obs.MediaType, "movie") || sourceVideoFormat(obs.ScanMeta.SourceMediaType) == "movie"
		var groupKey string
		if isMovie {
			seasonNum = 1
			epNum = 1
			groupKey = fmt.Sprintf("movie_%s", ratingKey)
		} else {
			if seasonNum < 0 {
				seasonNum = 1
			}
			seriesKey := obs.ScanMeta.SeriesKey
			if seriesKey == "" {
				seriesKey = seriesTitle
			}
			groupKey = fmt.Sprintf("show_%s_S%d", seriesKey, seasonNum)
		}

		viewedAt := time.Time{}
		viewedUnix := int64(0)
		if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() {
			viewedAt = obs.WatchedAt.UTC()
			viewedUnix = viewedAt.Unix()
		}
		occurrenceKey := fmt.Sprintf("%s|%s|%d", groupKey, ratingKey, viewedUnix)
		if _, exists := groups[occurrenceKey]; exists {
			continue
		}

		isAnime := plexLibraryIsAnime(obs.ScanMeta.LibraryTitle, obs.ScanMeta.Genres) || strings.EqualFold(obs.MediaType, "anime") || s.isCatalogAnimeSeries(obs.MediaType, obs.ScanMeta.SeriesProviderIDs, obs.SeasonNumber, obs.EpisodeNumber)
		mediaType := "show"
		if isAnime {
			mediaType = "anime"
		} else if isMovie {
			mediaType = "movie"
		}

		groups[occurrenceKey] = &scanItem{
			stateKey:           groupKey,
			ratingKey:          ratingKey,
			seriesTitle:        seriesTitle,
			originalTitle:      obs.ScanMeta.OriginalSeriesTitle,
			seasonNum:          seasonNum,
			maxEpNum:           epNum,
			year:               obs.Year,
			libraryYear:        obs.Year,
			duration:           obs.ScanMeta.Duration,
			libraryID:          obs.ScanMeta.LibraryID,
			libraryTitle:       obs.ScanMeta.LibraryTitle,
			lastViewedAt:       viewedAt,
			isAnime:            isAnime,
			mediaType:          mediaType,
			videoFormat:        sourceVideoFormat(obs.ScanMeta.SourceMediaType),
			seriesIDs:          obs.ScanMeta.SeriesProviderIDs,
			posterURL:          obs.ScanMeta.PosterURL,
			seasonFullyWatched: obs.ScanMeta.SeasonFullyWatched,
		}
	}
	if matchedHistory == 0 && matchedManual == 0 {
		if staleHistoryRecords > 0 {
			s.Log("DEBUG", fmt.Sprintf("Poll scan discarded %d Plex history record(s) older than its checkpoint overlap", staleHistoryRecords))
		}
		sort.Ints(plexAccountIDs)
		scanLabel := "Full scan"
		if recentHistoryOnly {
			scanLabel = "Poll scan"
		}
		noMatchLevel := "DEBUG"
		if !manualProfileMatches || !coverageComplete || len(manualScanFailures) > 0 {
			noMatchLevel = "WARN"
		}
		s.Log(noMatchLevel, fmt.Sprintf("%s found no watched items for configured Plex identity %q (Home account IDs %v) among %d server history records (history account IDs %v; %d distinct userName values; %d matching identity records, %d episodes/movies; token profile %q matches=%t; library errors=%d)", scanLabel, profileIdentity.Aliases, profileIdentity.AccountIDs, serverHistoryCount, plexAccountIDs, historyUserNamesCount, matchingIdentityRecords, matchingIdentityPlayableRecords, plexTokenUser, manualProfileMatches, len(manualScanFailures)))
		message := "No watched items matched the selected Plex profile; no data was synchronized"
		if recentHistoryOnly {
			message = fmt.Sprintf("No new watched episodes since %s for %q", time.Unix(minViewedAt, 0).UTC().Format(time.RFC3339), expectedPlexUser)
		}
		if !manualProfileMatches {
			message += ". The Plex token cannot read this profile's manually watched state"
		}
		if len(manualScanFailures) > 0 {
			message += fmt.Sprintf(". %d Plex library queries failed", len(manualScanFailures))
		} else if !coverageComplete {
			message += ". Source coverage was incomplete"
		}
		checkpointAdvanced := false
		continuationSaved := false
		if coverageComplete && manualProfileMatches && len(manualScanFailures) == 0 {
			if recentHistoryOnly {
				if err := watermarks.save(r.Context(), s.db, originUnix); err != nil {
					s.Log("ERROR", fmt.Sprintf("Poll scan could not advance its Plex checkpoint for %q: %v", expectedPlexUser, err))
					writeError(w, http.StatusInternalServerError, "Poll Scan finished but could not save its checkpoint")
					return
				}
				checkpointAdvanced = true
			}
			if err := s.clearScanContinuation(r.Context(), contKey); err != nil {
				writeError(w, http.StatusInternalServerError, "Scan finished but could not clear its continuation state")
				return
			}
		} else if truncatedByPageBudget && !metaIncompleteCoverage && nextCursor != "" {
			if err := s.saveScanContinuation(r.Context(), contKey, contScope, sinceUnix, originUnix, nextCursor, overlapCursor, mergeScanAnchors(verifiedAnchors, attemptAnchors)); err != nil {
				writeError(w, http.StatusInternalServerError, "Could not save Plex scan continuation state")
				return
			}
			continuationSaved = true
		}
		status := "empty"
		if !coverageComplete || len(manualScanFailures) > 0 || !manualProfileMatches {
			status = "partial"
		}
		if !recentHistoryOnly && coverageComplete && len(manualScanFailures) == 0 {
			if err := s.pushDangoRatingsToTrackers(r.Context(), u.ID); err != nil {
				s.Log("WARN", fmt.Sprintf("full scan: push dango ratings: %v", err))
			}
		}
		if !isNested {
			if isScheduled {
				s.Log("DEBUG", module, fmt.Sprintf("Scheduled %s idle on %s for profile %q: 0 new items", scanLabel, plexConn.ServerName, expectedPlexUser))
			} else {
				s.Log("INFO", module, fmt.Sprintf("Manual %s completed on %s for profile %q: 0 sync tasks, 0 reviews", scanLabel, plexConn.ServerName, expectedPlexUser))
				s.Log("DEBUG", module, fmt.Sprintf("Manual %s diagnostics for profile %q: 0 history records matched, 0 groups processed", scanLabel, expectedPlexUser))
			}
		}
		resp := map[string]any{
			"status":                              status,
			"scan_mode":                           map[bool]string{true: "recent_history", false: "full"}[recentHistoryOnly],
			"libraries_scanned":                   secCount,
			"history_items":                       0,
			"history_items_before_filters":        0,
			"history_records_outside_poll_window": staleHistoryRecords,
			"poll_checkpoint_advanced":            checkpointAdvanced,
			"has_more":                            truncatedByPageBudget,
			"incomplete_coverage":                 !coverageComplete || incompleteCoverage,
			"resumed_from_continuation":           resumed,
			"manual_watch_items":                  0,
			"server_history_items":                serverHistoryCount,
			"plex_account_ids":                    plexAccountIDs,
			"history_usernames":                   historyUserNamesCount,
			"matching_identity_history":           matchingIdentityRecords,
			"matching_identity_playable_history":  matchingIdentityPlayableRecords,
			"matched_profile_aliases":             profileIdentity.Aliases,
			"matched_profile_account_ids":         profileIdentity.AccountIDs,
			"manual_profile_matches":              manualProfileMatches,
			"library_errors":                      manualScanFailures,
			"queued_tasks":                        0,
			"tasks_queued":                        0,
			"reviews_created":                     0,
			"message":                             message,
		}
		if continuationSaved && nextCursor != "" {
			resp["next_cursor"] = nextCursor
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	for _, obs := range genericObs {
		q, rev, code, errMsg := s.processGenericLibraryObservation(r.Context(), plexConn, "plex", trackers, obs)
		if errMsg != "" {
			writeError(w, code, errMsg)
			return
		}
		totalQueued += q
		reviewCount += rev
	}

	// Apply source observations in viewing order, rather than episode-number
	// order: a final episode can be followed by episode 1 of a new cycle.
	orderedGroups := make([]*scanItem, 0, len(groups))
	for _, it := range groups {
		orderedGroups = append(orderedGroups, it)
	}
	sort.Slice(orderedGroups, func(i, j int) bool {
		if !orderedGroups[i].lastViewedAt.Equal(orderedGroups[j].lastViewedAt) {
			return orderedGroups[i].lastViewedAt.Before(orderedGroups[j].lastViewedAt)
		}
		if orderedGroups[i].seriesTitle != orderedGroups[j].seriesTitle {
			return strings.ToLower(orderedGroups[i].seriesTitle) < strings.ToLower(orderedGroups[j].seriesTitle)
		}
		if orderedGroups[i].seasonNum != orderedGroups[j].seasonNum {
			return orderedGroups[i].seasonNum < orderedGroups[j].seasonNum
		}
		if orderedGroups[i].maxEpNum != orderedGroups[j].maxEpNum {
			return orderedGroups[i].maxEpNum < orderedGroups[j].maxEpNum
		}
		return orderedGroups[i].ratingKey < orderedGroups[j].ratingKey
	})
	scanContext, historyCollector := withScanHistoryBatches(r.Context(), "plex", plexConn.ID)
	r = r.WithContext(scanContext)
	for _, it := range orderedGroups {
		mediaTrackers, mediaMissingClientID := s.enabledTrackerNames(trackers, it.mediaType)
		if len(mediaTrackers) == 0 && len(mediaMissingClientID) == 0 {
			skippedMediaTypes[it.mediaType]++
		}
		for _, tracker := range mediaMissingClientID {
			missingClientIDs[tracker] = struct{}{}
		}
		targetTrackers := s.FilterTrackersForConnection(r.Context(), plexConn, it.libraryTitle, it.libraryID, it.isAnime, mediaTrackers)
		if len(mediaTrackers) > 0 && len(targetTrackers) == 0 {
			skippedLibraries[it.libraryTitle]++
			// An explicit empty/unknown routing entry means the library is ignored.
			// Do not let it appear in the synced media library without any target.
			continue
		}

		// Cross-reference all Plex identifiers with the offline community graph.
		var mapped *mappings.Entry
		mappingSource := ""
		if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
			mapped, it.seasonNum, mappingSource = resolvePlaybackMapping(s.mappingsSvc, it.mediaType, it.seriesIDs, it.seriesTitle, it.originalTitle, it.seasonNum, it.maxEpNum)
		}
		resolvedTVDB, resolvedTMDB := it.seriesIDs["tvdb"], it.seriesIDs["tmdb"]
		resolvedAniDB, resolvedIMDb := it.seriesIDs["anidb"], it.seriesIDs["imdb"]
		if mapped != nil {
			if resolvedTVDB == "" {
				resolvedTVDB = mapped.TVDBID
			}
			if resolvedTMDB == "" {
				resolvedTMDB = mapped.TMDBID
			}
			if resolvedAniDB == "" {
				resolvedAniDB = mapped.AniDBID
			}
			if resolvedIMDb == "" {
				resolvedIMDb = mapped.IMDbID
			}
		}
		if strings.EqualFold(it.mediaType, "anime") {
			if mapped == nil {
				s.Log("WARN", fmt.Sprintf("AniBridge full-scan miss: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q season=%d episode=%d", it.seriesTitle, it.seriesIDs["tvdb"], it.seriesIDs["tmdb"], it.seriesIDs["anidb"], it.seriesIDs["imdb"], it.seasonNum, it.maxEpNum))
			} else {
				s.Log("INFO", fmt.Sprintf("AniBridge full-scan match via %s: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q; mapped TVDB=%q MAL=%d AniList=%d TMDB=%q S%02dE%02d", mappingSource, it.seriesTitle, it.seriesIDs["tvdb"], it.seriesIDs["tmdb"], it.seriesIDs["anidb"], it.seriesIDs["imdb"], resolvedTVDB, mapped.MALID, mapped.AniListID, resolvedTMDB, it.seasonNum, it.maxEpNum))
			}
		}

		sourceKey := ""
		var observation *model.PlaybackObservation
		if !it.lastViewedAt.IsZero() {
			observation, err = s.db.ObserveSourcePlayback(r.Context(), "plex", u.ID, plexConn.ID, it.ratingKey, "", it.lastViewedAt, it.lastViewedAt.Unix(), playbackMatchingWindow(it.duration))
			if err != nil {
				queueFailures = append(queueFailures, "could not record Plex playback occurrence: "+err.Error())
				continue
			}
			observation.Historical = true
			sourceKey = observation.SourceKey
		}

		for _, trk := range targetTrackers {
			idempotencyKey := outbox.GenerateObservedIdempotencyKey(u.ID, it.mediaType, it.ratingKey, it.seasonNum, it.maxEpNum, sourceKey)
			year := it.year

			sourceMediaID := firstSeasonCatalogSource("plex:"+it.ratingKey, it.mediaType, it.seasonNum, it.seriesIDs)
			if resolvedTVDB != "" {
				sourceMediaID = "tvdb:" + resolvedTVDB
			} else if resolvedTMDB != "" {
				sourceMediaID = "tmdb:" + resolvedTMDB
			} else if resolvedIMDb != "" {
				sourceMediaID = "imdb:" + resolvedIMDb
			} else if resolvedAniDB != "" {
				sourceMediaID = "anidb:" + resolvedAniDB
			}
			targetMediaID := ""
			targetEpisode := it.maxEpNum
			specialEpisode := it.mediaType == "anime" && it.seasonNum == 0
			mappedEpisode := false
			if mapped != nil {
				var targetID string
				var remappedEpisode int
				var ok bool
				if specialEpisode {
					targetID, remappedEpisode, ok = mapped.FindTargetEpisode(trk, it.maxEpNum)
				} else {
					targetID, remappedEpisode, ok = mapped.FindTarget(trk, it.maxEpNum)
				}
				if ok && targetID != "" {
					targetMediaID = fmt.Sprintf("%s:%s", trackerIDPrefix(trk), targetID)
					targetEpisode = remappedEpisode
					mappedEpisode = true
				}
			}
			if needsPreDispatchEpisodeReview(mapped, it.mediaType, trk, it.seasonNum, it.maxEpNum, mappedEpisode) {
				reviewEvent := &model.OutboxItem{
					UserID: u.ID, Tracker: trk, MediaType: it.mediaType,
					MediaItemID: sourceMediaID, SeriesTitle: it.seriesTitle, Year: year,
					SeasonNumber: it.seasonNum, EpisodeNumber: it.maxEpNum,
					IdempotencyKey: idempotencyKey,
				}
				if err := createEpisodeMappingReview(r.Context(), s.db, reviewEvent, trk); err != nil {
					s.Log("ERROR", fmt.Sprintf("Plex scan episode mapping review failed for %q (%s): %v", it.seriesTitle, trk, err))
					queueFailures = append(queueFailures, fmt.Sprintf("%s review for %q: %v", trk, it.seriesTitle, err))
				} else {
					reviewCount++
				}
				continue
			}
			switch trk {
			case "myanimelist", "mal":
				if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "anilist":
				if targetMediaID == "" && mapped != nil && mapped.AniListID > 0 {
					targetMediaID = fmt.Sprintf("anilist:%d", mapped.AniListID)
				} else if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "trakt":
				if targetMediaID == "" && resolvedTMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", resolvedTMDB)
				}
			case "simkl":
				if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				} else if targetMediaID == "" && resolvedTMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", resolvedTMDB)
				}
			}

			item := &model.OutboxItem{
				ID:                      uuid.NewString(),
				IdempotencyKey:          idempotencyKey,
				UserID:                  u.ID,
				Tracker:                 trk,
				MediaType:               it.mediaType,
				VideoFormat:             it.videoFormat,
				MediaItemID:             sourceMediaID,
				TargetMediaID:           targetMediaID,
				SeriesTitle:             it.seriesTitle,
				Year:                    year,
				SeasonNumber:            it.seasonNum,
				EpisodeNumber:           targetEpisode,
				CompletionCheckRequired: strings.EqualFold(it.mediaType, "anime"),
				SeasonFullyWatched:      it.seasonFullyWatched,
				Status:                  "pending",
				MaxRetries:              5,
			}
			if strings.EqualFold(it.mediaType, "anime") {
				// The dispatcher applies AniBridge's source-to-target episode map.
				// Preserve Plex's source episode here so the mapping is applied once.
				item.EpisodeNumber = it.maxEpNum
			}
			if queued, err := s.enqueuePlayback(scanBatchSourceContext(r.Context(), it.ratingKey), item, observation); err == nil {
				if queued {
					totalQueued++
				}
				if resolveErr := s.db.ResolvePendingEpisodeReview(r.Context(), u.ID, trk, idempotencyKey); resolveErr != nil {
					s.Log("WARN", fmt.Sprintf("Could not resolve stale %s episode review for %q: %v", trk, it.seriesTitle, resolveErr))
				}
			} else {
				queueFailures = append(queueFailures, fmt.Sprintf("%s %q S%02dE%02d: %v", trk, it.seriesTitle, it.seasonNum, it.maxEpNum, err))
				s.Log("ERROR", fmt.Sprintf("Plex full scan could not enqueue %s for %q S%02dE%02d: %v", trk, it.seriesTitle, it.seasonNum, it.maxEpNum, err))
			}
		}

		// Record source-level title metadata only; Library rows advance upon tracker confirmation.
		libEntry := &model.LibraryEntry{
			UserID:            u.ID,
			MediaType:         it.mediaType,
			SourceVideoFormat: it.videoFormat,
			Title:             it.seriesTitle,
			OriginalTitle:     it.originalTitle,
		}
		if resolvedTVDB != "" {
			libEntry.TVDBID = &resolvedTVDB
		}
		if resolvedIMDb != "" {
			libEntry.IMDBID = &resolvedIMDb
		}
		if resolvedTMDB != "" {
			libEntry.TMDBID = &resolvedTMDB
		}
		setLibraryCatalogIDs(libEntry, mapped, it.seriesIDs["anilist"], it.seriesIDs["mal"], it.seasonNum)
		if !(it.mediaType == "anime" && it.seasonNum == 0) {
			_ = s.db.UpsertLibrarySourceTitle(r.Context(), u.ID, libEntry.SourceVideoFormat, libEntry.Title, libEntry.OriginalTitle, libEntry.TVDBID, libEntry.TMDBID, libEntry.IMDBID, libEntry.MALID, libEntry.AniListID)
		}
	}

	batchQueued, batchErr := historyCollector.flush(r.Context(), s)
	totalQueued += batchQueued - len(historyCollector.entries)
	if batchErr != nil {
		queueFailures = append(queueFailures, "could not queue saved episode batches: "+batchErr.Error())
	}
	missingClientID := make([]string, 0, len(missingClientIDs))
	for tracker := range missingClientIDs {
		missingClientID = append(missingClientID, tracker)
	}
	sort.Strings(missingClientID)
	status := "ok"
	if !coverageComplete || len(missingClientID) > 0 || len(queueFailures) > 0 || len(libraryFailures) > 0 || !manualProfileMatches || sumIntMap(skippedMediaTypes) > 0 || sumIntMap(skippedLibraries) > 0 || sumIntMap(skippedExclusions) > 0 {
		status = "partial"
	}
	scanLabel = "Full scan"
	if recentHistoryOnly {
		scanLabel = "Poll scan"
	}
	message := fmt.Sprintf("%s completed for %s: %d playback history records matched the Plex profile before filters; %d manually watched items found; %d groups remained after library and exclusion filters; %d tracker tasks queued, %d mappings awaiting review, %d trackers missing Client IDs, %d groups without a compatible tracker.", scanLabel, expectedPlexUser, matchedHistory, matchedManual, len(orderedGroups), totalQueued, reviewCount, len(missingClientID), sumIntMap(skippedMediaTypes))
	checkpointAdvanced := false
	continuationSaved := false
	if coverageComplete && manualProfileMatches && len(queueFailures) == 0 && len(libraryFailures) == 0 && skippedExclusions["metadata unavailable"] == 0 {
		if recentHistoryOnly {
			if err := watermarks.save(r.Context(), s.db, originUnix); err != nil {
				queueFailures = append(queueFailures, "could not save Poll Scan history checkpoint: "+err.Error())
				status = "partial"
			} else {
				checkpointAdvanced = true
			}
		}
		if status != "partial" {
			if err := s.clearScanContinuation(r.Context(), contKey); err != nil {
				writeError(w, http.StatusInternalServerError, "Scan completed but could not clear its continuation state")
				return
			}
		}
	} else if truncatedByPageBudget && !metaIncompleteCoverage && len(queueFailures) == 0 && nextCursor != "" {
		if err := s.saveScanContinuation(r.Context(), contKey, contScope, sinceUnix, originUnix, nextCursor, overlapCursor, mergeScanAnchors(verifiedAnchors, attemptAnchors)); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not save Plex scan continuation state")
			return
		}
		continuationSaved = true
	}
	if recentHistoryOnly {
		message += fmt.Sprintf(" Poll history checkpoint %s.", map[bool]string{true: "advanced", false: "held for retry"}[checkpointAdvanced])
	}
	if !manualProfileMatches {
		message += fmt.Sprintf(" Plex token profile %q does not match the selected profile, so manual watched changes could not be checked.", plexTokenUser)
	}
	var scanDiagnostics []string
	if skipped := sumIntMap(skippedLibraries); skipped > 0 {
		scanDiagnostics = append(scanDiagnostics, fmt.Sprintf("%d items skipped by Plex library selection or Sync Routing", skipped))
	}
	if skipped := sumIntMap(skippedExclusions); skipped > 0 {
		scanDiagnostics = append(scanDiagnostics, fmt.Sprintf("%d items skipped by exclusion rules", skipped))
	}
	if len(queueFailures) > 0 {
		scanDiagnostics = append(scanDiagnostics, fmt.Sprintf("%d queue or review writes failed", len(queueFailures)))
	}
	if len(libraryFailures) > 0 {
		scanDiagnostics = append(scanDiagnostics, fmt.Sprintf("%d library updates failed", len(libraryFailures)))
	}
	if len(scanDiagnostics) > 0 {
		message += " Details: " + strings.Join(scanDiagnostics, "; ") + "."
		s.Log("WARN", "SCAN", fmt.Sprintf("Full scan diagnostics for Plex profile %q: skipped_by_library=%v skipped_by_exclusion=%v skipped_by_media_type=%v queue_failures=%d library_failures=%d", expectedPlexUser, skippedLibraries, skippedExclusions, skippedMediaTypes, len(queueFailures), len(libraryFailures)))
	}
	if !isNested {
		if isScheduled {
			if totalQueued > 0 || reviewCount > 0 {
				s.Log("DEBUG", module, fmt.Sprintf("Scheduled %s completed on %s for profile %q: %d sync tasks, %d reviews", scanLabel, plexConn.ServerName, expectedPlexUser, totalQueued, reviewCount))
			} else {
				s.Log("DEBUG", module, fmt.Sprintf("Scheduled %s idle on %s for profile %q: 0 new items", scanLabel, plexConn.ServerName, expectedPlexUser))
			}
		} else {
			// Manual scan: concise INFO summary and extensive DEBUG diagnostics
			s.Log("INFO", module, fmt.Sprintf("Manual %s completed on %s for profile %q: %d libraries, %d sync tasks, %d reviews", scanLabel, plexConn.ServerName, expectedPlexUser, secCount, totalQueued, reviewCount))
			s.Log("DEBUG", module, fmt.Sprintf("Manual %s diagnostics for profile %q: %d history records matched, %d groups processed, %d sync tasks, %d reviews", scanLabel, expectedPlexUser, matchedHistory, len(orderedGroups), totalQueued, reviewCount))
		}
	}

	if !recentHistoryOnly && coverageComplete && len(queueFailures) == 0 && len(libraryFailures) == 0 {
		// Playback must precede rating reconciliation so a new destination
		// can create its entry before the score-only task is dispatched.
		if err := s.pushDangoRatingsToTrackers(r.Context(), u.ID); err != nil {
			s.Log("WARN", fmt.Sprintf("full scan: push dango ratings: %v", err))
		}
	}
	resp := map[string]any{
		"status":                              status,
		"scan_mode":                           map[bool]string{true: "recent_history", false: "full"}[recentHistoryOnly],
		"libraries_scanned":                   secCount,
		"history_items":                       matchedHistory,
		"history_items_before_filters":        matchedHistory,
		"history_records_outside_poll_window": staleHistoryRecords,
		"poll_checkpoint_advanced":            checkpointAdvanced,
		"has_more":                            truncatedByPageBudget,
		"incomplete_coverage":                 !coverageComplete || incompleteCoverage,
		"resumed_from_continuation":           resumed,
		"manual_watch_items":                  matchedManual,
		"manual_profile_matches":              manualProfileMatches,
		"groups_after_exclusions":             len(orderedGroups),
		"server_history_items":                serverHistoryCount,
		"queued_tasks":                        totalQueued,
		"tasks_queued":                        totalQueued,
		"reviews_created":                     reviewCount,
		"missing_client_id":                   missingClientID,
		"skipped_by_media_type":               skippedMediaTypes,
		"skipped_by_library":                  skippedLibraries,
		"skipped_by_exclusion":                skippedExclusions,
		"queue_errors":                        queueFailures,
		"library_errors":                      libraryFailures,
		"server":                              plexConn.ServerName,
		"message":                             message,
	}
	if continuationSaved && nextCursor != "" {
		resp["next_cursor"] = nextCursor
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSyncPollScan(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	trigger := ScanTriggerFromContext(r.Context())
	if trigger == TriggerManual {
		if r.URL.Query().Get("scheduled") == "true" || r.URL.Path == "/scheduled-scan" {
			trigger = TriggerScheduled
		}
	}
	scheduled := (trigger == TriggerScheduled)
	r = r.WithContext(WithScanTrigger(r.Context(), trigger))

	conns, err := s.db.GetConnectionsByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load media server connections")
		return
	}

	targetSource := strings.TrimSpace(r.URL.Query().Get("source"))
	if conn, libMod, ok := s.matchModularLibraryScan(conns, targetSource); ok {
		s.runModularLibraryScan(w, r, u, libMod.Describe().ID, trigger, conn, libMod)
		return
	}
	var plexConn *model.MediaConnection
	for i := range conns {
		if (targetSource == "" || targetSource == "plex") && conns[i].IsActive && conns[i].ServerType == "plex" {
			plexConn = &conns[i]
			break
		}
	}

	if plexConn == nil {
		for i := range conns {
			if (targetSource == "" || targetSource == "jellyfin") && conns[i].IsActive && conns[i].ServerType == "jellyfin" {
				s.runJellyfinScan(w, r, &conns[i], true)
				return
			}
		}
		if scheduled {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Poll scan skipped: no active media server connection configured for %s", u.Username))
		} else {
			s.Log("INFO", "POLL", fmt.Sprintf("Poll scan checked: no active media server connection configured for %s", u.Username))
		}
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "active_sessions": 0, "message": "Poll scan did not run: connect an active media server first"})
		return
	}
	expectedPlexUser := configuredPlexUsername(plexConn, u)
	if expectedPlexUser == "" {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "message": "Poll scan did not run: select the Plex profile that belongs to this Dango user"})
		return
	}
	rules, err := s.db.GetSyncRules(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load sync exclusion rules")
		return
	}
	trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load tracker configuration")
		return
	}
	enabledTrackers, allMissingClientID := s.enabledTrackerNames(trackers)
	if len(enabledTrackers) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"status": "not_started", "active_sessions": 0, "missing_client_id": allMissingClientID, "message": "Poll scan did not run: no enabled trackers have valid credentials"})
		return
	}

	rawToken, err := crypto.Decrypt(plexConn.ServerToken, s.encKey)
	if err != nil || rawToken == "" {
		writeError(w, http.StatusBadGateway, "Unable to decrypt Plex connection credentials")
		return
	}
	r = s.refreshScanWatchlist(r, "plex")
	r = s.refreshScanServerRatings(r, "plex")
	profileIdentity := s.boundPlexIdentity(r.Context(), rawToken, plexConn, expectedPlexUser)
	if len(profileIdentity.Aliases) > 1 || len(profileIdentity.AccountIDs) > 0 {
		s.Log("DEBUG", fmt.Sprintf("Resolved configured Plex profile %q to Plex identity aliases=%q account_ids=%v", expectedPlexUser, profileIdentity.Aliases, profileIdentity.AccountIDs))
	}

	if strings.TrimSpace(r.URL.Query().Get("cursor")) != "" {
		recentRequest := r.Clone(r.Context())
		query := recentRequest.URL.Query()
		query.Set("recent_history", "1")
		recentRequest.URL.RawQuery = query.Encode()
		s.runSyncFullScan(w, recentRequest, scheduled)
		return
	}

	libConn, connErr := s.openPlexLibraryConn(r.Context(), plexConn, rawToken, profileIdentity, false)
	if connErr != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Failed to connect to Plex provider %s: %v", plexConn.ServerName, connErr))
		return
	}

	sessPage, sessErr := libConn.ReadObservations(r.Context(), contracts.ScanRequest{
		Trigger:               string(trigger),
		IncludeActiveSessions: true,
		PlaybackThreshold:     playbackThreshold(rules),
		VerifyExclusions:      syncRulesHaveExclusions(rules),
	})
	if sessErr != nil {
		s.Log("WARN", fmt.Sprintf("Poll scan failed to query sessions on %s: %v", plexConn.ServerName, sessErr))
		writeError(w, http.StatusBadGateway, fmt.Sprintf("Failed to query active sessions from %s: %v", plexConn.ServerName, sessErr))
		return
	}

	rawSessionsCount := sessPage.RawHistoryCount
	sessObs := sessPage.Observations
	s.Log("DEBUG", fmt.Sprintf("Poll scan checking %s: found %d active session(s)", plexConn.ServerName, rawSessionsCount))
	if !sessPage.HasActiveProfileSessions && len(sessObs) == 0 {
		// A session-only poll misses a completion as soon as Plex removes the
		// player from /status/sessions. Use Plex's recent watch-history endpoint
		// as the fallback, bounded to the expected five-minute polling window.
		recentRequest := r.Clone(r.Context())
		query := recentRequest.URL.Query()
		query.Set("recent_history", "1")
		recentRequest.URL.RawQuery = query.Encode()
		s.runSyncFullScan(w, recentRequest, scheduled)
		return
	}

	queuedCount := 0
	reviewCount := 0
	var queueFailures []string
	missingClientIDs := make(map[string]struct{})
	skippedMediaTypes := make(map[string]int)
	skippedLibraries := make(map[string]int)
	skippedExclusions := make(map[string]int)
	skippedInactiveSessions := 0
	for _, obs := range sessObs {
		if obs.ScanMeta == nil {
			q, rev, _, errMsg := s.processGenericLibraryObservation(r.Context(), plexConn, "plex", trackers, obs)
			if errMsg != "" {
				queueFailures = append(queueFailures, errMsg)
				continue
			}
			queuedCount += q
			reviewCount += rev
			continue
		}
		if obs.ScanMeta.PlayerState != "" {
			state := strings.ToLower(strings.TrimSpace(obs.ScanMeta.PlayerState))
			if state != "" && state != "playing" && state != "buffering" {
				skippedInactiveSessions++
				s.Log("DEBUG", "POLL", fmt.Sprintf("Poll scan skipped inactive Plex session %q for %q (state=%s)", obs.ScanMeta.EpisodeTitle, expectedPlexUser, state))
				continue
			}
		}
		if !obs.ScanMeta.Completed {
			s.Log("DEBUG", fmt.Sprintf("Poll scan waiting for completion threshold: %q position=%d duration=%d", obs.ScanMeta.EpisodeTitle, obs.ScanMeta.ViewOffset, obs.ScanMeta.Duration))
			continue
		}
		libraryAllowed, libraryErr := plexLibraryAllowed(plexConn.AllowedLibs, obs.ScanMeta.LibraryID, obs.ScanMeta.LibraryTitle)
		if libraryErr != nil {
			skippedLibraries["invalid Plex library selection"]++
			s.Log("ERROR", fmt.Sprintf("Poll scan skipped %q because the saved Plex library selection is invalid: %v", obs.ScanMeta.EpisodeTitle, libraryErr))
			continue
		}
		if !libraryAllowed {
			skippedLibraries[obs.ScanMeta.LibraryTitle]++
			continue
		}

		seriesTitle := obs.SeriesTitle
		if seriesTitle == "" {
			seriesTitle = obs.ScanMeta.EpisodeTitle
		}
		seasonNum := obs.SeasonNumber
		epNum := obs.EpisodeNumber
		isMovie := strings.EqualFold(obs.MediaType, "movie") || sourceVideoFormat(obs.ScanMeta.SourceMediaType) == "movie"
		if epNum == 0 && isMovie {
			epNum = 1
		}

		isAnime := plexLibraryIsAnime(obs.ScanMeta.LibraryTitle, obs.ScanMeta.Genres) || strings.EqualFold(obs.MediaType, "anime") || s.isCatalogAnimeSeries(obs.MediaType, obs.ScanMeta.SeriesProviderIDs, obs.SeasonNumber, obs.EpisodeNumber)
		mediaType := "show"
		if isAnime {
			mediaType = "anime"
		} else if isMovie {
			mediaType = "movie"
		}

		if syncRulesHaveExclusions(rules) {
			if !obs.ScanMeta.MetadataVerified {
				skippedExclusions["metadata unavailable"]++
				s.Log("WARN", fmt.Sprintf("Poll scan skipped %q because configured exclusion metadata could not be verified", seriesTitle))
				continue
			}
			if reason := syncExclusionReason(rules, obs.ScanMeta.Collections, obs.ScanMeta.Tags, obs.ScanMeta.Genres); reason != "" {
				skippedExclusions[reason]++
				s.Log("INFO", fmt.Sprintf("Poll scan skipped excluded item %q (%s)", seriesTitle, reason))
				targetTrackers := s.routedTrackersForConnection(r.Context(), plexConn, plexConn.UserID, obs.ScanMeta.LibraryTitle, obs.ScanMeta.LibraryID, mediaType, isAnime)
				sourceObs := obs
				if sourceObs.SourceKey == "" {
					sourceObs.SourceKey = plexConn.ServerType + ":" + plexConn.ID + ":" + obs.ScanMeta.ExternalItemID
				}
				s.recordExcludedTimelineEvents(r.Context(), plexConn.UserID, targetTrackers, mediaType, obs.MediaItemID, seriesTitle, obs.Year, seasonNum, epNum, sourceVideoFormat(obs.ScanMeta.SourceMediaType), reason, canonicalScanIdempotencyKey(plexConn.UserID, plexConn.ID, plexConn.ServerType, sourceObs.SourceKey, "", obs.WatchedAt), &sourceObs)
				continue
			}
		}

		mediaTrackers, mediaMissingClientID := s.enabledTrackerNames(trackers, mediaType)
		if len(mediaTrackers) == 0 && len(mediaMissingClientID) == 0 {
			skippedMediaTypes[mediaType]++
		}
		for _, tracker := range mediaMissingClientID {
			missingClientIDs[tracker] = struct{}{}
		}
		targetTrackers := s.FilterTrackersForConnection(r.Context(), plexConn, obs.ScanMeta.LibraryTitle, obs.ScanMeta.LibraryID, isAnime, mediaTrackers)
		if len(mediaTrackers) > 0 && len(targetTrackers) == 0 {
			skippedLibraries[obs.ScanMeta.LibraryTitle]++
			continue
		}

		showTVDB := obs.ScanMeta.SeriesProviderIDs["tvdb"]
		showTMDB := obs.ScanMeta.SeriesProviderIDs["tmdb"]
		showAniDB := obs.ScanMeta.SeriesProviderIDs["anidb"]
		showIMDb := obs.ScanMeta.SeriesProviderIDs["imdb"]

		var mapped *mappings.Entry
		mappingSource := ""
		if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
			mapped, seasonNum, mappingSource = resolvePlaybackMapping(s.mappingsSvc, mediaType, obs.ScanMeta.SeriesProviderIDs, seriesTitle, "", seasonNum, epNum)
		}
		resolvedTVDB, resolvedTMDB := showTVDB, showTMDB
		resolvedAniDB, resolvedIMDb := showAniDB, showIMDb
		if mapped != nil {
			if resolvedTVDB == "" {
				resolvedTVDB = mapped.TVDBID
			}
			if resolvedTMDB == "" {
				resolvedTMDB = mapped.TMDBID
			}
			if resolvedAniDB == "" {
				resolvedAniDB = mapped.AniDBID
			}
			if resolvedIMDb == "" {
				resolvedIMDb = mapped.IMDbID
			}
		}
		if strings.EqualFold(mediaType, "anime") {
			if mapped == nil {
				s.Log("WARN", fmt.Sprintf("AniBridge poll miss: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q S%02dE%02d", seriesTitle, showTVDB, showTMDB, showAniDB, showIMDb, seasonNum, epNum))
			} else {
				s.Log("INFO", fmt.Sprintf("AniBridge poll match via %s: %q Plex IDs TVDB=%q TMDB=%q AniDB=%q IMDb=%q -> TVDB=%q MAL=%d AniList=%d S%02dE%02d", mappingSource, seriesTitle, showTVDB, showTMDB, showAniDB, showIMDb, resolvedTVDB, mapped.MALID, mapped.AniListID, seasonNum, epNum))
			}
		}

		queuedBeforeSession, reviewsBeforeSession := queuedCount, reviewCount
		watchedAt := time.Now().UTC()
		ratingKey := obs.ScanMeta.ExternalItemID
		if ratingKey == "" {
			ratingKey = obs.SourceKey
		}
		sessionID := obs.ScanMeta.SessionID
		if sessionID == "" {
			// Without a stable occurrence identity, completed server history is
			// safer than inventing another play on every polling cycle.
			continue
		}
		completedAt := int64(0)
		if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() &&
			obs.WatchedAt.Unix() >= watchedAt.Add(-time.Duration(obs.ScanMeta.ViewOffset)*time.Millisecond).Unix() {
			completedAt = obs.WatchedAt.Unix()
		}
		observation, err := s.db.ObserveSourcePlayback(r.Context(), "plex", u.ID, plexConn.ID, ratingKey, sessionID, watchedAt, completedAt, playbackMatchingWindow(obs.ScanMeta.Duration))
		if err != nil {
			queueFailures = append(queueFailures, "could not record Plex session playback: "+err.Error())
			continue
		}
		sourceKey := observation.SourceKey
		for _, trk := range targetTrackers {
			idempotencyKey := outbox.GenerateObservedIdempotencyKey(u.ID, mediaType, ratingKey, seasonNum, epNum, sourceKey)

			sourceMediaID := firstSeasonCatalogSource("plex:"+ratingKey, mediaType, seasonNum, obs.ScanMeta.SeriesProviderIDs)
			if resolvedTVDB != "" {
				sourceMediaID = "tvdb:" + resolvedTVDB
			} else if resolvedTMDB != "" {
				sourceMediaID = "tmdb:" + resolvedTMDB
			} else if resolvedIMDb != "" {
				sourceMediaID = "imdb:" + resolvedIMDb
			} else if resolvedAniDB != "" {
				sourceMediaID = "anidb:" + resolvedAniDB
			}
			targetMediaID := ""
			targetEpisode := epNum
			specialEpisode := mediaType == "anime" && seasonNum == 0
			mappedEpisode := false
			if mapped != nil {
				var targetID string
				var remappedEpisode int
				var ok bool
				if specialEpisode {
					targetID, remappedEpisode, ok = mapped.FindTargetEpisode(trk, epNum)
				} else {
					targetID, remappedEpisode, ok = mapped.FindTarget(trk, epNum)
				}
				if ok && targetID != "" {
					targetMediaID = fmt.Sprintf("%s:%s", trackerIDPrefix(trk), targetID)
					targetEpisode = remappedEpisode
					mappedEpisode = true
				}
			}
			if needsPreDispatchEpisodeReview(mapped, mediaType, trk, seasonNum, epNum, mappedEpisode) {
				reviewEvent := &model.OutboxItem{
					UserID: u.ID, Tracker: trk, MediaType: mediaType,
					MediaItemID: sourceMediaID, SeriesTitle: seriesTitle,
					SeasonNumber: seasonNum, EpisodeNumber: epNum,
					IdempotencyKey: idempotencyKey,
				}
				if err := createEpisodeMappingReview(r.Context(), s.db, reviewEvent, trk); err != nil {
					s.Log("ERROR", fmt.Sprintf("Plex poll episode mapping review failed for %q (%s): %v", seriesTitle, trk, err))
				} else {
					reviewCount++
				}
				continue
			}
			switch trk {
			case "myanimelist", "mal":
				if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "anilist":
				if targetMediaID == "" && mapped != nil && mapped.AniListID > 0 {
					targetMediaID = fmt.Sprintf("anilist:%d", mapped.AniListID)
				} else if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				}
			case "trakt":
				if targetMediaID == "" && resolvedTMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", resolvedTMDB)
				}
			case "simkl":
				if targetMediaID == "" && mapped != nil && mapped.MALID > 0 {
					targetMediaID = fmt.Sprintf("mal:%d", mapped.MALID)
				} else if targetMediaID == "" && resolvedTMDB != "" {
					targetMediaID = fmt.Sprintf("tmdb:%s", resolvedTMDB)
				}
			}

			item := &model.OutboxItem{
				ID:             uuid.NewString(),
				IdempotencyKey: idempotencyKey,
				UserID:         u.ID,
				Tracker:        trk,
				MediaType:      mediaType,
				VideoFormat:    sourceVideoFormat(obs.ScanMeta.SourceMediaType),
				MediaItemID:    sourceMediaID,
				TargetMediaID:  targetMediaID,
				SeriesTitle:    seriesTitle,
				SeasonNumber:   seasonNum,
				EpisodeNumber:  targetEpisode,
				Status:         "pending",
				MaxRetries:     5,
			}
			if queued, err := s.enqueuePlayback(r.Context(), item, observation); err == nil {
				if queued {
					queuedCount++
				}
				if resolveErr := s.db.ResolvePendingEpisodeReview(r.Context(), u.ID, trk, idempotencyKey); resolveErr != nil {
					s.Log("WARN", fmt.Sprintf("Could not resolve stale %s episode review for %q: %v", trk, seriesTitle, resolveErr))
				}
			} else {
				queueFailures = append(queueFailures, fmt.Sprintf("%s %q S%02dE%02d: %v", trk, seriesTitle, seasonNum, epNum, err))
				s.Log("ERROR", fmt.Sprintf("Plex poll scan could not enqueue %s for %q S%02dE%02d: %v", trk, seriesTitle, seasonNum, epNum, err))
			}
		}

		if queuedCount > queuedBeforeSession || reviewCount > reviewsBeforeSession {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Poll scan queued active playback: %q S%02dE%02d for user %q", seriesTitle, seasonNum, epNum, u.Username))
		} else {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Poll scan did not queue %q for user %q: no eligible tracker for media type %q or library %q", seriesTitle, u.Username, mediaType, obs.ScanMeta.LibraryTitle))
		}
	}
	// Active sessions and completed history are independent sources. A viewer
	// can finish one episode while the next remains active; checking history
	// only when the session pass enqueued nothing loses that completion.
	recentRequest := r.Clone(r.Context())
	query := recentRequest.URL.Query()
	query.Set("recent_history", "1")
	recentRequest.URL.RawQuery = query.Encode()
	recentRequest = recentRequest.WithContext(WithNestedScan(recentRequest.Context(), true))
	recentResponse := httptest.NewRecorder()
	s.runSyncFullScan(recentResponse, recentRequest, scheduled)
	if recentResponse.Code >= http.StatusBadRequest {
		if queuedCount == 0 && reviewCount == 0 {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(recentResponse.Code)
			_, _ = w.Write(recentResponse.Body.Bytes())
			return
		}
		s.Log("WARN", fmt.Sprintf("Poll scan queued %d active-session tasks but recent Plex history failed: %s", queuedCount, strings.TrimSpace(recentResponse.Body.String())))
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "partial", "active_sessions": rawSessionsCount,
			"session_queued_tasks": queuedCount, "queued_tasks": queuedCount, "tasks_queued": queuedCount,
			"reviews_created":      reviewCount,
			"recent_history_error": strings.TrimSpace(recentResponse.Body.String()),
			"message":              "Active playback was checked, but recent Plex history could not be checked; the next poll will retry it.",
		})
		return
	}
	var recentResult map[string]any
	if err := json.Unmarshal(recentResponse.Body.Bytes(), &recentResult); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read recent Plex history scan result")
		return
	}
	recentTasks, _ := recentResult["queued_tasks"].(float64)
	recentReviews, _ := recentResult["reviews_created"].(float64)
	totalQueuedTasks := queuedCount + int(recentTasks)
	totalReviewsCreated := reviewCount + int(recentReviews)
	recentResult["active_sessions"] = rawSessionsCount
	recentResult["inactive_sessions_skipped"] = skippedInactiveSessions
	recentResult["session_queued_tasks"] = queuedCount
	recentResult["session_reviews_created"] = reviewCount
	recentResult["queued_tasks"] = totalQueuedTasks
	recentResult["tasks_queued"] = totalQueuedTasks
	recentResult["reviews_created"] = totalReviewsCreated

	missingClientID := make([]string, 0, len(missingClientIDs))
	for tracker := range missingClientIDs {
		missingClientID = append(missingClientID, tracker)
	}
	sort.Strings(missingClientID)
	status := "ok"
	if sessPage.IncompleteCoverage || len(sessPage.CoverageWarnings) > 0 || len(missingClientID) > 0 || len(queueFailures) > 0 || sumIntMap(skippedMediaTypes) > 0 || sumIntMap(skippedLibraries) > 0 || sumIntMap(skippedExclusions) > 0 {
		status = "partial"
	}
	if scheduled {
		if totalQueuedTasks == 0 && totalReviewsCreated == 0 {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Plex poll idle for %q: %d active session(s), 0 tasks queued", expectedPlexUser, rawSessionsCount))
		} else {
			s.Log("DEBUG", "POLL", fmt.Sprintf("Scheduled Plex poll completed for %q: %d session(s), %d tasks queued, %d reviews", expectedPlexUser, rawSessionsCount, totalQueuedTasks, totalReviewsCreated))
		}
	} else {
		// Manual poll scan
		s.Log("INFO", "POLL", fmt.Sprintf("Manual Plex poll scan completed for %q: %d session(s), %d tasks queued, %d reviews", expectedPlexUser, rawSessionsCount, totalQueuedTasks, totalReviewsCreated))
		s.Log("DEBUG", "POLL", fmt.Sprintf("Manual Plex poll diagnostics for %q: returned_sessions=%d skipped_inactive=%d queued=%d reviews=%d queue_errors=%v", expectedPlexUser, rawSessionsCount, skippedInactiveSessions, totalQueuedTasks, totalReviewsCreated, queueFailures))
	}
	if status == "partial" {
		recentResult["status"] = "partial"
		recentResult["incomplete_coverage"] = true
	} else if recentResult["status"] == "empty" && totalQueuedTasks+totalReviewsCreated > 0 {
		recentResult["status"] = "ok"
	}
	recentResult["session_missing_client_id"] = missingClientID
	recentResult["session_skipped_by_media_type"] = skippedMediaTypes
	recentResult["session_skipped_by_library"] = skippedLibraries
	recentResult["session_skipped_by_exclusion"] = skippedExclusions
	recentResult["session_queue_errors"] = queueFailures
	recentResult["message"] = fmt.Sprintf("Poll checked %d active Plex session(s) and recent playback history; %d task(s) queued.", rawSessionsCount, totalQueuedTasks)
	writeJSON(w, http.StatusOK, recentResult)
}

func (s *Server) handleMappingsRebuild(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	var req struct {
		Type        string `json:"type"` // "anime" or "manga"
		SourceURL   string `json:"source_url"`
		MappingsURL string `json:"mappings_url"`
		URL         string `json:"url"`
	}
	_ = readJSON(r, &req)

	settings := s.loadMappingRefreshSettings(r.Context())
	targetURL := strings.TrimSpace(req.SourceURL)
	if targetURL == "" {
		targetURL = strings.TrimSpace(req.MappingsURL)
	}
	if targetURL == "" {
		targetURL = strings.TrimSpace(req.URL)
	}

	datasetType := strings.ToLower(strings.TrimSpace(req.Type))
	if datasetType == "" {
		if strings.Contains(strings.ToLower(targetURL), "anibridge") || strings.Contains(strings.ToLower(targetURL), "anime") {
			datasetType = "anime"
		} else {
			datasetType = "manga"
		}
	}

	if targetURL == "" {
		if datasetType == "anime" {
			targetURL = settings.AnimeURL
		} else {
			targetURL = settings.MangaURL
		}
	}
	targetURL = mappings.NormalizeSourceURL(datasetType, targetURL)

	s.Log("INFO", fmt.Sprintf("Mappings rebuild initiated for %s dataset from %s", datasetType, targetURL))

	if s.mappingsSvc != nil {
		go func(dtype, u string) {
			err := s.mappingsSvc.Rebuild(context.Background(), u, dtype)
			if err != nil {
				s.Log("ERROR", fmt.Sprintf("Failed to rebuild %s mappings dataset: %v", dtype, err))
			} else {
				s.Log("INFO", fmt.Sprintf("Successfully rebuilt %s mappings dataset! Active index count: %d", dtype, s.mappingsSvc.Count()))
				if dtype == "anime" {
					s.recoverCatalogAnimeReviews(context.Background())
				}
			}
		}(datasetType, targetURL)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"type":       datasetType,
		"message":    fmt.Sprintf("%s mappings rebuild initiated in background", strings.ToUpper(datasetType)),
		"source_url": targetURL,
	})
}

// ============================================================================
// Static Web Router
// ============================================================================

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// Root path navigation logic
	if path == "/" || path == "/index.html" {
		count, err := s.db.CountUsers(r.Context())
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		if count == 0 {
			http.Redirect(w, r, "/setup.html", http.StatusFound)
			return
		}

		u := UserFromContext(r.Context())
		if u == nil {
			http.Redirect(w, r, "/login.html", http.StatusFound)
			return
		}

		var data []byte
		var readErr error
		if diskData, diskErr := os.ReadFile(filepath.Join("web", "index.html")); diskErr == nil {
			data = diskData
		} else {
			data, readErr = web.StaticFS.ReadFile("index.html")
		}
		if readErr != nil && len(data) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		_, _ = w.Write(injectBasePathHTML(data, s.basePath()))
		return
	}

	if path == "/setup.html" {
		count, err := s.db.CountUsers(r.Context())
		if err == nil && count > 0 {
			http.Redirect(w, r, s.basePath()+"/login.html", http.StatusFound)
			return
		}
	}

	if path == "/login" || path == "/login/" {
		target := s.basePath() + "/login.html"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	cleanPath, ok := safeWebAssetPath(path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	var data []byte
	var err error
	if diskData, diskErr := os.ReadFile(filepath.Join("web", cleanPath)); diskErr == nil {
		data = diskData
	} else {
		data, err = fs.ReadFile(web.StaticFS, cleanPath)
	}
	if err != nil && len(data) == 0 {
		http.NotFound(w, r)
		return
	}

	// Content-type detection & cache-busting
	switch {
	case strings.HasSuffix(cleanPath, ".html"):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		data = injectBasePathHTML(data, s.basePath())
	case strings.HasSuffix(cleanPath, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
	case strings.HasSuffix(cleanPath, ".js"):
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
	case strings.HasSuffix(cleanPath, ".json"):
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
	case strings.HasSuffix(cleanPath, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
	case strings.HasSuffix(cleanPath, ".png"):
		w.Header().Set("Content-Type", "image/png")
	}

	_, _ = w.Write(data)
}

func safeWebAssetPath(requestPath string) (string, bool) {
	cleanPath := strings.TrimPrefix(requestPath, "/")
	if cleanPath == "" || strings.ContainsAny(cleanPath, "\\:\x00") || !fs.ValidPath(cleanPath) {
		return "", false
	}
	if filepath.IsAbs(cleanPath) || filepath.VolumeName(cleanPath) != "" {
		return "", false
	}
	return cleanPath, true
}

// handleProviders returns the public metadata descriptors of all registered provider modules for authenticated sessions.
func (s *Server) handleProviders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	reg := s.ProviderRegistry()
	descriptors := reg.AllDescriptors()

	writeJSON(w, http.StatusOK, map[string]any{
		"contract_version": 1,
		"providers":        descriptors,
	})
}

func canonicalScanIdempotencyKey(userID, connID, source, sourceKey, tracker string, watchedAt *time.Time) string {
	base := fmt.Sprintf("scan:%s:%s:%s:%s:%s", userID, connID, source, sourceKey, tracker)
	if watchedAt != nil && !watchedAt.IsZero() {
		return fmt.Sprintf("%s:%d", base, watchedAt.UTC().UnixNano())
	}
	return base
}

func (s *Server) isTrackerEligibleForMedia(trk model.TrackerAuth, mediaType string) bool {
	if !trk.IsEnabled {
		return false
	}
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	switch mt {
	case "anime":
		if !trk.SyncAnime {
			return false
		}
	case "movie", "show", "series":
		if !trk.SyncShows {
			return false
		}
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		if !trk.SyncManga {
			return false
		}
	default:
		if !trk.SyncAnime && !trk.SyncShows && !trk.SyncManga {
			return false
		}
	}

	if reg := s.ProviderRegistry(); reg != nil {
		if mod, ok := reg.GetTracker(trk.Tracker); ok {
			desc := mod.Describe()
			if len(desc.Capabilities.MediaTypes) > 0 {
				var cmt contracts.MediaType
				switch mt {
				case "anime":
					cmt = contracts.MediaTypeAnime
				case "movie":
					cmt = contracts.MediaTypeMovie
				case "show", "series":
					cmt = contracts.MediaTypeShow
				case "manga", "manhwa", "manhua", "reading", "chapter":
					cmt = contracts.MediaTypeManga
				case "novel":
					cmt = contracts.MediaTypeNovel
				}
				if cmt != "" && !desc.Capabilities.SupportsMediaType(cmt) {
					return false
				}
			}
			return true
		}
	}

	name := strings.ToLower(strings.TrimSpace(trk.Tracker))
	switch mt {
	case "anime":
		return name == "anilist" || name == "mal" || name == "myanimelist" || name == "simkl" || name == "trakt"
	case "movie", "show", "series":
		return name == "simkl" || name == "trakt"
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		return name == "anilist" || name == "mal" || name == "myanimelist"
	default:
		return true
	}
}

func (s *Server) matchModularLibraryScan(conns []model.MediaConnection, targetSource string) (*model.MediaConnection, contracts.LibraryModule, bool) {
	reg := s.ProviderRegistry()
	if reg == nil {
		return nil, nil, false
	}
	if targetSource != "" {
		if targetSource == "plex" || targetSource == "jellyfin" {
			return nil, nil, false
		}
		libMod, ok := reg.GetLibrary(targetSource)
		if !ok {
			return nil, nil, false
		}
		id := libMod.Describe().ID
		if id == "plex" || id == "jellyfin" {
			return nil, nil, false
		}
		for i := range conns {
			if conns[i].IsActive && (strings.EqualFold(conns[i].ServerType, targetSource) || strings.EqualFold(conns[i].ServerType, id) || libMod.Describe().HasAlias(conns[i].ServerType)) {
				return &conns[i], libMod, true
			}
		}
		return nil, nil, false
	}
	// When no explicit source is requested and neither built-in Plex nor Jellyfin is active,
	// dispatch any active registered custom library provider connection.
	for i := range conns {
		if conns[i].IsActive && (conns[i].ServerType == "plex" || conns[i].ServerType == "jellyfin") {
			return nil, nil, false
		}
	}
	for i := range conns {
		if !conns[i].IsActive {
			continue
		}
		if libMod, ok := reg.GetLibrary(conns[i].ServerType); ok {
			id := libMod.Describe().ID
			if id != "plex" && id != "jellyfin" {
				return &conns[i], libMod, true
			}
		}
	}
	return nil, nil, false
}

// runModularLibraryScan coordinates scanning, pagination, and task creation for registered library modules.
func (s *Server) runModularLibraryScan(w http.ResponseWriter, r *http.Request, u *model.User, targetSource string, trigger ScanTrigger, activeConn *model.MediaConnection, libMod contracts.LibraryModule) {
	r = r.WithContext(WithScanTrigger(r.Context(), trigger))
	r = s.refreshScanWatchlist(r, targetSource)
	if targetSource == "silo" {
		s.runSiloScan(w, r, u, trigger, activeConn, libMod)
		return
	}
	rawToken, decErr := crypto.Decrypt(activeConn.ServerToken, s.encKey)
	if decErr != nil && activeConn.ServerToken != "" {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("decrypt token for %s: %v", targetSource, decErr))
		return
	}
	var scopes []string
	if strings.TrimSpace(activeConn.AllowedLibs) != "" {
		_ = json.Unmarshal([]byte(activeConn.AllowedLibs), &scopes)
	}
	conn, openErr := libMod.OpenConnection(r.Context(), contracts.ConnectionBinding{
		ConnectionID: activeConn.ID,
		ServerURL:    activeConn.ServerURL,
		UserID:       activeConn.UserID,
		ProfileID:    activeConn.RemoteUserID,
		Token:        rawToken,
		Scopes:       scopes,
	})
	if openErr != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("open connection to %s: %v", targetSource, openErr))
		return
	}

	const modularPageBudget = 50
	var allObs []model.PlaybackObservation
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	seenCursors := make(map[string]struct{})
	sourceExhausted := false
	incompleteCoverage := false
	var coverageWarnings []string
	for pageIdx := 0; pageIdx < modularPageBudget; pageIdx++ {
		if err := r.Context().Err(); err != nil {
			writeError(w, http.StatusRequestTimeout, fmt.Sprintf("scan for %s cancelled", targetSource))
			return
		}
		page, readErr := conn.ReadObservations(r.Context(), contracts.ScanRequest{
			Trigger: string(trigger),
			Cursor:  cursor,
			Limit:   50,
		})
		if readErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("read observations from %s: %v", targetSource, readErr))
			return
		}
		if page.IncompleteCoverage {
			incompleteCoverage = true
		}
		if len(page.CoverageWarnings) > 0 {
			incompleteCoverage = true
			coverageWarnings = append(coverageWarnings, page.CoverageWarnings...)
		}
		allObs = append(allObs, page.Observations...)
		if !page.HasMore {
			sourceExhausted = true
			break
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("library provider %s reported HasMore=true with invalid or stalled cursor %q", targetSource, page.NextCursor))
			return
		}
		if _, dup := seenCursors[page.NextCursor]; dup {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("library provider %s reported HasMore=true with repeated cursor %q", targetSource, page.NextCursor))
			return
		}
		seenCursors[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}
	hasMore := !sourceExhausted
	if hasMore {
		incompleteCoverage = true
	}

	trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("load trackers for user %s: %v", u.ID, err))
		return
	}

	var queuedCount int
	var reviewsCount int
	if s.outboxRepo != nil {
		for _, obs := range allObs {
			q, rev, code, errMsg := s.processGenericLibraryObservation(r.Context(), activeConn, targetSource, trackers, obs)
			if errMsg != "" {
				writeError(w, code, errMsg)
				return
			}
			queuedCount += q
			reviewsCount += rev
		}
	}

	status := "completed"
	if hasMore || incompleteCoverage {
		status = "partial"
	}

	resp := map[string]any{
		"status":              status,
		"source":              targetSource,
		"active_sessions":     0,
		"checked_count":       len(allObs),
		"queued_tasks":        queuedCount,
		"reviews_created":     reviewsCount,
		"has_more":            hasMore,
		"incomplete_coverage": incompleteCoverage,
	}
	if len(coverageWarnings) > 0 {
		resp["coverage_warnings"] = coverageWarnings
	}
	if hasMore && cursor != "" {
		resp["next_cursor"] = cursor
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) processGenericLibraryObservation(ctx context.Context, activeConn *model.MediaConnection, sourceName string, trackers []model.TrackerAuth, obs model.PlaybackObservation) (int, int, int, string) {
	if s.outboxRepo == nil || activeConn == nil {
		return 0, 0, 0, ""
	}
	queuedCount, reviewsCount := 0, 0
	season := obs.SeasonNumber
	episode := obs.EpisodeNumber
	mediaType := strings.ToLower(strings.TrimSpace(obs.MediaType))
	if mediaType == "" {
		if episode > 0 || season > 0 {
			mediaType = "anime"
		} else {
			mediaType = "movie"
		}
	}

	// Incomplete anime observation lacking episode coordinates:
	// Do not guess from opaque key; route to candidate review for each eligible tracker destination (MOD-U01, MOD-U02)
	if mediaType == "anime" && episode < 1 {
		if s.db != nil {
			mediaID := obs.MediaItemID
			if mediaID == "" {
				mediaID = obs.SourceKey
			}
			sourceProvider := sourceName
			sourceID := mediaID
			if prefix, value, ok := strings.Cut(strings.TrimSpace(mediaID), ":"); ok && value != "" {
				sourceProvider = strings.ToLower(prefix)
				sourceID = value
			}
			seriesTitle := obs.SeriesTitle
			if seriesTitle == "" {
				seriesTitle = obs.SourceKey
			}
			for _, trk := range trackers {
				if !s.isTrackerEligibleForMedia(trk, mediaType) {
					continue
				}
				idempotencyKey := canonicalScanIdempotencyKey(activeConn.UserID, activeConn.ID, sourceName, obs.SourceKey, trk.Tracker, obs.WatchedAt)
				scopeData := map[string]any{
					"idempotency_key":      idempotencyKey,
					"media_type":           mediaType,
					"source_media_item_id": mediaID,
					"source_key":           obs.SourceKey,
					"connection_id":        activeConn.ID,
					"library_provider":     sourceName,
					"source_provider":      sourceName,
					"source_season":        season,
					"historical":           obs.Historical,
				}
				if obs.WatchedAt != nil && !obs.WatchedAt.IsZero() {
					scopeData["watched_at"] = obs.WatchedAt.UTC().Format(time.RFC3339Nano)
				}
				if obs.Year > 0 {
					scopeData["source_year"] = obs.Year
				}
				scopeJSON, _ := json.Marshal(scopeData)

				rev := &model.ReviewItem{
					ID:             uuid.NewString(),
					UserID:         activeConn.UserID,
					SeriesTitle:    seriesTitle,
					SourceProvider: sourceProvider,
					SourceID:       sourceID,
					SourceScope:    string(scopeJSON),
					Season:         season,
					Episode:        episode,
					TargetProvider: trk.Tracker,
					Status:         "pending",
				}
				storedID, created, err := s.db.CreateReviewRecord(ctx, rev)
				if err != nil {
					return 0, 0, http.StatusInternalServerError, fmt.Sprintf("persist candidate review for %s: %v", sourceName, err)
				}
				rev.ID = storedID
				if err := s.db.SavePlaybackObservation(ctx, storedID, &obs); err != nil {
					return 0, 0, http.StatusInternalServerError, fmt.Sprintf("persist observation for candidate review: %v", err)
				}
				if created {
					reviewsCount++
				}
			}
		}
		return queuedCount, reviewsCount, 0, ""
	}

	mediaItemID := obs.MediaItemID
	if mediaItemID == "" {
		mediaItemID = obs.SourceKey
	}

	seriesTitle := obs.SeriesTitle
	if seriesTitle == "" {
		seriesTitle = obs.SourceKey
	}

	for _, trk := range trackers {
		if !s.isTrackerEligibleForMedia(trk, mediaType) {
			continue
		}
		idempotencyKey := canonicalScanIdempotencyKey(activeConn.UserID, activeConn.ID, sourceName, obs.SourceKey, trk.Tracker, obs.WatchedAt)
		task := &model.OutboxItem{
			ID:             uuid.NewString(),
			IdempotencyKey: idempotencyKey,
			UserID:         activeConn.UserID,
			Tracker:        trk.Tracker,
			MediaType:      mediaType,
			MediaItemID:    mediaItemID,
			SeriesTitle:    seriesTitle,
			SeasonNumber:   season,
			EpisodeNumber:  episode,
			Status:         "pending",
			MaxRetries:     5,
			CreatedAt:      time.Now().UTC(),
			UpdatedAt:      time.Now().UTC(),
		}

		if err := s.db.SavePlaybackObservation(ctx, task.ID, &obs); err != nil {
			return 0, 0, http.StatusInternalServerError, fmt.Sprintf("persist playback observation: %v", err)
		}

		queued, enqueueErr := s.outboxRepo.EnqueueWithResult(ctx, task)
		if enqueueErr != nil {
			return 0, 0, http.StatusInternalServerError, fmt.Sprintf("enqueue scan task: %v", enqueueErr)
		}
		if queued {
			queuedCount++
		}
	}
	return queuedCount, reviewsCount, 0, ""
}

func (s *Server) openPlexLibraryConn(ctx context.Context, plexConn *model.MediaConnection, rawToken string, profileIdentity plexProfileIdentity, manualProfileMatches bool) (contracts.LibraryConnection, error) {
	reg := s.ProviderRegistry()
	if reg == nil {
		return nil, fmt.Errorf("provider registry not initialized")
	}
	libMod, ok := reg.GetLibrary("plex")
	if !ok {
		return nil, fmt.Errorf("plex library provider is not registered")
	}
	var scopes []string
	if strings.TrimSpace(plexConn.AllowedLibs) != "" {
		_ = json.Unmarshal([]byte(plexConn.AllowedLibs), &scopes)
	}
	return libMod.OpenConnection(ctx, contracts.ConnectionBinding{
		ConnectionID:         plexConn.ID,
		ServerURL:            plexConn.ServerURL,
		UserID:               plexConn.UserID,
		ProfileID:            plexConn.RemoteUserID,
		ProfileAliases:       profileIdentity.Aliases,
		ProfileAccountIDs:    profileIdentity.AccountIDs,
		ManualProfileMatches: manualProfileMatches,
		Token:                rawToken,
		Scopes:               scopes,
	})
}

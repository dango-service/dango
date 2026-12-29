package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
	"github.com/dango-service/dango/internal/providers/registry"
	"github.com/dango-service/dango/web"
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

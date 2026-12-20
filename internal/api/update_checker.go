package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultUpdateCheckURL = "https://api.github.com/repos/dango-service/dango/releases/latest"
	updateCacheTTL        = 12 * time.Hour
	updateForceCooldown   = 30 * time.Second
)

type updateCheckResult struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	ReleaseURL      string `json:"release_url,omitempty"`
	CheckedAt       string `json:"checked_at"`
	Error           string `json:"error,omitempty"`
}

type updateCheckCache struct {
	mu      sync.Mutex
	result  updateCheckResult
	checked time.Time
}

var globalUpdateCache updateCheckCache

func updateCheckEndpoint() string {
	if custom := strings.TrimSpace(os.Getenv("DANGO_UPDATE_CHECK_URL")); custom != "" {
		return custom
	}
	return defaultUpdateCheckURL
}

func (s *Server) currentVersionString() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.Version) != "" {
		return strings.TrimSpace(s.cfg.Version)
	}
	return "0.1.0"
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if !(s.cfg != nil && s.cfg.DevMode) && AuthKindFromContext(r.Context()) == authKindAPIToken {
		writeError(w, http.StatusForbidden, "API tokens cannot check for updates")
		return
	}
	if u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	force := r.URL.Query().Get("force") == "1" || strings.EqualFold(r.URL.Query().Get("force"), "true")
	res := checkForUpdates(r.Context(), s.currentVersionString(), updateCheckEndpoint(), force, &globalUpdateCache)
	writeJSON(w, http.StatusOK, res)
}

func checkForUpdates(ctx context.Context, currentVer, endpoint string, force bool, cache *updateCheckCache) updateCheckResult {
	now := time.Now().UTC()
	cache.mu.Lock()
	if !cache.checked.IsZero() && cache.result.CurrentVersion == currentVer {
		age := now.Sub(cache.checked)
		if (!force && age < updateCacheTTL) || (force && age < updateForceCooldown) {
			cached := cache.result
			cache.mu.Unlock()
			return cached
		}
	}
	cache.mu.Unlock()

	res := updateCheckResult{
		CurrentVersion: currentVer,
		CheckedAt:      now.Format(time.RFC3339),
	}

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		res.Error = "invalid update check URL"
		cache.store(res, now)
		return res
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "dango/"+strings.TrimPrefix(currentVer, "v"))

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		res.Error = "unable to reach update server"
		cache.store(res, now)
		return res
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		res.Error = fmt.Sprintf("update server returned HTTP %d", resp.StatusCode)
		cache.store(res, now)
		return res
	}

	var release struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		res.Error = "invalid release metadata"
		cache.store(res, now)
		return res
	}

	latest := strings.TrimSpace(release.TagName)
	res.LatestVersion = latest
	res.ReleaseURL = strings.TrimSpace(release.HTMLURL)
	res.UpdateAvailable = compareSemver(latest, currentVer) > 0
	cache.store(res, now)
	return res
}

func (c *updateCheckCache) store(res updateCheckResult, checked time.Time) {
	c.mu.Lock()
	c.result = res
	c.checked = checked
	c.mu.Unlock()
}

// compareSemver returns 1 if a > b, -1 if a < b, and 0 if equal or unparseable.
func compareSemver(a, b string) int {
	pa, okA := parseSemverParts(a)
	pb, okB := parseSemverParts(b)
	if !okA || !okB {
		return 0
	}
	for i := 0; i < 3; i++ {
		if pa[i] > pb[i] {
			return 1
		}
		if pa[i] < pb[i] {
			return -1
		}
	}
	return 0
}

func parseSemverParts(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" {
		return out, false
	}
	if dash := strings.IndexAny(v, "-+"); dash != -1 {
		v = v[:dash]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return out, false
	}
	for i := 0; i < len(parts); i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

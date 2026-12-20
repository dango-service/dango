package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/dango-service/dango/internal/sync/resolution"
	"github.com/google/uuid"
)

func trackerIDPrefix(tracker string) string {
	tracker = strings.ToLower(strings.TrimSpace(tracker))
	if tracker == "myanimelist" {
		return "mal"
	}
	return tracker
}

func configuredPlexUsername(conn *model.MediaConnection, user *model.User) string {
	if conn != nil && strings.TrimSpace(conn.RemoteUsername) != "" {
		return strings.TrimSpace(conn.RemoteUsername)
	}
	if user != nil {
		return strings.TrimSpace(user.PlexUser)
	}
	return ""
}

func plexUsernameMatches(actual string, expected ...string) bool {
	actual = strings.TrimSpace(actual)
	if actual == "" {
		return false
	}
	for _, candidate := range expected {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && strings.EqualFold(actual, candidate) {
			return true
		}
	}
	return false
}

func trackerSupportsMediaType(tracker model.TrackerAuth, mediaType string) bool {
	name := strings.ToLower(strings.TrimSpace(tracker.Tracker))
	if name != "anilist" && name != "mal" && name != "myanimelist" && name != "simkl" && name != "trakt" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "":
		return true
	case "anime":
		return tracker.SyncAnime
	case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
		if !tracker.SyncManga {
			return false
		}
		return name == "anilist" || name == "mal" || name == "myanimelist"
	case "show", "series", "movie":
		if !tracker.SyncShows {
			return false
		}
		return name == "simkl" || name == "trakt"
	default:
		return false
	}
}

func enabledTrackerNames(trackers []model.TrackerAuth, mediaTypes ...string) (enabled, missingClientID []string) {
	mediaType := ""
	if len(mediaTypes) > 0 {
		mediaType = mediaTypes[0]
	}
	for _, tracker := range trackers {
		if !tracker.IsEnabled || !trackerSupportsMediaType(tracker, mediaType) {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(tracker.Tracker))
		if (name == "simkl" || name == "trakt") && strings.TrimSpace(tracker.ClientID) == "" {
			missingClientID = append(missingClientID, name)
			continue
		}
		enabled = append(enabled, name)
	}
	return enabled, missingClientID
}

func (s *Server) trackerSupportsMediaType(tracker model.TrackerAuth, mediaType string) bool {
	reg := s.ProviderRegistry()
	if reg != nil {
		if mod, ok := reg.GetTracker(strings.ToLower(strings.TrimSpace(tracker.Tracker))); ok {
			caps := mod.Describe().Capabilities
			switch strings.ToLower(strings.TrimSpace(mediaType)) {
			case "":
				return true
			case "anime":
				return tracker.SyncAnime && caps.SupportsMediaType(contracts.MediaTypeAnime)
			case "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter":
				return tracker.SyncManga && (caps.SupportsMediaType(contracts.MediaTypeManga) || caps.SupportsMediaType(contracts.MediaTypeNovel))
			case "show", "series":
				return tracker.SyncShows && caps.SupportsMediaType(contracts.MediaTypeShow)
			case "movie":
				return tracker.SyncShows && caps.SupportsMediaType(contracts.MediaTypeMovie)
			default:
				return false
			}
		}
	}
	return trackerSupportsMediaType(tracker, mediaType)
}

func (s *Server) enabledTrackerNames(trackers []model.TrackerAuth, mediaTypes ...string) (enabled, missingClientID []string) {
	reg := s.ProviderRegistry()
	if reg == nil {
		return enabledTrackerNames(trackers, mediaTypes...)
	}
	mediaType := ""
	if len(mediaTypes) > 0 {
		mediaType = mediaTypes[0]
	}
	for _, tracker := range trackers {
		if !tracker.IsEnabled || !s.trackerSupportsMediaType(tracker, mediaType) {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(tracker.Tracker))
		requiresCID := name == "simkl" || name == "trakt"
		if mod, ok := reg.GetTracker(name); ok {
			desc := mod.Describe()
			requiresCID = desc.Capabilities.RequiresClientID
		}
		if requiresCID && strings.TrimSpace(tracker.ClientID) == "" {
			missingClientID = append(missingClientID, name)
			continue
		}
		enabled = append(enabled, name)
	}
	return enabled, missingClientID
}

func sumIntMap(values map[string]int) int {
	total := 0
	for _, value := range values {
		total += value
	}
	return total
}

func resolvedTrackerID(tracker, mediaItemID string) string {
	prefix := trackerIDPrefix(tracker) + ":"
	if strings.HasPrefix(strings.ToLower(mediaItemID), prefix) && len(mediaItemID) > len(prefix) {
		return mediaItemID
	}
	return "unmapped"
}

func excludedValue(items, excluded []string) (string, bool) {
	return excludedValueWithCompound(items, excluded, false)
}

func excludedGenreValue(items, excluded []string) (string, bool) {
	return excludedValueWithCompound(items, excluded, true)
}

func excludedValueWithCompound(items, excluded []string, splitAmpersand bool) (string, bool) {
	normalize := func(value string) string {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "ignored" {
			return "ignore"
		}
		if value == "series" {
			return value
		}
		if len(value) > 4 && strings.HasSuffix(value, "s") && !strings.HasSuffix(value, "ss") && !strings.HasSuffix(value, "us") && !strings.HasSuffix(value, "is") {
			return strings.TrimSuffix(value, "s")
		}
		return value
	}
	for _, item := range items {
		itemValue := normalize(item)
		if itemValue == "" {
			continue
		}
		var parts []string
		if splitAmpersand && strings.Contains(item, "&") {
			for _, part := range strings.Split(item, "&") {
				if normPart := normalize(part); normPart != "" {
					parts = append(parts, normPart)
				}
			}
		}
		for _, rule := range excluded {
			ruleValue := normalize(rule)
			if itemValue == ruleValue {
				return item, true
			}
			for _, part := range parts {
				if part == ruleValue {
					return item, true
				}
			}
		}
	}
	return "", false
}

func syncRulesHaveExclusions(rules *model.SyncRules) bool {
	return rules != nil && len(rules.ExcludedCollections)+len(rules.ExcludedTags)+len(rules.ExcludedGenres) > 0
}

// plexLibraryAllowed applies the user's Plex library selection consistently to
// webhook, full-scan, and poll-scan ingestion. An empty selection means no
// filter (all libraries), matching the Connections UI and Sync Routing.
func plexLibraryAllowed(rawAllowedLibraries, libraryID, libraryTitle string) (bool, error) {
	rawAllowedLibraries = strings.TrimSpace(rawAllowedLibraries)
	if rawAllowedLibraries == "" || rawAllowedLibraries == "[]" {
		return true, nil
	}

	var allowed []string
	if err := json.Unmarshal([]byte(rawAllowedLibraries), &allowed); err != nil {
		return false, fmt.Errorf("decode Plex allowed libraries: %w", err)
	}
	if len(allowed) == 0 {
		return false, nil
	}
	for _, value := range allowed {
		value = strings.TrimSpace(value)
		if value != "" && (strings.EqualFold(value, strings.TrimSpace(libraryID)) || strings.EqualFold(value, strings.TrimSpace(libraryTitle))) {
			return true, nil
		}
	}
	return false, nil
}

func plexLibraryIsAnime(libraryTitle string, genres []string) bool {
	if strings.Contains(strings.ToLower(libraryTitle), "anime") {
		return true
	}
	for _, genre := range genres {
		if strings.EqualFold(strings.TrimSpace(genre), "anime") {
			return true
		}
	}
	return false
}

// Classify a series from its parent catalog IDs before tracker routing.
func (s *Server) isCatalogAnimeSeries(mediaType string, ids map[string]string, season, episode int) bool {
	if mediaType != "show" && mediaType != "series" {
		return false
	}
	if validAnimeCatalogID(ids["anilist"]) || validAnimeCatalogID(ids["mal"]) {
		return true
	}
	entry, _, _ := findCommunityMappingForEpisode(s.mappingsSvc, "anime", ids["tvdb"], ids["tmdb"], ids["anidb"], ids["imdb"], "", season, episode)
	return entry != nil && !model.IsReadingMediaType(entry.Type) && (entry.AniListID > 0 || entry.MALID > 0)
}

func validAnimeCatalogID(raw string) bool {
	id, err := strconv.Atoi(raw)
	return err == nil && id > 0
}

func findAnimeTrackerIDMapping(svc *mappings.Service, anilistID, malID string, episode int) (*mappings.Entry, string) {
	if svc == nil || !svc.IsLoaded() {
		return nil, ""
	}
	for _, candidate := range []struct {
		provider string
		id       string
		find     func(int, string) *mappings.Entry
	}{
		{"anilist", anilistID, svc.FindByAniListForType},
		{"mal", malID, svc.FindByMALForType},
	} {
		if !validAnimeCatalogID(candidate.id) {
			continue
		}
		id, _ := strconv.Atoi(candidate.id)
		entry := candidate.find(id, "anime")
		if entry != nil && (entry.HasMappedEpisode(episode) || !entry.HasAnyEpisodeMap()) {
			return entry, candidate.provider
		}
	}
	return nil, ""
}

// Parent catalog IDs establish the series identity. A title lookup must never
// substitute another adaptation when an explicit catalog ID was supplied.
func resolvePlaybackMapping(svc *mappings.Service, mediaType string, ids map[string]string, title, originalTitle string, season, episode int) (*mappings.Entry, int, string) {
	if mediaType == "anime" && (validAnimeCatalogID(ids["anilist"]) || validAnimeCatalogID(ids["mal"])) {
		entry, mappedSeason, source := findCommunityMappingForEpisode(svc, mediaType, ids["tvdb"], ids["tmdb"], ids["anidb"], ids["imdb"], "", season, episode)
		if entry == nil && season == 1 {
			entry, source = findAnimeTrackerIDMapping(svc, ids["anilist"], ids["mal"], episode)
		}
		return entry, mappedSeason, source
	}
	return findFullScanCommunityMapping(svc, mediaType, ids["tvdb"], ids["tmdb"], ids["anidb"], ids["imdb"], title, originalTitle, season, episode)
}

// Parent anime IDs can identify the first season directly. Later seasons
// require a part mapping before reusing a catalog identity.
func firstSeasonCatalogSource(fallback, mediaType string, season int, ids map[string]string) string {
	if mediaType == "anime" && season == 1 {
		for _, provider := range []string{"anilist", "mal"} {
			if validAnimeCatalogID(ids[provider]) {
				return provider + ":" + ids[provider]
			}
		}
	}
	return fallback
}

func setLibraryCatalogIDs(entry *model.LibraryEntry, mapped *mappings.Entry, anilist, mal string, season int) {
	if mapped != nil {
		if mapped.AniListID > 0 {
			entry.AniListID = &mapped.AniListID
		}
		if mapped.MALID > 0 {
			entry.MALID = &mapped.MALID
		}
	} else if entry.MediaType == "anime" && season == 1 {
		if id, err := strconv.Atoi(anilist); err == nil && id > 0 {
			entry.AniListID = &id
		}
		if id, err := strconv.Atoi(mal); err == nil && id > 0 {
			entry.MALID = &id
		}
	}
}

func syncExclusionReason(rules *model.SyncRules, collections, tags, genres []string) string {
	if !syncRulesHaveExclusions(rules) {
		return ""
	}
	if value, ok := excludedValue(collections, rules.ExcludedCollections); ok {
		return "collection: " + value
	}
	if value, ok := excludedValue(tags, rules.ExcludedTags); ok {
		return "tag: " + value
	}
	if value, ok := excludedGenreValue(genres, rules.ExcludedGenres); ok {
		return "genre: " + value
	}
	return ""
}

func (s *Server) recordExcludedTimelineEvents(
	ctx context.Context,
	userID string,
	targetTrackers []string,
	mediaType, mediaItemID, seriesTitle string,
	year, season, episode int,
	videoFormat, reason, baseKey string,
	obs *model.PlaybackObservation,
) {
	if s == nil || s.db == nil || strings.TrimSpace(reason) == "" || len(targetTrackers) == 0 {
		return
	}
	msg := "Excluded " + strings.TrimSpace(reason)
	for _, tracker := range targetTrackers {
		tracker = strings.TrimSpace(tracker)
		if tracker == "" {
			continue
		}
		key := strings.TrimSpace(baseKey)
		if key == "" {
			key = outbox.GenerateObservedIdempotencyKey(userID, mediaType, mediaItemID, season, episode, "")
		}
		if err := s.db.RecordSupersededExclusion(ctx, &model.OutboxItem{
			ID:             uuid.NewString(),
			IdempotencyKey: "excluded:" + key + ":" + strings.ToLower(tracker),
			UserID:         userID,
			Tracker:        tracker,
			MediaType:      mediaType,
			VideoFormat:    videoFormat,
			MediaItemID:    mediaItemID,
			SeriesTitle:    seriesTitle,
			Year:           year,
			SeasonNumber:   season,
			EpisodeNumber:  episode,
			Status:         "superseded",
			MaxRetries:     5,
			LastError:      &msg,
		}, obs); err != nil {
			s.Log("WARN", fmt.Sprintf("Failed to record excluded timeline item for %q (%s): %v", seriesTitle, tracker, err))
		}
	}
}

func (s *Server) routedTrackersForConnection(ctx context.Context, conn *model.MediaConnection, userID, libraryTitle, libraryID, mediaType string, isAnime bool) []string {
	if s == nil || s.db == nil || userID == "" {
		return nil
	}
	trackers, err := s.db.GetTrackersByUserID(ctx, userID)
	if err != nil {
		return nil
	}
	enabledTrackers, _ := s.enabledTrackerNames(trackers, mediaType)
	if len(enabledTrackers) == 0 {
		return nil
	}
	return s.FilterTrackersForConnection(ctx, conn, libraryTitle, libraryID, isAnime, enabledTrackers)
}

func appendUniqueValues(dst []string, src ...string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, value := range dst {
		seen[strings.ToLower(strings.TrimSpace(value))] = struct{}{}
	}
	for _, value := range src {
		key := strings.ToLower(strings.TrimSpace(value))
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		dst = append(dst, value)
	}
	return dst
}

func requiresExplicitSpecialMap(tracker string) bool {
	switch strings.ToLower(strings.TrimSpace(tracker)) {
	case "anilist", "mal", "myanimelist", "simkl", "trakt":
		return true
	default:
		return false
	}
}

// findCommunityMappingForEpisode resolves the source against all external IDs
// the media server can provide before falling back to an exact title. It keeps
// the catalog's episode/season conversion rules intact, including Season 0.
func findCommunityMappingForEpisode(svc *mappings.Service, mediaType, tvdbID, tmdbID, anidbID, imdbID, title string, season, episode int) (*mappings.Entry, int, string) {
	if svc == nil || !svc.IsLoaded() {
		return nil, season, ""
	}
	if strings.EqualFold(mediaType, "show") || strings.EqualFold(mediaType, "series") {
		return nil, season, ""
	}
	hasProviderID := hasCommunityProviderID(mediaType, tvdbID, tmdbID, anidbID, imdbID)
	if strings.EqualFold(mediaType, "anime") {
		for _, source := range []struct{ provider, id string }{
			{"tvdb", tvdbID},
			{"tmdb", tmdbID},
			{"anidb", anidbID},
			{"imdb", imdbID},
		} {
			if strings.TrimSpace(source.id) == "" {
				continue
			}
			mapped, _, targetSeason, _, _ := svc.ResolveEpisodeMappingByProvider(source.provider, source.id, "", season, episode)
			if mapped != nil {
				return mapped, targetSeason, source.provider
			}
		}
	}
	// A title can be shared by multiple seasons that have different AniList/MAL
	// entries. If Plex supplied stable catalog IDs but none matched this season,
	// an exact title fallback can silently select the first season's entry. Leave
	// the item unmapped so the dispatcher sends it to review instead.
	if hasProviderID {
		return nil, season, ""
	}
	if title != "" {
		if mapped := svc.FindByTitle(title); mapped != nil {
			return mapped, season, "title"
		}
	}
	return nil, season, ""
}

func hasCommunityProviderID(mediaType, tvdbID, tmdbID, anidbID, imdbID string) bool {
	if !strings.EqualFold(mediaType, "anime") {
		return false
	}
	return strings.TrimSpace(tvdbID) != "" || strings.TrimSpace(tmdbID) != "" ||
		strings.TrimSpace(anidbID) != "" || strings.TrimSpace(imdbID) != ""
}

func findFullScanCommunityMapping(svc *mappings.Service, mediaType, tvdbID, tmdbID, anidbID, imdbID, title, originalTitle string, season, episode int) (*mappings.Entry, int, string) {
	entry, resolvedSeason, source := findCommunityMappingForEpisode(svc, mediaType, tvdbID, tmdbID, anidbID, imdbID, title, season, episode)
	if mediaType == "show" || mediaType == "series" || entry != nil || strings.TrimSpace(originalTitle) == "" || hasCommunityProviderID(mediaType, tvdbID, tmdbID, anidbID, imdbID) {
		return entry, resolvedSeason, source
	}
	if svc != nil {
		if originalTitleMatch := svc.FindByTitle(originalTitle); originalTitleMatch != nil {
			return originalTitleMatch, resolvedSeason, "title"
		}
	}
	return nil, resolvedSeason, ""
}

func createEpisodeMappingReview(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker string) error {
	return resolution.CreateEpisodeMappingReview(ctx, db, item, tracker)
}

func needsManualEpisodeMapping(mapped *mappings.Entry, mediaType, tracker string, season, episode int, mappedEpisode bool) bool {
	if !strings.EqualFold(mediaType, "anime") {
		return false
	}
	if mappedEpisode && mapped != nil && mapped.HasMappedEpisode(episode) {
		return false
	}
	if mapped != nil {
		if _, ok := mapped.FindConsistentMappedEpisode(episode); ok {
			return false
		}
	}
	// A catalog ID or title match does not prove that the source episode has
	// the same position in the destination catalog. Require explicit episode
	// coverage, or a consistent cross-tracker conversion, for anime episodes.
	return true
}

// These dispatchers resolve catalog identity before asking for an uncovered
// episode mapping, so their review rows can include the destination ID.
func needsPreDispatchEpisodeReview(mapped *mappings.Entry, mediaType, tracker string, season, episode int, mappedEpisode bool) bool {
	switch strings.ToLower(strings.TrimSpace(tracker)) {
	case "simkl", "trakt", "mal", "myanimelist", "anilist":
		return false
	default:
		return needsManualEpisodeMapping(mapped, mediaType, tracker, season, episode, mappedEpisode)
	}
}

func normalizeManualTrackerID(tracker, raw string) (string, error) {
	tracker = trackerIDPrefix(tracker)
	raw = strings.TrimSpace(raw)
	if prefix, value, ok := strings.Cut(raw, ":"); ok && strings.EqualFold(prefix, tracker) {
		raw = strings.TrimSpace(value)
	}
	if parsed, err := url.Parse(raw); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if tracker == "simkl" {
			for i := 0; i+1 < len(parts); i++ {
				if parts[i] == "tv" || parts[i] == "movies" {
					raw = parts[i+1]
					break
				}
			}
		} else if tracker == "trakt" && (strings.EqualFold(parsed.Hostname(), "app.trakt.tv") || strings.EqualFold(parsed.Hostname(), "trakt.tv")) {
			for i := 0; i+1 < len(parts); i++ {
				if parts[i] == "shows" || parts[i] == "movies" {
					raw = parts[i+1]
					break
				}
			}
		}
	}
	if tracker == "trakt" && raw != "" {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
			return strconv.FormatInt(id, 10), nil
		}
		for _, ch := range raw {
			if !(ch >= 'a' && ch <= 'z') && !(ch >= 'A' && ch <= 'Z') && !(ch >= '0' && ch <= '9') && ch != '-' && ch != '_' {
				return "", fmt.Errorf("enter a numeric Trakt ID, slug, or Trakt media URL")
			}
		}
		return raw, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return "", fmt.Errorf("enter a numeric %s catalog ID (Simkl URLs are also accepted)", tracker)
	}
	return strconv.FormatInt(id, 10), nil
}

type contextKey string

const (
	userContextKey         = contextKey("dango_user")
	authKindContextKey     = contextKey("dango_auth_kind")
	apiTokenHashContextKey = contextKey("dango_api_token_hash")
	authKindSession        = "session"
	authKindAPIToken       = "api_token"
)

// MaxBodyBytes sets the maximum allowed request body size to protect against memory exhaustion.
const MaxBodyBytes = 10 * 1024 * 1024 // 10 MB

// readJSON reads and deserializes the request body using a bounded streaming decoder.
func readJSON(r *http.Request, dest any) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(r.Body, MaxBodyBytes))
	if err := decoder.Decode(dest); err != nil {
		return fmt.Errorf("decode json: %w", err)
	}
	return nil
}

// writeJSON serializes data as JSON and sets the appropriate content type and status code.
func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// writeError writes a structured JSON error response.
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{
		"error": message,
	})
}

// withUser attaches a user to the request context.
func withUser(ctx context.Context, u *model.User) context.Context {
	return context.WithValue(ctx, userContextKey, u)
}

// UserFromContext retrieves the authenticated user from the context, or nil.
func UserFromContext(ctx context.Context) *model.User {
	if val := ctx.Value(userContextKey); val != nil {
		if u, ok := val.(*model.User); ok {
			return u
		}
	}
	return nil
}

func withAuthKind(ctx context.Context, kind string) context.Context {
	return context.WithValue(ctx, authKindContextKey, kind)
}

func AuthKindFromContext(ctx context.Context) string {
	if val := ctx.Value(authKindContextKey); val != nil {
		if kind, ok := val.(string); ok {
			return kind
		}
	}
	return ""
}

func withAPITokenHash(ctx context.Context, tokenHash string) context.Context {
	return context.WithValue(ctx, apiTokenHashContextKey, tokenHash)
}

func APITokenHashFromContext(ctx context.Context) string {
	if val := ctx.Value(apiTokenHashContextKey); val != nil {
		if hash, ok := val.(string); ok {
			return hash
		}
	}
	return ""
}

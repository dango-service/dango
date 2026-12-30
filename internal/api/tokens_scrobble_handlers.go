package api

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/auth"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync/resolution"
	"github.com/google/uuid"
)

// handleUserTokensGet returns all personal API access tokens for the authenticated user.
func (s *Server) handleUserTokensGet(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	tokens, err := s.db.GetUserTokens(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load API tokens")
		return
	}

	if tokens == nil {
		tokens = []model.UserToken{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"tokens": tokens,
	})
}

// handleUserTokensCreate provisions a new personal API token for external scrobblers and manga readers.
func (s *Server) handleUserTokensCreate(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	_ = readJSON(r, &req)

	tokenName := strings.TrimSpace(req.Name)
	if tokenName == "" {
		tokenName = "Default Token"
	}

	rawToken := "dango_tok_" + auth.GenerateToken()[:32]
	tokenPrefix := rawToken[:16]
	tokenHash := auth.HashToken(rawToken)

	tokenRecord := &model.UserToken{
		TokenHash:   tokenHash,
		UserID:      u.ID,
		Name:        tokenName,
		TokenPrefix: tokenPrefix,
	}

	if err := s.db.CreateUserToken(r.Context(), tokenRecord); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create API token")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"token":        rawToken,
		"name":         tokenRecord.Name,
		"token_hash":   tokenRecord.TokenHash,
		"token_prefix": tokenRecord.TokenPrefix,
	})
}

// handleUserTokenDelete revokes an existing personal API access token.
func (s *Server) handleUserTokenDelete(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	tokenHash := r.PathValue("hash")
	if tokenHash == "" {
		writeError(w, http.StatusBadRequest, "Token hash is required")
		return
	}

	if err := s.db.DeleteUserToken(r.Context(), u.ID, tokenHash); err != nil {
		writeError(w, http.StatusNotFound, "Token not found or already deleted")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
	})
}

const pairingPinTTL = 5 * time.Minute

func generatePairingPin() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", fmt.Errorf("generate pairing PIN: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func hashPairingPin(pin string) string {
	return auth.HashToken("dango_pin_v1:" + pin)
}

func normalizePairingPin(raw string) (string, bool) {
	var b strings.Builder
	b.Grow(6)
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '-' {
			continue
		}
		if ch < '0' || ch > '9' {
			return "", false
		}
		b.WriteByte(ch)
	}
	pin := b.String()
	if len(pin) != 6 {
		return "", false
	}
	return pin, true
}

// handleUserTokenPinCreate generates a short-lived, single-use 6-digit pairing PIN
// that an external client can exchange for a personal API token.
func (s *Server) handleUserTokenPinCreate(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	_ = readJSON(r, &req)

	label := strings.TrimSpace(req.Name)
	if runes := []rune(label); len(runes) > 80 {
		label = string(runes[:80])
	}

	now := s.now().UTC()
	expiresAt := now.Add(pairingPinTTL)

	var pin string
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		pin, err = generatePairingPin()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to generate pairing PIN")
			return
		}
		err = s.db.CreateUserTokenPin(r.Context(), u.ID, hashPairingPin(pin), label, now, expiresAt)
		if !errors.Is(err, database.ErrPinCollision) {
			break
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to store pairing PIN")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"pin":        pin,
		"name":       label,
		"expires_at": expiresAt.UTC().Format(time.RFC3339),
		"expires_in": int(pairingPinTTL.Seconds()),
	})
}

// handlePinClaim exchanges a valid single-use 6-digit pairing PIN for a new personal API token.
func (s *Server) handlePinClaim(w http.ResponseWriter, r *http.Request) {
	clientIP := extractClientIP(r)
	if s.pinLimiter != nil && !s.pinLimiter.Allow(clientIP) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "Too many PIN attempts. Please wait a minute and try again.")
		return
	}

	var req struct {
		Pin  string `json:"pin"`
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	pin, ok := normalizePairingPin(req.Pin)
	if !ok {
		writeError(w, http.StatusBadRequest, "Enter a valid 6-digit pairing PIN")
		return
	}

	rawToken := "dango_tok_" + auth.GenerateToken()[:32]
	tokenPrefix := rawToken[:16]
	tokenHash := auth.HashToken(rawToken)

	claimed, username, err := s.db.ClaimUserTokenPin(r.Context(), hashPairingPin(pin), req.Name, tokenHash, tokenPrefix, s.now())
	if errors.Is(err, database.ErrInvalidOrExpiredPin) {
		writeError(w, http.StatusUnauthorized, "Invalid or expired pairing PIN")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to claim pairing PIN")
		return
	}

	s.Log("INFO", "AUTH", fmt.Sprintf("Paired new API token %q (%s...) via PIN for user %q", claimed.Name, claimed.TokenPrefix, username))

	writeJSON(w, http.StatusOK, map[string]any{
		"token":        rawToken,
		"name":         claimed.Name,
		"token_hash":   claimed.TokenHash,
		"token_prefix": claimed.TokenPrefix,
		"username":     username,
	})
}

type scrobbleRequest struct {
	Title         string         `json:"title"`
	SeriesTitle   string         `json:"series_title"`
	Series        string         `json:"series"`
	MediaTitle    string         `json:"media_title"`
	Episode       *float64       `json:"episode"`
	EpisodeNumber *float64       `json:"episode_number"`
	Chapter       *float64       `json:"chapter"`
	Progress      *float64       `json:"progress"`
	Season        *int           `json:"season"`
	SeasonNumber  *int           `json:"season_number"`
	Type          string         `json:"type"`
	MediaType     string         `json:"media_type"`
	VideoFormat   string         `json:"video_format"`
	OccurrenceID  string         `json:"occurrence_id"`
	Year          int            `json:"year"`
	Volume        *int           `json:"volume"`
	Identifiers   map[string]any `json:"identifiers"`
	Trackers      []string       `json:"trackers"`
	Rating        *float64       `json:"rating"`
	ChapterScheme string         `json:"chapter_scheme"`
	ReadAt        *string        `json:"read_at"`
	WatchedAt     *string        `json:"watched_at"`
}

// handleScrobble processes direct scrobble events from external clients, manga apps, or scripts.
func (s *Server) handleScrobble(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		if strings.Contains(r.URL.Path, "reading") {
			s.Log("WARN", fmt.Sprintf("Reading webhook rejected before processing: authentication failed (remote=%q delivery=%q)", r.RemoteAddr, r.Header.Get("X-Kumiho-Delivery")))
		}
		writeError(w, http.StatusUnauthorized, "Authentication required (Bearer token, X-API-Key, or session)")
		return
	}

	var req scrobbleRequest
	if err := readJSON(r, &req); err != nil {
		s.Log("WARN", fmt.Sprintf("Reading webhook from %q rejected: invalid JSON (delivery=%q)", u.Username, r.Header.Get("X-Kumiho-Delivery")))
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if req.Trackers != nil && len(req.Trackers) == 0 {
		writeError(w, http.StatusBadRequest, "Choose at least one tracker or omit trackers for all eligible destinations")
		return
	}
	deliveryID := strings.TrimSpace(r.Header.Get("X-Kumiho-Delivery"))

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = strings.TrimSpace(req.SeriesTitle)
	}
	if title == "" {
		title = strings.TrimSpace(req.Series)
	}
	if title == "" {
		title = strings.TrimSpace(req.MediaTitle)
	}
	if title == "" {
		s.Log("INFO", fmt.Sprintf("Reading webhook received: user=%q title=missing delivery=%q", u.Username, deliveryID))
		s.Log("WARN", fmt.Sprintf("Reading webhook from %q rejected: title is missing (delivery=%q)", u.Username, deliveryID))
		writeError(w, http.StatusBadRequest, "Title is required")
		return
	}
	s.Log("INFO", fmt.Sprintf("Reading webhook received: user=%q title=%q media_type=%q type=%q mal_id=%d anilist_id=%d delivery=%q", u.Username, title, req.MediaType, req.Type,
		readingIdentifier(req.Identifiers, "mal_id", "mal", "myanimelist"), readingIdentifier(req.Identifiers, "anilist_id", "anilist", "al_id", "al"), deliveryID))

	readingEndpoint := strings.Contains(r.URL.Path, "reading")
	mediaType := strings.ToLower(strings.TrimSpace(req.MediaType))
	if mediaType == "" {
		mediaType = strings.ToLower(strings.TrimSpace(req.Type))
	}
	if mediaType == "" {
		mediaType = "unknown"
	}
	switch mediaType {
	case "tv", "series", "episode":
		mediaType = "show"
	}
	isExplicitVideo := mediaType == "anime" || mediaType == "show" || mediaType == "movie"
	readingEvent := readingEndpoint || mediaType == "reading" || mediaType == "chapter" || (!isExplicitVideo && (req.Chapter != nil || req.Volume != nil))
	needsTypeReview := mediaType == "unknown" || mediaType == "reading" || mediaType == "chapter" || mediaType == "video"
	if needsTypeReview && readingEvent {
		mediaType = "reading"
	} else if needsTypeReview && !readingEvent && hasValidScrobbleIdentifier(req.Identifiers, false) {
		if err := validateVideoIdentifiers(req.Identifiers); err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		hasAnimeID := readingIdentifier(req.Identifiers, "anilist_id", "anilist", "al_id", "al") > 0 ||
			readingIdentifier(req.Identifiers, "mal_id", "mal", "myanimelist") > 0 ||
			readingIdentifier(req.Identifiers, "anidb_id", "anidb") > 0
		if hasAnimeID {
			mediaType = "anime"
			needsTypeReview = false
			isExplicitVideo = true
		} else {
			seasonHint := -1
			if req.Season != nil && *req.Season >= 0 {
				seasonHint = *req.Season
			} else if req.SeasonNumber != nil && *req.SeasonNumber >= 0 {
				seasonHint = *req.SeasonNumber
			}
			resolvedAnime := false
			if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
				if resolved := s.mappingsSvc.ResolveWithSeason(title, seasonHint, req.Identifiers); resolved != nil && !model.IsReadingMediaType(resolved.Type) && (resolved.AniListID > 0 || resolved.MALID > 0) {
					mediaType = "anime"
					resolvedAnime = true
					if strings.EqualFold(resolved.Type, "movie") && strings.TrimSpace(req.VideoFormat) == "" {
						req.VideoFormat = "movie"
					}
				}
			}
			if !resolvedAnime {
				tvdbID := scrobbleStringIdentifier(req.Identifiers, "tvdb_id", "tvdb")
				tmdbID := scrobbleStringIdentifier(req.Identifiers, "tmdb_id", "tmdb", "tmdb_show", "tmdb_movie")
				imdbID := scrobbleStringIdentifier(req.Identifiers, "imdb_id", "imdb")
				if knownType, inferErr := s.db.InferVideoMediaTypeByIdentifiers(r.Context(), u.ID, tvdbID, tmdbID, imdbID); inferErr == nil && knownType != "" {
					mediaType = knownType
				} else if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
					if strings.EqualFold(strings.TrimSpace(req.VideoFormat), "movie") {
						mediaType = "movie"
					} else if req.Episode != nil || req.EpisodeNumber != nil || req.Season != nil || req.SeasonNumber != nil || req.Progress != nil {
						mediaType = "show"
					}
				}
			}
			if mediaType == "anime" || mediaType == "show" || mediaType == "movie" {
				needsTypeReview = false
				isExplicitVideo = true
			}
		}
	}
	switch mediaType {
	case "tv", "series", "episode":
		mediaType = "show"
	case "anime", "show", "movie", "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "unknown", "video":
	default:
		writeError(w, http.StatusBadRequest, "Unsupported media_type")
		return
	}
	isReading := mediaType == "manga" || mediaType == "manhwa" || mediaType == "manhua" || mediaType == "novel" || mediaType == "oneshot"
	if (mediaType == "anime" || mediaType == "show" || mediaType == "movie") && (req.WatchedAt != nil || req.ReadAt != nil) {
		writeError(w, http.StatusUnprocessableEntity, "Direct video timestamps are assigned by Dango")
		return
	}
	if !isReading && (mediaType == "anime" || mediaType == "show" || mediaType == "movie") {
		if err := validateVideoIdentifiers(req.Identifiers); err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
	}
	videoFormat := strings.ToLower(strings.TrimSpace(req.VideoFormat))
	if videoFormat != "" && videoFormat != "movie" && videoFormat != "series" {
		writeError(w, http.StatusUnprocessableEntity, "video_format must be movie or series")
		return
	}
	if videoFormat != "" && (isReading || needsTypeReview || mediaType == "movie" && videoFormat != "movie" || mediaType == "show" && videoFormat != "series") {
		writeError(w, http.StatusUnprocessableEntity, "video_format conflicts with media_type")
		return
	}
	if videoFormat == "" {
		if mediaType == "movie" {
			videoFormat = "movie"
		} else if mediaType == "show" {
			videoFormat = "series"
		}
	}
	occurrenceID := strings.TrimSpace(req.OccurrenceID)
	if len(occurrenceID) > 256 || strings.IndexFunc(occurrenceID, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		writeError(w, http.StatusBadRequest, "occurrence_id must be at most 256 characters without control characters")
		return
	}
	if occurrenceID != "" && (isReading || needsTypeReview) {
		writeError(w, http.StatusUnprocessableEntity, "occurrence_id is supported only for typed video playback")
		return
	}
	if readingEndpoint && !isReading && !needsTypeReview {
		s.Log("WARN", fmt.Sprintf("Reading webhook from %q rejected: unsupported reading media_type=%q title=%q", u.Username, mediaType, title))
		writeError(w, http.StatusBadRequest, "Reading endpoints require a manga, manhwa, manhua, novel, or oneshot media_type")
		return
	}

	season := 1
	if req.Season != nil && *req.Season >= 0 {
		season = *req.Season
	} else if req.SeasonNumber != nil && *req.SeasonNumber >= 0 {
		season = *req.SeasonNumber
	}
	if (req.Season != nil && *req.Season < 0) || (req.SeasonNumber != nil && *req.SeasonNumber < 0) {
		writeError(w, http.StatusBadRequest, "Season must be non-negative")
		return
	}
	if req.Season != nil && req.SeasonNumber != nil && *req.Season != *req.SeasonNumber {
		writeError(w, http.StatusUnprocessableEntity, "season and season_number conflict")
		return
	}
	for _, value := range []*float64{req.Chapter, req.Episode, req.EpisodeNumber, req.Progress} {
		if value != nil && (math.IsNaN(*value) || math.IsInf(*value, 0) || *value < 0 || *value >= math.Exp2(strconv.IntSize-1)) {
			writeError(w, http.StatusBadRequest, "Progress must be a non-negative number")
			return
		}
		if value != nil && (mediaType == "anime" || mediaType == "show" || mediaType == "movie") && math.Trunc(*value) != *value {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "Video episodes must be whole numbers", "reason": "unsupported_episode_coordinate"})
			return
		}
	}

	var progress float64
	var hasProgress bool
	if req.Chapter != nil && *req.Chapter >= 0 {
		progress, hasProgress = *req.Chapter, true
	} else if req.Episode != nil && *req.Episode >= 0 {
		progress, hasProgress = *req.Episode, true
	} else if req.EpisodeNumber != nil && *req.EpisodeNumber >= 0 {
		progress, hasProgress = *req.EpisodeNumber, true
	} else if req.Progress != nil && *req.Progress >= 0 {
		progress, hasProgress = *req.Progress, true
	}
	if !hasProgress {
		if isReading && req.Volume != nil && *req.Volume > 0 && req.ChapterScheme != "volume_local" {
			progress, hasProgress = 0, true
		} else {
			s.Log("WARN", fmt.Sprintf("Reading webhook from %q rejected: chapter progress is missing title=%q", u.Username, title))
			writeError(w, http.StatusBadRequest, "chapter, episode, episode_number, or progress is required")
			return
		}
	}
	if isReading || readingEvent {
		if math.Trunc(progress) != progress || (req.ChapterScheme != "" && req.ChapterScheme != "absolute" && !(isReading && req.ChapterScheme == "volume_local")) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "Reading trackers require a whole, absolute chapter number for this edition", "reason": "unsupported_chapter_coordinate", "chapter": progress, "chapter_scheme": req.ChapterScheme})
			return
		}
		if req.Volume != nil && *req.Volume < 0 {
			writeError(w, http.StatusBadRequest, "Volume must be non-negative")
			return
		}
	}
	var readAt *time.Time
	if isReading && req.ReadAt != nil && *req.ReadAt != "" {
		parsed, err := time.Parse(time.RFC3339Nano, *req.ReadAt)
		if err != nil || parsed.Year() < 1970 {
			writeError(w, http.StatusBadRequest, "read_at must be an RFC 3339 timestamp")
			return
		}
		readAt = &parsed
	}
	episode := int(progress)
	if videoFormat == "movie" && (season != 1 || episode != 1) {
		writeError(w, http.StatusUnprocessableEntity, "Movie playback requires season 1 and episode 1")
		return
	}
	if isExplicitVideo && videoFormat != "movie" && (episode < 0 || (episode == 0 && mediaType != "anime")) {
		writeError(w, http.StatusUnprocessableEntity, "Episode number must be at least 1 for series playback")
		return
	}
	if isExplicitVideo && (req.Chapter != nil || req.Volume != nil || req.ChapterScheme != "") {
		writeError(w, http.StatusUnprocessableEntity, "Reading fields chapter, volume, and chapter_scheme cannot be used for video media_type")
		return
	}
	if isReading && episode <= 0 && (req.Volume == nil || *req.Volume <= 0) {
		writeError(w, http.StatusBadRequest, "Reading progress requires chapter >= 1 or volume >= 1")
		return
	}
	if req.Year < 0 || req.Year > 9999 {
		writeError(w, http.StatusBadRequest, "year must be zero or a valid publication year")
		return
	}
	if needsTypeReview {
		s.Log("WARN", fmt.Sprintf("Scrobble rejected: user=%q title=%q missing or ambiguous media_type=%q delivery=%q", u.Username, title, mediaType, deliveryID))
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":  "Explicit media_type is required (anime, show, movie, manga, manhwa, manhua, novel, or oneshot)",
			"reason": "missing_media_type",
		})
		return
	}
	aniID := readingIdentifier(req.Identifiers, "anilist_id", "anilist", "al_id", "al")
	malID := readingIdentifier(req.Identifiers, "mal_id", "mal", "myanimelist")
	if isReading {
		for _, ns := range []struct {
			id   int
			keys []string
		}{{aniID, []string{"anilist_id", "anilist", "al_id", "al"}}, {malID, []string{"mal_id", "mal", "myanimelist"}}} {
			for _, key := range ns.keys {
				raw := req.Identifiers[key]
				if raw == nil || strings.TrimSpace(fmt.Sprint(raw)) == "" || fmt.Sprint(raw) == "0" {
					continue
				}
				if id := readingIdentifier(req.Identifiers, key); id == 0 || id != ns.id {
					writeError(w, http.StatusUnprocessableEntity, "Invalid or conflicting "+key+" catalog identifier")
					return
				}
			}
		}
		if aniID > 0 {
			req.Identifiers["anilist_id"] = strconv.Itoa(aniID)
		}
		if malID > 0 {
			req.Identifiers["mal_id"] = strconv.Itoa(malID)
		}
	}
	if !hasValidScrobbleIdentifier(req.Identifiers, isReading) {
		s.Log("WARN", fmt.Sprintf("Scrobble rejected: user=%q title=%q media_type=%q has no valid catalog identifier delivery=%q", u.Username, title, mediaType, deliveryID))
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":  "At least one valid catalog identifier is required in identifiers",
			"reason": "missing_identifiers",
		})
		return
	}
	volumeSource := "unknown"
	if req.Volume != nil && *req.Volume > 0 {
		volumeSource = "reader"
	}

	if !isReading && s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() && req.Identifiers != nil {
		animeIDs := map[string]any{}
		screenIDs := map[string]any{}
		for _, k := range []string{"anilist_id", "anilist", "al_id", "al", "mal_id", "mal", "myanimelist"} {
			if v, ok := req.Identifiers[k]; ok && videoIdentifierString(v) != "" {
				animeIDs[k] = v
			}
		}
		for _, k := range []string{"tvdb_id", "tvdb", "tmdb_id", "tmdb", "imdb_id", "imdb"} {
			if v, ok := req.Identifiers[k]; ok && videoIdentifierString(v) != "" {
				screenIDs[k] = v
			}
		}
		if len(animeIDs) > 0 && len(screenIDs) > 0 {
			mappedAnime := s.mappingsSvc.ResolveForTypeWithSeason(title, mediaType, season, animeIDs)
			mappedScreen := s.mappingsSvc.ResolveForTypeWithSeason(title, mediaType, season, screenIDs)
			if mappedAnime != nil && mappedScreen != nil &&
				((mappedAnime.AniListID > 0 && mappedScreen.AniListID > 0 && mappedAnime.AniListID != mappedScreen.AniListID) ||
					(mappedAnime.MALID > 0 && mappedScreen.MALID > 0 && mappedAnime.MALID != mappedScreen.MALID)) {
				s.Log("WARN", fmt.Sprintf("Scrobble mismatch: user=%q title=%q season=%d anime=(al:%d,mal:%d) conflicts with screen=(al:%d,mal:%d) delivery=%q",
					u.Username, title, season, mappedAnime.AniListID, mappedAnime.MALID, mappedScreen.AniListID, mappedScreen.MALID, deliveryID))
				writeJSON(w, http.StatusConflict, map[string]any{
					"error":  "Conflicting catalog identifiers: anime ID and screen ID point to different works",
					"reason": "identifier_mismatch",
				})
				return
			}
		}
	}

	// Cross-reference with community-mapping if loaded
	var mappedEntry *mappings.Entry
	if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
		if readingEndpoint || strings.TrimSpace(req.MediaType) != "" || strings.TrimSpace(req.Type) != "" {
			mappedEntry = s.mappingsSvc.ResolveForTypeWithSeason(title, mediaType, season, req.Identifiers)
		} else {
			mappedEntry = s.mappingsSvc.Resolve(title, req.Identifiers)
		}
		if isReading && mappedEntry != nil && (!model.ReadingFormatsCompatible(mediaType, mappedEntry.Type) ||
			aniID > 0 && mappedEntry.AniListID != aniID || malID > 0 && mappedEntry.MALID != malID ||
			mediaType == "novel" && aniID == 0 && malID == 0) {
			mappedEntry = nil
		}
	}
	unverifiedPair := isReading && aniID > 0 && malID > 0
	if unverifiedPair && mappedEntry != nil {
		err := s.db.ConfirmReadingIDPair(r.Context(), u.ID, mediaType, aniID, malID)
		if err == nil {
			unverifiedPair = false
		} else if errors.Is(err, database.ErrReadingLinkConflict) {
			mappedEntry = nil
		} else {
			writeError(w, http.StatusInternalServerError, "Failed to verify reading catalog link")
			return
		}
	}
	if mappedEntry != nil {
		// Auto-calculate volume from chapter boundaries if not explicitly provided
		if req.Volume == nil && req.ChapterScheme != "volume_local" {
			calcVol := mappings.CalculateVolume(mappedEntry, float64(episode))
			if calcVol > 0 {
				req.Volume = &calcVol
				volumeSource = "community_mapping"
			}
		}
		if mappedEntry.Type != "" && strings.TrimSpace(req.MediaType) == "" && strings.TrimSpace(req.Type) == "" {
			mappedType := strings.ToLower(strings.TrimSpace(mappedEntry.Type))
			if !readingEndpoint || mappedType == "manga" || mappedType == "manhwa" || mappedType == "manhua" || mappedType == "novel" || mappedType == "oneshot" {
				mediaType = mappedType
			}
		}
	}

	// Resolve media item ID (e.g. from identifiers map)
	mediaItemID := title
	if !isReading && req.Identifiers != nil {
		for _, identifier := range []struct {
			prefix string
			keys   []string
		}{
			{prefix: "anilist", keys: []string{"anilist_id", "anilist", "al_id", "al"}},
			{prefix: "mal", keys: []string{"mal_id", "mal", "myanimelist"}},
			{prefix: "tvdb", keys: []string{"tvdb_id", "tvdb"}},
			{prefix: "tmdb", keys: []string{"tmdb_id", "tmdb"}},
			{prefix: "imdb", keys: []string{"imdb_id", "imdb"}},
			{prefix: "anidb", keys: []string{"anidb_id", "anidb"}},
		} {
			for _, key := range identifier.keys {
				if id, ok := req.Identifiers[key]; ok && id != nil && videoIdentifierString(id) != "" {
					mediaItemID = identifier.prefix + ":" + videoIdentifierString(id)
					break
				}
			}
			if mediaItemID != title {
				break
			}
		}
	}
	if isReading {
		switch {
		case aniID > 0:
			mediaItemID = fmt.Sprintf("anilist:%d", aniID)
		case malID > 0:
			mediaItemID = fmt.Sprintf("mal:%d", malID)
		default:
			mediaItemID = title
			if _, err := strconv.Atoi(title); err == nil || strings.Contains(title, ":") {
				mediaItemID = "title:" + title
			}
		}
	}
	if req.ChapterScheme == "volume_local" {
		var absolute int
		var valid bool
		if !unverifiedPair && req.Volume != nil && (aniID > 0 || malID > 0) {
			absolute, valid = mappings.AbsoluteChapter(mappedEntry, *req.Volume, episode)
		}
		if !valid {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"reason": "unsupported_chapter_coordinate", "error": "No verified volume boundaries for this edition and chapter", "chapter": progress, "volume": req.Volume, "chapter_scheme": req.ChapterScheme})
			return
		}
		episode = absolute
	}
	if unverifiedPair {
		mediaItemID = fmt.Sprintf("reading-pair:%d:%d", aniID, malID)
	}
	if isReading && req.Volume != nil && *req.Volume == 0 {
		req.Volume = nil
	}
	sourceMediaItemID := mediaItemID
	if isReading {
		// A progress notification must not replace known catalog metadata with
		// a document's abbreviated or damaged title.
		if catalogTitle := s.readingCatalogTitle(r.Context(), u.ID, mediaItemID, mediaType); catalogTitle != "" {
			title = catalogTitle
		}
	}
	if strings.EqualFold(mediaType, "anime") && mappedEntry != nil && strings.TrimSpace(mappedEntry.TVDBID) != "" {
		// Anime dispatchers use the series-level TVDB ID as the mapping source;
		// the selected tracker ID belongs in TargetMediaID, not MediaItemID.
		sourceMediaItemID = "tvdb:" + strings.TrimSpace(mappedEntry.TVDBID)
	}

	// Only queue to trackers enabled for this Dango user and media type. A
	// caller-supplied list is a filter over the user's connections, never a way
	// to bypass their settings or enqueue jobs for unconfigured services.
	trackerAuths, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load tracker configuration")
		return
	}
	tokenHash := APITokenHashFromContext(r.Context())
	enabledTrackers, missingClientIDs, readingConnected, err := s.directActivityTrackers(r.Context(), u.ID, tokenHash, trackerAuths, mediaType)
	if err != nil {
		writeError(w, 500, "Could not read profile routing")
		return
	}
	enabled := make(map[string]string, len(enabledTrackers))
	for _, tracker := range enabledTrackers {
		key := strings.ToLower(strings.TrimSpace(tracker))
		if key == "mal" {
			key = "myanimelist"
		}
		enabled[key] = tracker
	}
	targetTrackers := make([]string, 0, len(enabled))
	if req.Trackers == nil {
		for _, tracker := range enabledTrackers {
			targetTrackers = append(targetTrackers, tracker)
		}
	} else {
		seen := make(map[string]struct{}, len(req.Trackers))
		var unavailable []string
		for _, requested := range req.Trackers {
			key := strings.ToLower(strings.TrimSpace(requested))
			if key == "mal" {
				key = "myanimelist"
			}
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			tracker, ok := enabled[key]
			if !ok {
				unavailable = append(unavailable, requested)
				continue
			}
			targetTrackers = append(targetTrackers, tracker)
		}
		if len(unavailable) > 0 {
			s.Log("WARN", fmt.Sprintf("Reading webhook received but not queued: user=%q title=%q unavailable_trackers=%v", u.Username, title, unavailable))
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":              "Requested trackers are not enabled for this user and media type",
				"unavailable":        unavailable,
				"enabled_trackers":   enabledTrackers,
				"missing_client_ids": missingClientIDs,
			})
			return
		}
	}
	if len(targetTrackers) == 0 {
		reason := "no enabled tracker supports this media type"
		message := "No enabled tracker supports this media type"
		if isReading {
			reason = "no connected manga tracker selected in Sync Routing"
			message = "No connected manga tracker is selected in Sync Routing"
		}
		s.Log("WARN", fmt.Sprintf("Reading webhook received but not queued: user=%q title=%q media_type=%s reason=%s", u.Username, title, mediaType, reason))
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":              message,
			"media_type":         mediaType,
			"missing_client_ids": missingClientIDs,
		})
		return
	}

	var excludedTrackers []string
	if isReading {
		targetSet := make(map[string]struct{}, len(targetTrackers))
		for _, t := range targetTrackers {
			key := strings.ToLower(strings.TrimSpace(t))
			if key == "mal" {
				key = "myanimelist"
			}
			targetSet[key] = struct{}{}
		}
		for _, conn := range readingConnected {
			key := strings.ToLower(strings.TrimSpace(conn))
			if key == "mal" {
				key = "myanimelist"
			}
			if _, ok := targetSet[key]; !ok {
				excludedTrackers = append(excludedTrackers, conn)
			}
		}
	}

	queuedCount := 0
	confirmedBoundary := false
	unchangedCount := 0
	trackerResults := make(map[string]string, len(targetTrackers))
	existingTasks := make(map[string]outbox.EnqueueOutcome)
	var queueFailures []string
	occurrenceConflict := false
	occurrenceTime := time.Now().UTC()
	occurrenceKey := ""
	if occurrenceID != "" {
		occurrenceKey = model.DirectVideoOccurrencePrefix + outbox.GenerateIdempotencyKey(u.ID, "occurrence", occurrenceID, 0, 0)
		previous, err := s.db.GetVideoOccurrenceReceivedAt(r.Context(), u.ID, occurrenceKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not load playback occurrence")
			return
		}
		if previous != nil {
			occurrenceTime = *previous
		}
	}
	syncRequestID := occurrenceKey
	enqueueCtx := ensureSyncRequestContext(r.Context(), syncRequestID)
	if isExplicitVideo && videoFormat != "movie" && mediaType == "anime" && episode == 0 {
		reviewCount := 0
		for _, trk := range targetTrackers {
			probe := &model.OutboxItem{
				ID:            uuid.NewString(),
				UserID:        u.ID,
				Tracker:       trk,
				MediaType:     mediaType,
				MediaItemID:   mediaItemID,
				SeriesTitle:   title,
				Year:          req.Year,
				SeasonNumber:  season,
				EpisodeNumber: 0,
				VideoFormat:   videoFormat,
			}
			if err := resolution.CreateEpisodeMappingReview(r.Context(), s.db, probe, trk); err != nil {
				s.Log("WARN", fmt.Sprintf("Failed to create episode-0 review: user=%q title=%q tracker=%s err=%v", u.Username, title, trk, err))
				continue
			}
			reviewCount++
		}
		s.Log("INFO", fmt.Sprintf("Scrobble episode 0 queued for review: user=%q title=%q media_item_id=%q season=%d reviews=%d", u.Username, title, mediaItemID, season, reviewCount))
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":  "review_required",
			"reason":  "episode_zero_requires_review",
			"queued":  reviewCount,
			"title":   title,
			"season":  season,
			"episode": 0,
		})
		return
	}
	for _, trk := range targetTrackers {
		targetID := mediaItemID
		mappedTargetID := false
		if mappedEntry != nil {
			if trk == "anilist" && mappedEntry.AniListID > 0 {
				targetID = fmt.Sprintf("anilist:%d", mappedEntry.AniListID)
				mappedTargetID = true
			} else if (trk == "myanimelist" || trk == "mal") && mappedEntry.MALID > 0 {
				targetID = fmt.Sprintf("mal:%d", mappedEntry.MALID)
				mappedTargetID = true
			}
		}
		outboxMediaItemID := targetID
		outboxTargetMediaID := ""
		if strings.EqualFold(mediaType, "anime") {
			outboxMediaItemID = sourceMediaItemID
			if mappedTargetID {
				outboxTargetMediaID = targetID
			} else if strings.HasPrefix(strings.ToLower(mediaItemID), trackerIDPrefix(trk)+":") {
				outboxTargetMediaID = mediaItemID
			}
		}
		if mediaType == "anime" && videoFormat == "movie" && trk == "trakt" {
			for _, key := range []string{"tmdb_id", "tmdb", "imdb_id", "imdb"} {
				if raw := req.Identifiers[key]; raw != nil && videoIdentifierString(raw) != "" {
					prefix := "tmdb"
					if strings.HasPrefix(key, "imdb") {
						prefix = "imdb"
					}
					outboxMediaItemID = prefix + ":" + videoIdentifierString(raw)
					break
				}
			}
		}

		keyMediaType := mediaType
		if mediaType == "anime" && videoFormat == "movie" {
			keyMediaType = "anime:movie"
		}
		idempotencyKey := model.DirectVideoKeyPrefix + outbox.GenerateIdempotencyKey(u.ID, keyMediaType, sourceMediaItemID, season, episode)
		if occurrenceID != "" {
			idempotencyKey = occurrenceKey
		}
		item := &model.OutboxItem{
			ID:                   uuid.NewString(),
			IdempotencyKey:       idempotencyKey,
			UserID:               u.ID,
			Tracker:              trk,
			MediaType:            mediaType,
			VideoFormat:          videoFormat,
			OccurrenceWorkID:     sourceMediaItemID,
			OccurrenceReceivedAt: occurrenceTime,
			MediaItemID:          outboxMediaItemID,
			TargetMediaID:        outboxTargetMediaID,
			SeriesTitle:          title,
			Year:                 req.Year,
			SeasonNumber:         season,
			EpisodeNumber:        episode,
			VolumeNumber:         req.Volume,
			Status:               "pending",
			MaxRetries:           5,
		}
		if isReading {
			scheme := req.ChapterScheme
			if scheme == "" {
				scheme = "absolute"
			}
			item.ReadingInput = &model.ReadingInput{Source: sourceMediaItemID, Chapter: int(progress), Scheme: scheme, Volume: req.Volume, VolumeSource: volumeSource, ReadAt: readAt}
			if err := s.outboxRepo.PrepareReadingSnapshot(r.Context(), item); err != nil {
				queueFailures = append(queueFailures, trk+": "+err.Error())
				continue
			}
		}
		if isReading && !strings.HasPrefix(item.IdempotencyKey, "reading-v2:initial:") {
			confirmedBoundary = true
		}
		if occurrenceID != "" {
			if err := s.db.SavePlaybackObservation(r.Context(), item.ID, &model.PlaybackObservation{SourceKey: idempotencyKey, WatchedAt: &occurrenceTime}); err != nil {
				queueFailures = append(queueFailures, trk+": "+err.Error())
				continue
			}
		}
		if result, err := s.enqueueIntakeItemDetailed(enqueueCtx, item); err == nil {
			trackerResults[trk] = result.State
			if result.Queued {
				if tokenHash != "" {
					_ = s.db.SaveScrobbleTokenEvent(r.Context(), item.ID, tokenHash)
				}
				queuedCount++
			} else {
				unchangedCount++
				existingTasks[trk] = result
				s.Log("INFO", fmt.Sprintf("Scrobble webhook unchanged: user=%q tracker=%s title=%q media_type=%s progress=%d source=%s reason=%s existing_event=%s existing_progress=%d", u.Username, trk, title, mediaType, episode, item.MediaItemID, result.State, result.EventID, result.Progress))
			}
		} else {
			if errors.Is(err, outbox.ErrOccurrenceConflict) {
				occurrenceConflict = true
			}
			queueFailures = append(queueFailures, trk+": "+err.Error())
		}
	}
	if queuedCount == 0 && unchangedCount == 0 {
		if occurrenceConflict {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "occurrence_id was already used for different playback", "reason": "occurrence_conflict"})
			return
		}
		s.Log("ERROR", fmt.Sprintf("Scrobble webhook could not be queued: user=%q title=%q progress=%d errors=%v", u.Username, title, episode, queueFailures))
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":        "Could not queue the scrobble for any tracker",
			"queue_errors": queueFailures,
		})
		return
	}

	// Note: Local library_entries rows are updated only after >= 1 tracker confirms the sync.
	_ = unverifiedPair
	_ = confirmedBoundary

	for _, qf := range queueFailures {
		parts := strings.SplitN(qf, ": ", 2)
		if len(parts) == 2 {
			trackerResults[parts[0]] = "error: " + parts[1]
		}
	}

	resp := map[string]any{
		"status":            "queued",
		"series":            title,
		"episode":           episode,
		"media_type":        mediaType,
		"volume":            req.Volume,
		"queued_tasks":      queuedCount,
		"unchanged_tasks":   unchangedCount,
		"existing_tasks":    existingTasks,
		"eligible_trackers": enabledTrackers,
		"selected_trackers": targetTrackers,
		"tracker_results":   trackerResults,
	}
	if isReading {
		resp["volume_source"] = volumeSource
		resp["source_chapter"] = progress
		if req.ChapterScheme != "" {
			resp["chapter_scheme"] = req.ChapterScheme
		}
	}
	if queuedCount == 0 {
		resp["status"] = "unchanged"
	}
	if len(excludedTrackers) > 0 {
		resp["excluded_trackers"] = excludedTrackers
	}
	if len(queueFailures) > 0 {
		resp["status"] = "partial"
		resp["queue_errors"] = queueFailures
	}
	s.Log("INFO", fmt.Sprintf("Scrobble webhook accepted: user=%q title=%q media_type=%s progress=%d queued_trackers=%d unchanged_trackers=%d delivery=%q", u.Username, title, mediaType, episode, queuedCount, unchangedCount, deliveryID))
	if isReading {
		volume := "unknown"
		if req.Volume != nil {
			volume = strconv.Itoa(*req.Volume)
		}
		s.Log("INFO", fmt.Sprintf("Reading webhook dispatch plan: user=%q title=%q chapter=%d volume=%s volume_source=%s mapped=%t eligible=%v selected=%v excluded=%v delivery=%q",
			u.Username, title, episode, volume, volumeSource, mappedEntry != nil, enabledTrackers, targetTrackers, excludedTrackers, deliveryID))
	}
	if mappedEntry != nil {
		resp["mapped"] = true
		resp["resolved_ids"] = map[string]any{
			"anilist_id": mappedEntry.AniListID,
			"mal_id":     mappedEntry.MALID,
		}
	}

	writeJSON(w, http.StatusAccepted, resp)
}

func videoIdentifierString(raw any) string {
	if value, ok := raw.(float64); ok {
		if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 || math.Trunc(value) != value {
			return ""
		}
		return strconv.FormatFloat(value, 'f', 0, 64)
	}
	value := strings.TrimSpace(fmt.Sprint(raw))
	if value == "0" {
		return ""
	}
	return value
}

func validateVideoIdentifiers(identifiers map[string]any) error {
	for _, group := range []struct {
		name string
		keys []string
		imdb bool
	}{
		{"anilist", []string{"anilist_id", "anilist", "al_id", "al"}, false},
		{"mal", []string{"mal_id", "mal", "myanimelist"}, false},
		{"tvdb", []string{"tvdb_id", "tvdb"}, false},
		{"tmdb", []string{"tmdb_id", "tmdb"}, false},
		{"imdb", []string{"imdb_id", "imdb"}, true},
		{"anidb", []string{"anidb_id", "anidb"}, false},
	} {
		seen := ""
		for _, key := range group.keys {
			raw, present := identifiers[key]
			if !present || raw == nil {
				continue
			}
			if value := strings.TrimSpace(fmt.Sprint(raw)); value == "" || value == "0" {
				continue
			}
			value := videoIdentifierString(raw)
			if group.imdb {
				value = strings.ToLower(value)
				if !strings.HasPrefix(value, "tt") {
					return fmt.Errorf("invalid %s catalog identifier", key)
				}
				if number, err := strconv.ParseUint(strings.TrimPrefix(value, "tt"), 10, 64); err != nil || number == 0 {
					return fmt.Errorf("invalid %s catalog identifier", key)
				}
			} else {
				n, err := strconv.ParseUint(value, 10, 64)
				if err != nil || n == 0 {
					return fmt.Errorf("invalid %s catalog identifier", key)
				}
				value = strconv.FormatUint(n, 10)
			}
			if seen != "" && seen != value {
				return fmt.Errorf("conflicting %s catalog identifiers", group.name)
			}
			seen = value
			identifiers[key] = value
		}
	}
	return nil
}

func hasValidScrobbleIdentifier(identifiers map[string]any, isReading bool) bool {
	if len(identifiers) == 0 {
		return false
	}
	if isReading {
		return readingIdentifier(identifiers, "anilist_id", "anilist", "al_id", "al") > 0 ||
			readingIdentifier(identifiers, "mal_id", "mal", "myanimelist") > 0
	}
	for _, key := range []string{
		"anilist_id", "anilist", "al_id", "al",
		"mal_id", "mal", "myanimelist",
		"tvdb_id", "tvdb",
		"tmdb_id", "tmdb",
		"imdb_id", "imdb",
		"anidb_id", "anidb",
	} {
		if raw, ok := identifiers[key]; ok && raw != nil && videoIdentifierString(raw) != "" {
			return true
		}
	}
	return false
}

func readingIdentifier(ids map[string]any, keys ...string) int {
	for _, key := range keys {
		if raw, ok := ids[key]; ok && raw != nil {
			value := strings.TrimSpace(fmt.Sprint(raw))
			if n, ok := raw.(float64); ok {
				value = strconv.FormatFloat(n, 'f', -1, 64)
			}
			id, err := strconv.Atoi(value)
			if err == nil && id > 0 {
				return id
			}
		}
	}
	return 0
}

func scrobbleStringIdentifier(ids map[string]any, keys ...string) string {
	for _, key := range keys {
		if raw, ok := ids[key]; ok && raw != nil {
			if value := videoIdentifierString(raw); value != "" {
				return value
			}
		}
	}
	return ""
}

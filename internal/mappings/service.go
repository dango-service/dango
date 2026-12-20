package mappings

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultCommunityMappingURL and dataset constants.
const (
	DefaultAnimeMappingURL     = "https://github.com/anibridge/anibridge-mappings/releases/download/v3/mappings.min.json"
	DefaultMangaMappingURL     = "https://github.com/dango-service/community-mapping/releases/latest/download/mapping.lean.json"
	DefaultCommunityMappingURL = DefaultAnimeMappingURL
	MaxDatasetBytes            = 50 * 1024 * 1024 // 50 MB bounded limit
	legacyAnimeMappingURL      = "https://raw.githubusercontent.com/anibridge/anibridge-mappings/main/mappings.json"
	legacyMangaMappingURL      = "https://github.com/dango-service/community-mapping/releases/download/v1.0.0/mapping.lean.json"
	legacyMangaDatasetSHA256   = "32dae74771bda14ba8e4de47fe155e685f8aef1cdf13708792143c4687167658"
)

// NormalizeSourceURL upgrades former defaults while preserving custom dataset URLs.
func NormalizeSourceURL(datasetType, sourceURL string) string {
	cleanURL := strings.TrimSpace(sourceURL)
	if strings.EqualFold(strings.TrimSpace(datasetType), "anime") && strings.EqualFold(cleanURL, legacyAnimeMappingURL) {
		return DefaultAnimeMappingURL
	}
	if strings.EqualFold(strings.TrimSpace(datasetType), "manga") && cleanURL == legacyMangaMappingURL {
		return DefaultMangaMappingURL
	}
	return cleanURL
}

// TargetMapping represents an external tracker mapping with episode remapping rules.
type TargetMapping struct {
	Tracker  string         `json:"tracker"`
	ID       string         `json:"id"`
	EpMap    map[int]int    `json:"ep_map,omitempty"`
	EpRanges []EpisodeRange `json:"ep_ranges,omitempty"`
}

// EpisodeRange represents a source-to-destination episode range. A zero end
// means that the range is open-ended, as in AniBridge's "1-" notation.
// Ratio supports AniBridge split/merge syntax: >1 means Ratio source episodes per
// 1 target episode ("1-50 -> 1-25|2"), <0 means 1 source episode spans -Ratio
// target episodes ("1-3 -> 1-12|-4").
type EpisodeRange struct {
	SourceStart int `json:"source_start"`
	SourceEnd   int `json:"source_end,omitempty"`
	TargetStart int `json:"target_start"`
	TargetEnd   int `json:"target_end,omitempty"`
	Ratio       int `json:"ratio,omitempty"`
}

func (t TargetMapping) hasEpisodeMap() bool {
	return len(t.EpMap) > 0 || len(t.EpRanges) > 0
}

func (t TargetMapping) mapEpisode(episode int) (int, bool) {
	if mappedEpisode, ok := t.EpMap[episode]; ok {
		return mappedEpisode, mappedEpisode > 0
	}
	for _, episodeRange := range t.EpRanges {
		if episode < episodeRange.SourceStart || (episodeRange.SourceEnd > 0 && episode > episodeRange.SourceEnd) {
			continue
		}
		offset := episode - episodeRange.SourceStart
		var targetEpisode int
		switch {
		case episodeRange.Ratio > 1:
			targetEpisode = episodeRange.TargetStart + offset/episodeRange.Ratio
		case episodeRange.Ratio < 0:
			span := -episodeRange.Ratio
			targetEpisode = episodeRange.TargetStart + (offset+1)*span - 1
			if episodeRange.TargetEnd > 0 && targetEpisode > episodeRange.TargetEnd {
				// Partial tail block cannot exceed the finite destination bound unless this is the final source step.
				prevStart := episodeRange.TargetStart + offset*span
				if prevStart > episodeRange.TargetEnd {
					continue
				}
				targetEpisode = episodeRange.TargetEnd
			}
			return targetEpisode, targetEpisode > 0
		default:
			targetEpisode = episodeRange.TargetStart + offset
		}
		if episodeRange.TargetEnd > 0 && targetEpisode > episodeRange.TargetEnd {
			continue
		}
		return targetEpisode, targetEpisode > 0
	}
	return episode, false
}

// Entry represents a cross-referenced media mapping record.
type Entry struct {
	Title     string          `json:"title,omitempty"`
	Type      string          `json:"type,omitempty"` // 'manga', 'manhwa', 'manhua', 'novel', 'oneshot', 'anime'
	AniListID int             `json:"anilist_id,omitempty"`
	MALID     int             `json:"mal_id,omitempty"`
	AniDBID   string          `json:"anidb_id,omitempty"`
	IMDbID    string          `json:"imdb_id,omitempty"`
	TVDBID    string          `json:"tvdb_id,omitempty"`
	TMDBID    string          `json:"tmdb_id,omitempty"`
	Season    int             `json:"season,omitempty"`
	Volumes   map[string]int  `json:"volumes,omitempty"` // volume number ("1", "2") -> ending chapter
	Synonyms  []string        `json:"synonyms,omitempty"`
	Targets   []TargetMapping `json:"targets,omitempty"`
}

// FindTarget locates the external tracker ID and remapped episode for this entry.
func (e *Entry) FindTarget(tracker string, ep int) (string, int, bool) {
	if e == nil {
		return "", ep, false
	}
	trk := strings.ToLower(tracker)
	switch trk {
	case "myanimelist":
		trk = "mal"
	}

	// A tracker mapping with an episode map constrains which source episodes
	// belong to that target. Do not fall back to the same episode number when
	// it is outside the declared range (for example TVDB Specials S00E20).
	hasEpisodeConstraint := false
	identityID := ""
	for _, t := range e.Targets {
		if !strings.EqualFold(t.Tracker, trk) {
			continue
		}
		if !t.hasEpisodeMap() {
			if identityID == "" {
				identityID = t.ID
			}
			continue
		}
		hasEpisodeConstraint = true
		if mappedEp, exists := t.mapEpisode(ep); exists {
			return t.ID, mappedEp, true
		}
	}
	if hasEpisodeConstraint || e.HasAnyEpisodeMap() {
		return "", ep, false
	}
	if identityID != "" {
		return identityID, ep, true
	}

	// 3. Fallback to basic Entry fields
	switch trk {
	case "mal":
		if e.MALID > 0 {
			return strconv.Itoa(e.MALID), ep, true
		}
	case "anilist":
		if e.AniListID > 0 {
			return strconv.Itoa(e.AniListID), ep, true
		}
	}

	return "", ep, false
}

// TargetEpisodeCount returns the largest finite destination episode declared
// for a tracker and target ID. A zero result means the mapping has no finite
// endpoint and must not be used as a completion threshold.
func (e *Entry) TargetEpisodeCount(tracker, targetID string) int {
	if e == nil {
		return 0
	}
	tracker = strings.ToLower(strings.TrimSpace(tracker))
	if tracker == "myanimelist" {
		tracker = "mal"
	}
	targetID = strings.TrimSpace(targetID)

	maxEpisode := 0
	for _, target := range e.Targets {
		if !strings.EqualFold(target.Tracker, tracker) || (targetID != "" && target.ID != targetID) {
			continue
		}
		for _, episode := range target.EpMap {
			if episode > maxEpisode {
				maxEpisode = episode
			}
		}
		for _, episodeRange := range target.EpRanges {
			if episodeRange.TargetEnd > maxEpisode {
				maxEpisode = episodeRange.TargetEnd
			}
		}
	}
	return maxEpisode
}

// HasMappedEpisode reports whether any tracker mapping explicitly covers the
// source episode. It is useful for detecting a mislabeled Plex season when the
// same TVDB episode is explicitly listed under Season 0.
func (e *Entry) HasMappedEpisode(ep int) bool {
	if e == nil {
		return false
	}
	for _, target := range e.Targets {
		if _, ok := target.mapEpisode(ep); ok {
			return true
		}
	}
	return false
}

// FindConsistentMappedEpisode returns the destination episode declared for a
// source episode when every target that has episode constraints agrees. This
// lets a tracker without its own ID in the community mapping still use a safe
// episode remap before resolving that tracker's media ID by title.
func (e *Entry) FindConsistentMappedEpisode(ep int) (int, bool) {
	if e == nil {
		return ep, false
	}

	var mappedEpisode int
	foundMapping := false
	for _, target := range e.Targets {
		if !target.hasEpisodeMap() {
			continue
		}
		candidate, ok := target.mapEpisode(ep)
		if !ok {
			// A constrained target that does not cover this source episode is
			// evidence that the cross-tracker episode number is ambiguous.
			return ep, false
		}
		if foundMapping && candidate != mappedEpisode {
			return ep, false
		}
		mappedEpisode = candidate
		foundMapping = true
	}
	return mappedEpisode, foundMapping
}

// HasEpisodeMap reports whether a tracker has explicit source-to-target
// episode ranges. A false result means an identity mapping may still be valid.
func (e *Entry) HasEpisodeMap(tracker string) bool {
	if e == nil {
		return false
	}
	tracker = strings.ToLower(strings.TrimSpace(tracker))
	if tracker == "myanimelist" {
		tracker = "mal"
	}
	for _, target := range e.Targets {
		if strings.EqualFold(target.Tracker, tracker) && target.hasEpisodeMap() {
			return true
		}
	}
	return false
}

// HasAnyEpisodeMap reports whether an entry constrains source episode numbers
// for at least one destination tracker.
func (e *Entry) HasAnyEpisodeMap() bool {
	if e == nil {
		return false
	}
	for _, target := range e.Targets {
		if target.hasEpisodeMap() {
			return true
		}
	}
	return false
}

// ResolveEpisodeMapping applies source-season mappings, including season moves
// such as a TVDB Season 32 episode mapped into a flat MAL episode sequence. It
// reports needsReview when the catalog marks the episode special or outside
// the mapped source range but has no exact destination episode for this tracker.
func (s *Service) ResolveEpisodeMapping(tvdbID, tracker string, season, episode int) (entry *Entry, targetID string, targetSeason, targetEpisode int, needsReview bool) {
	return s.ResolveEpisodeMappingByProvider("tvdb", tvdbID, tracker, season, episode)
}

// ResolveEpisodeMappingByProvider applies the same safe episode rules using
// any source identifier indexed from the community graph (TVDB, TMDB, AniDB,
// or IMDb). TVDB remains the preferred source when a caller has more than one.
func (s *Service) ResolveEpisodeMappingByProvider(provider, sourceID, tracker string, season, episode int) (entry *Entry, targetID string, targetSeason, targetEpisode int, needsReview bool) {
	targetSeason, targetEpisode = season, episode
	if s == nil || !s.isLoaded.Load() || strings.TrimSpace(sourceID) == "" {
		return nil, "", targetSeason, targetEpisode, season == 0
	}

	find := func(seasonNumber int) *Entry {
		switch strings.ToLower(strings.TrimSpace(provider)) {
		case "tvdb":
			return s.FindByTVDB(sourceID, seasonNumber)
		case "tmdb":
			return s.FindByTMDB(sourceID, seasonNumber)
		case "anidb":
			return s.FindByAniDB(sourceID, seasonNumber)
		case "imdb":
			return s.FindByIMDb(sourceID)
		default:
			return nil
		}
	}
	main := find(season)
	special := find(0)
	if season == 0 {
		if main != nil {
			if id, mappedEpisode, ok := main.FindTargetEpisode(tracker, episode); ok {
				return main, id, 0, mappedEpisode, false
			}
			if mappedEpisode, ok := main.FindConsistentMappedEpisode(episode); ok {
				return main, "", 0, mappedEpisode, false
			}
		}
		return main, "", 0, episode, true
	}

	// A season-specific AniBridge record is authoritative for this episode.
	// Check Season 0 only for Season 1 before using a target ID from the
	// regular-season record: some Season 1 catalogs pack specials as S01E20,
	// whereas out-of-range episodes in Season > 1 must require review instead
	// of hijacking a Season 0 movie or OVA recap.
	if season == 1 && special != nil && special.HasMappedEpisode(episode) && (main == nil || !main.HasMappedEpisode(episode)) {
		if id, mappedEpisode, ok := special.FindTargetEpisode(tracker, episode); ok {
			return special, id, 0, mappedEpisode, false
		}
		if mappedEpisode, ok := special.FindConsistentMappedEpisode(episode); ok {
			return special, "", 0, mappedEpisode, false
		}
		return special, "", 0, episode, true
	}

	if main != nil {
		if id, mappedEpisode, ok := main.FindTarget(tracker, episode); ok {
			return main, id, season, mappedEpisode, false
		}
	}

	if main != nil && main.HasAnyEpisodeMap() {
		if !main.HasMappedEpisode(episode) {
			return main, "", season, episode, true
		}
		if mappedEpisode, ok := main.FindConsistentMappedEpisode(episode); ok {
			return main, "", season, mappedEpisode, false
		}
		// Different tracker mappings disagree (or not all cover the source
		// episode), so do not guess the destination episode.
		return main, "", season, episode, true
	}
	if main != nil && main.HasEpisodeMap(tracker) {
		return main, "", season, episode, true
	}
	return main, "", season, episode, false
}

// FindTargetEpisode only returns an episode mapping explicitly declared by the
// source catalog. This is required for specials because their numbering cannot
// safely be treated as the main anime's flat progress number.
func (e *Entry) FindTargetEpisode(tracker string, ep int) (string, int, bool) {
	if e == nil {
		return "", ep, false
	}
	trk := strings.ToLower(strings.TrimSpace(tracker))
	if trk == "myanimelist" {
		trk = "mal"
	}
	for _, target := range e.Targets {
		if !strings.EqualFold(target.Tracker, trk) || !target.hasEpisodeMap() {
			continue
		}
		if mappedEpisode, ok := target.mapEpisode(ep); ok {
			return target.ID, mappedEpisode, true
		}
	}
	return "", ep, false
}

// MediaFamily separates anime, comics ("reading") and novels in mapping lookups.
// Returns "" for unrecognized or empty types.
func MediaFamily(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "novel":
		return "novel"
	case "manga", "manhwa", "manhua", "oneshot", "reading", "chapter":
		return "reading"
	case "anime":
		return "anime"
	default:
		return ""
	}
}

// Service manages optional community mapping cache and SQLite-backed indexed lookups.
type Service struct {
	dataDir    string
	httpClient *http.Client
	mu         sync.RWMutex
	db         *sql.DB
	cache      *entryCache
	isLoaded   atomic.Bool
	isSyncing  atomic.Bool
	entryCount atomic.Int64
}

// NewService creates a new mappings service.
func NewService(dataDir string, client *http.Client) *Service {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	if dataDir == "" {
		dataDir = "./data"
	}
	s := &Service{
		dataDir:    dataDir,
		httpClient: client,
		cache:      newEntryCache(),
	}
	_ = s.LoadFromDisk()
	return s
}

// Close releases the underlying SQLite mapping database handle.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache != nil {
		s.cache.clear()
	}
	if s.db != nil {
		err := s.db.Close()
		s.db = nil
		return err
	}
	return nil
}

// SetHTTPClient overrides the HTTP client (primarily for deterministic unit testing).
func (s *Service) SetHTTPClient(client *http.Client) {
	if client != nil {
		s.httpClient = client
	}
}

// IsLoaded returns true if an indexed dataset is currently loaded in memory.
func (s *Service) IsLoaded() bool {
	return s.isLoaded.Load()
}

// Count returns the number of active indexed mapping entries.
func (s *Service) Count() int64 {
	return s.entryCount.Load()
}

// IsSyncing returns whether a download/rebuild is currently in progress.
func (s *Service) IsSyncing() bool {
	return s.isSyncing.Load()
}

func (s *Service) localFilePathFor(datasetType string) string {
	switch strings.ToLower(strings.TrimSpace(datasetType)) {
	case "anime":
		return filepath.Join(s.dataDir, "mappings", "anime_mapping.json")
	case "manga", "reading", "comics":
		return filepath.Join(s.dataDir, "mappings", "manga_mapping.json")
	default:
		return filepath.Join(s.dataDir, "mappings", "community_mapping.json")
	}
}

func (s *Service) localFilePath() string {
	return s.localFilePathFor("")
}

// LoadFromDisk checks if previously downloaded datasets exist and opens (or rebuilds)
// the indexed mappings.db SQLite file only when missing or when source SHA-256 changed.
func (s *Service) LoadFromDisk() error {
	candidates := []datasetCandidate{
		{path: filepath.Join(s.dataDir, "mappings", "mappings.min.json"), defaultType: "anime"},
		{path: filepath.Join(s.dataDir, "mappings", "mappings_anime.json"), defaultType: "anime"},
		{path: s.localFilePathFor(""), defaultType: ""},
		{path: s.localFilePathFor("manga"), defaultType: "manga"},
		{path: s.localFilePathFor("anime"), defaultType: "anime"},
	}

	fingerprint, present, err := computeCandidatesFingerprint(candidates)
	if err != nil {
		return err
	}
	if present == 0 {
		return os.ErrNotExist
	}

	dbPath := s.sqlitePath()
	count, valid := readSQLiteMeta(dbPath, fingerprint)
	if !valid {
		count, err = s.buildSQLiteIndex(candidates, fingerprint)
		if err != nil {
			return err
		}
	}

	db, err := openMappingsDB(dbPath, true)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.db != nil {
		_ = s.db.Close()
	}
	s.db = db
	if s.cache == nil {
		s.cache = newEntryCache()
	} else {
		s.cache.clear()
	}
	s.entryCount.Store(count)
	s.isLoaded.Store(count > 0)
	s.mu.Unlock()

	return nil
}

// EnsureReadingDataset installs a missing reading cache and replaces the old official
// v1.0.0 asset when the instance follows the default release. Later updates use the schedule.
func (s *Service) EnsureReadingDataset(ctx context.Context, sourceURL string) error {
	path := s.localFilePathFor("manga")
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return s.Rebuild(ctx, sourceURL, "manga")
	}
	if err != nil {
		return err
	}
	if sourceURL != DefaultMangaMappingURL {
		return file.Close()
	}
	hash := sha256.New()
	_, err = io.Copy(hash, io.LimitReader(file, MaxDatasetBytes+1))
	_ = file.Close()
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) == legacyMangaDatasetSHA256 {
		return s.Rebuild(ctx, sourceURL, "manga")
	}
	return nil
}

// Rebuild downloads the dataset from upstream sourceURL and rebuilds the local index.
// Optional datasetType can specify "anime" or "manga".
func (s *Service) Rebuild(ctx context.Context, sourceURL string, datasetType ...string) error {
	if s.isSyncing.Swap(true) {
		return fmt.Errorf("mappings rebuild already in progress")
	}
	defer s.isSyncing.Store(false)

	cleanURL := strings.TrimSpace(sourceURL)
	if cleanURL == "" {
		return errors.New("mappings: no source URL specified; community mapping dataset download is disabled")
	}

	dtype := ""
	if len(datasetType) > 0 {
		dtype = datasetType[0]
	}
	if dtype == "" {
		if strings.Contains(strings.ToLower(cleanURL), "anibridge") || strings.Contains(strings.ToLower(cleanURL), "anime") {
			dtype = "anime"
		} else {
			dtype = "manga"
		}
	}
	cleanURL = NormalizeSourceURL(dtype, cleanURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cleanURL, nil)
	if err != nil {
		return fmt.Errorf("create mappings request: %w", err)
	}
	req.Header.Set("User-Agent", "Dango-Daemon/1.0 (Community-Mapping Client)")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("download mappings: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("upstream responded with HTTP %d", resp.StatusCode)
	}

	mappingsDir := filepath.Join(s.dataDir, "mappings")
	if err := os.MkdirAll(mappingsDir, 0755); err != nil {
		return fmt.Errorf("create mappings dir: %w", err)
	}

	targetPath := s.localFilePathFor(dtype)
	tmpFile := targetPath + ".tmp"
	out, err := os.Create(tmpFile)
	if err != nil {
		return fmt.Errorf("create temp mapping file: %w", err)
	}

	// Stream bounded download to temp file
	limitReader := io.LimitReader(resp.Body, MaxDatasetBytes)
	if _, err := io.Copy(out, limitReader); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpFile)
		return fmt.Errorf("write temp mapping file: %w", err)
	}
	_ = out.Close()

	// Atomically move into place
	if err := os.Rename(tmpFile, targetPath); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("rename mapping file: %w", err)
	}

	// Index newly downloaded dataset
	return s.LoadFromDisk()
}

type rawItem struct {
	Title     string          `json:"title"`
	Type      string          `json:"type"`
	AniListID json.RawMessage `json:"anilist_id"`
	MALID     json.RawMessage `json:"mal_id"`
	TVDBID    json.RawMessage `json:"tvdb_id"`
	TMDBID    json.RawMessage `json:"tmdb_id"`
	AniDBID   json.RawMessage `json:"anidb_id"`
	IMDbID    json.RawMessage `json:"imdb_id"`
	Volumes   json.RawMessage `json:"volumes"`
	Synonyms  []string        `json:"synonyms"`

	// Legacy anibridge format compatibility
	AniList json.RawMessage `json:"anilist"`
	MAL     json.RawMessage `json:"mal"`
	TheTVDB json.RawMessage `json:"thetvdb"`
}

func parseRawInt(raw json.RawMessage) int {
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	s := strings.Trim(string(raw), "\"")
	val, err := strconv.Atoi(s)
	if err == nil {
		return val
	}
	return 0
}

func parseRawString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	return strings.Trim(string(raw), "\"")
}

func parseRawVolumes(raw json.RawMessage) map[string]int {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var m map[string]int
	if err := json.Unmarshal(raw, &m); err == nil && len(m) > 0 {
		return m
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil || len(rawMap) == 0 {
		return nil
	}
	parsed := make(map[string]int, len(rawMap))
	for k, v := range rawMap {
		if n := parseRawInt(v); n > 0 {
			parsed[k] = n
		}
	}
	if len(parsed) == 0 {
		return nil
	}
	return parsed
}

func parseRange(s string) (start, end int, err error) {
	if strings.Contains(s, "-") {
		parts := strings.Split(s, "-")
		if len(parts) >= 2 {
			start, err1 := strconv.Atoi(parts[0])
			end, err2 := strconv.Atoi(parts[1])
			if err1 == nil && err2 == nil {
				return start, end, nil
			}
		}
		return 0, 0, fmt.Errorf("invalid range: %s", s)
	}
	val, err := strconv.Atoi(s)
	if err != nil {
		return 0, 0, err
	}
	return val, val, nil
}

func parseOpenRange(s string) (start, end int, openEnded bool, err error) {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "-") {
		startText := strings.TrimSpace(strings.TrimSuffix(s, "-"))
		start, parseErr := strconv.Atoi(startText)
		if parseErr != nil || start <= 0 {
			return 0, 0, false, fmt.Errorf("invalid range: %s", s)
		}
		return start, 0, true, nil
	}
	start, end, err = parseRange(s)
	return start, end, false, err
}

func expandEpisodeSegments(expr string) ([]int, bool) {
	const maxExpanded = 512
	segments := strings.Split(expr, ",")
	if len(segments) == 0 {
		return nil, false
	}
	out := make([]int, 0, len(segments))
	for _, seg := range segments {
		start, end, err := parseRange(strings.TrimSpace(seg))
		if err != nil || start <= 0 || end < start || end-start+1 > maxExpanded || len(out)+(end-start+1) > maxExpanded {
			return nil, false
		}
		for n := start; n <= end; n++ {
			out = append(out, n)
		}
	}
	return out, len(out) > 0
}

func splitRangeAndRatio(raw string) (expr string, ratio int, hasRatio bool, err error) {
	raw = strings.TrimSpace(raw)
	base, ratioStr, hasPipe := strings.Cut(raw, "|")
	if !hasPipe {
		return raw, 0, false, nil
	}
	r, err := strconv.Atoi(strings.TrimSpace(ratioStr))
	if err != nil || r == 0 {
		return "", 0, false, fmt.Errorf("invalid ratio: %s", raw)
	}
	return strings.TrimSpace(base), r, true, nil
}

func parseEpisodeRanges(raw map[string]string) []EpisodeRange {
	var ranges []EpisodeRange
	for sourceText, targetText := range raw {
		srcExpr, _, hasSrcRatio, srcRatioErr := splitRangeAndRatio(sourceText)
		dstExpr, ratio, _, dstRatioErr := splitRangeAndRatio(targetText)
		if srcRatioErr != nil || dstRatioErr != nil || hasSrcRatio {
			continue
		}
		if strings.Contains(dstExpr, ",") {
			continue
		}
		sourceStart, sourceEnd, sourceOpen, sourceErr := parseOpenRange(srcExpr)
		targetStart, targetEnd, targetOpen, targetErr := parseOpenRange(dstExpr)
		if sourceErr != nil || targetErr != nil || (!sourceOpen && sourceEnd < sourceStart) || (!targetOpen && targetEnd < targetStart) {
			continue
		}
		ranges = append(ranges, EpisodeRange{
			SourceStart: sourceStart, SourceEnd: sourceEnd,
			TargetStart: targetStart, TargetEnd: targetEnd,
			Ratio: ratio,
		})
	}
	return ranges
}

func parseEpisodeMap(raw map[string]string) map[int]int {
	if len(raw) == 0 {
		return nil
	}
	res := make(map[int]int)
	for srcStr, dstStr := range raw {
		dstExpr, ratio, _, ratioErr := splitRangeAndRatio(dstStr)
		if ratioErr != nil {
			continue
		}
		if strings.Contains(dstExpr, ",") {
			srcList, okSrc := expandEpisodeSegments(strings.TrimSpace(srcStr))
			dstList, okDst := expandEpisodeSegments(dstExpr)
			if !okSrc || !okDst {
				continue
			}
			switch {
			case ratio == 0 && len(srcList) == len(dstList):
				for i, srcEp := range srcList {
					res[srcEp] = dstList[i]
				}
			case ratio < 0:
				span := -ratio
				for i, srcEp := range srcList {
					endIdx := (i+1)*span - 1
					if i*span >= len(dstList) {
						break
					}
					if endIdx >= len(dstList) {
						endIdx = len(dstList) - 1
					}
					res[srcEp] = dstList[endIdx]
				}
			case ratio > 1:
				for i, srcEp := range srcList {
					idx := i / ratio
					if idx < len(dstList) {
						res[srcEp] = dstList[idx]
					}
				}
			}
			continue
		}
		if ratio != 0 {
			continue
		}
		srcStart, srcEnd, err1 := parseRange(strings.TrimSpace(srcStr))
		dstStart, dstEnd, err2 := parseRange(dstExpr)
		if err1 != nil || err2 != nil {
			continue
		}
		// Keep singleton mappings directly addressable, but don't expand ranges
		// into an unbounded map. The range-preserving representation below handles
		// both closed and open-ended AniBridge ranges in constant memory.
		if srcStart == srcEnd && dstStart == dstEnd {
			res[srcStart] = dstStart
		}
	}
	return res
}

func parseSourceDescriptor(descriptor string) (provider, id string, season int) {
	season = -1
	parts := strings.Split(descriptor, ":")
	if len(parts) < 2 {
		return "", "", season
	}
	provider, id = strings.ToLower(strings.TrimSpace(parts[0])), strings.TrimSpace(parts[1])
	if len(parts) >= 3 {
		if strings.HasPrefix(parts[2], "s") {
			if parsed, err := strconv.Atoi(strings.TrimPrefix(parts[2], "s")); err == nil {
				season = parsed
			}
		} else if provider == "anidb" {
			switch strings.ToUpper(strings.TrimSpace(parts[2])) {
			case "R":
				season = 1
			case "S":
				season = 0
			}
		}
	}
	return provider, id, season
}

func (s *Service) streamParseIntoBuilder(reader io.Reader, defaultType string, b *sqliteMappingBuilder) error {
	decoder := json.NewDecoder(reader)

	tok, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("read json token: %w", err)
	}

	addEntry := func(it *rawItem, inferredKey string) error {
		aniID := parseRawInt(it.AniListID)
		if aniID == 0 {
			aniID = parseRawInt(it.AniList)
		}

		malID := parseRawInt(it.MALID)
		if malID == 0 {
			malID = parseRawInt(it.MAL)
		}

		if malID == 0 && inferredKey != "" {
			if id, err := strconv.Atoi(inferredKey); err == nil && id > 0 {
				malID = id
			}
		}

		tvdbID := parseRawString(it.TVDBID)
		if tvdbID == "" {
			tvdbID = parseRawString(it.TheTVDB)
		}

		tmdbID := parseRawString(it.TMDBID)
		anidbID := parseRawString(it.AniDBID)
		imdbID := parseRawString(it.IMDbID)
		volumes := parseRawVolumes(it.Volumes)
		entryType := strings.TrimSpace(it.Type)
		if entryType == "" {
			entryType = defaultType
		}

		entry := &Entry{
			Title:     it.Title,
			Type:      entryType,
			AniListID: aniID,
			MALID:     malID,
			AniDBID:   anidbID,
			IMDbID:    imdbID,
			TVDBID:    tvdbID,
			TMDBID:    tmdbID,
			Volumes:   volumes,
			Synonyms:  it.Synonyms,
		}
		return b.addSimpleEntry(entry)
	}

	if delim, ok := tok.(json.Delim); ok && delim == '[' {
		for decoder.More() {
			var it rawItem
			if err := decoder.Decode(&it); err == nil {
				if err := addEntry(&it, ""); err != nil {
					return err
				}
			}
		}
		return nil
	}

	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil
	}

	for decoder.More() {
		k, err := decoder.Token()
		if err != nil {
			break
		}
		keyStr, _ := k.(string)
		if keyStr == "$meta" {
			var skip any
			_ = decoder.Decode(&skip)
			continue
		}

		if keyStr == "data" || keyStr == "mappings" || keyStr == "items" {
			subTok, err := decoder.Token()
			if err == nil {
				if subDelim, ok := subTok.(json.Delim); ok && subDelim == '[' {
					for decoder.More() {
						var it rawItem
						if err := decoder.Decode(&it); err == nil {
							if err := addEntry(&it, ""); err != nil {
								return err
							}
						}
					}
				}
			}
			break
		}

		var rawVal json.RawMessage
		if err := decoder.Decode(&rawVal); err != nil {
			continue
		}

		var targets map[string]map[string]string
		if err := json.Unmarshal(rawVal, &targets); err == nil && len(targets) > 0 {
			var tvdbID, tmdbID, anidbID, imdbID string
			var aniID, malID int

			extractDesc := func(desc string) {
				parts := strings.Split(desc, ":")
				if len(parts) < 2 {
					return
				}
				prov, val := parts[0], parts[1]
				switch prov {
				case "tvdb_show", "tvdb_movie", "tvdb":
					if tvdbID == "" {
						tvdbID = val
					}
				case "anidb":
					if anidbID == "" {
						anidbID = val
					}
				case "imdb", "imdb_movie", "imdb_show":
					if imdbID == "" {
						imdbID = val
					}
				case "anilist":
					if aniID == 0 {
						aniID, _ = strconv.Atoi(val)
					}
				case "mal":
					if malID == 0 {
						malID, _ = strconv.Atoi(val)
					}
				case "tmdb_show", "tmdb_movie", "tmdb":
					if tmdbID == "" {
						tmdbID = val
					}
				}
			}

			childDescs := make([]string, 0, len(targets))
			for childDesc := range targets {
				childDescs = append(childDescs, childDesc)
			}
			sort.Strings(childDescs)

			extractDesc(keyStr)
			for _, childDesc := range childDescs {
				extractDesc(childDesc)
			}
			rootProvider, rootID, rootSeason := parseSourceDescriptor(keyStr)
			switch rootProvider {
			case "tvdb_show", "tvdb_movie", "tvdb":
				tvdbID = rootID
			case "tmdb_show", "tmdb_movie", "tmdb":
				tmdbID = rootID
			case "anidb":
				anidbID = rootID
			case "imdb", "imdb_movie", "imdb_show":
				imdbID = rootID
			case "mal":
				malID, _ = strconv.Atoi(rootID)
			case "anilist":
				aniID, _ = strconv.Atoi(rootID)
			}

			var targetList []TargetMapping
			for _, childDesc := range childDescs {
				epMapRaw := targets[childDesc]
				parts := strings.Split(childDesc, ":")
				if len(parts) >= 2 {
					trk := parts[0]
					if trk == "kitsu" {
						continue
					}
					targetList = append(targetList, TargetMapping{
						Tracker:  trk,
						ID:       parts[1],
						EpMap:    parseEpisodeMap(epMapRaw),
						EpRanges: parseEpisodeRanges(epMapRaw),
					})
				}
			}

			if tvdbID != "" || tmdbID != "" || anidbID != "" || imdbID != "" || aniID > 0 || malID > 0 {
				entry := &Entry{
					Type:      "anime",
					AniListID: aniID,
					MALID:     malID,
					AniDBID:   anidbID,
					IMDbID:    imdbID,
					TVDBID:    tvdbID,
					TMDBID:    tmdbID,
					Season:    rootSeason,
					Targets:   targetList,
				}
				if err := b.addClusterEntry(entry, rootProvider, rootID, rootSeason, childDescs); err != nil {
					return err
				}
			}
			continue
		}

		var it rawItem
		if err := json.Unmarshal(rawVal, &it); err == nil {
			if it.Title == "" && keyStr != "" {
				it.Title = keyStr
			}
			if err := addEntry(&it, keyStr); err != nil {
				return err
			}
		}
	}

	return nil
}

// FindByTVDB looks up a mapped entry by TVDB ID and optional season number. Returns nil if not found.
func (s *Service) FindByTVDB(tvdbID string, season ...int) *Entry {
	return s.findByExternalID("tvdb", tvdbID, season...)
}

// FindByTMDB looks up a community mapping by TMDB ID and optional season.
func (s *Service) FindByTMDB(tmdbID string, season ...int) *Entry {
	return s.findByExternalID("tmdb", tmdbID, season...)
}

// FindByAniDB looks up a community mapping by AniDB ID and optional season number (R vs S).
func (s *Service) FindByAniDB(anidbID string, season ...int) *Entry {
	return s.findByExternalID("anidb", anidbID, season...)
}

// FindByIMDb looks up a community mapping by IMDb ID.
func (s *Service) FindByIMDb(imdbID string) *Entry {
	return s.findByExternalID("imdb", imdbID)
}

func (s *Service) findByExternalID(provider, id string, season ...int) *Entry {
	cleanID := strings.TrimSpace(id)
	if !s.isLoaded.Load() || cleanID == "" {
		return nil
	}
	return s.lookupExtSQL(provider, cleanID, season...)
}

// FindByMAL looks up a mapped entry by MyAnimeList numeric ID.
func (s *Service) FindByMAL(malID int) *Entry {
	if !s.isLoaded.Load() || malID <= 0 {
		return nil
	}
	return s.lookupMALSQL(malID, "")
}

// FindByMALForType looks up a mapped entry by MyAnimeList numeric ID scoped to
// the caller's media family ("anime" vs reading types), preventing cross-catalog collisions.
func (s *Service) FindByMALForType(malID int, mediaType string) *Entry {
	family := MediaFamily(mediaType)
	if !s.isLoaded.Load() || malID <= 0 || family == "" {
		return nil
	}
	return s.lookupMALSQL(malID, family)
}

// FindByAniList looks up a mapped entry by AniList numeric ID.
func (s *Service) FindByAniList(aniID int) *Entry {
	if !s.isLoaded.Load() || aniID <= 0 {
		return nil
	}
	return s.lookupAniListSQL(aniID, "")
}

// FindByAniListForType looks up a mapped entry by AniList numeric ID scoped to
// the caller's media family ("anime" vs reading types).
func (s *Service) FindByAniListForType(aniID int, mediaType string) *Entry {
	family := MediaFamily(mediaType)
	if !s.isLoaded.Load() || aniID <= 0 || family == "" {
		return nil
	}
	return s.lookupAniListSQL(aniID, family)
}

// FindByTitle looks up a mapped entry by series title or synonym (case-insensitive).
func (s *Service) FindByTitle(title string) *Entry {
	if !s.isLoaded.Load() || title == "" {
		return nil
	}
	clean := strings.ToLower(strings.TrimSpace(title))
	return s.lookupTitleSQL(clean, "")
}

// FindByTitleForType looks up a mapped entry by series title or synonym scoped to
// the caller's media family ("anime" vs reading types).
func (s *Service) FindByTitleForType(title, mediaType string) *Entry {
	family := MediaFamily(mediaType)
	if !s.isLoaded.Load() || title == "" || family == "" {
		return nil
	}
	clean := strings.ToLower(strings.TrimSpace(title))
	entry := s.lookupTitleSQL(clean, family)
	if entry != nil && (family == "reading" || family == "novel") {
		current := s.lookupMALSQL(entry.MALID, family)
		if current == nil && entry.AniListID > 0 {
			current = s.lookupAniListSQL(entry.AniListID, family)
		}
		if current != nil && current.Type == entry.Type && current.MALID == entry.MALID && current.AniListID == entry.AniListID {
			return current
		}
	}
	return entry
}

// ResolveForType finds a matching Entry within the caller's media family
// ("anime" vs reading types) across provided external identifiers or title.
func (s *Service) ResolveForType(title, mediaType string, identifiers map[string]any) *Entry {
	return s.ResolveForTypeWithSeason(title, mediaType, -1, identifiers)
}

// ResolveForTypeWithSeason resolves within the caller's media family while
// honoring an explicit TVDB season coordinate when available.
func (s *Service) ResolveForTypeWithSeason(title, mediaType string, season int, identifiers map[string]any) *Entry {
	family := MediaFamily(mediaType)
	if !s.isLoaded.Load() || family == "" {
		return nil
	}

	hasExplicitID := false
	if identifiers != nil {
		for _, k := range []string{"anilist_id", "anilist", "al_id", "al"} {
			if val, ok := identifiers[k]; ok && val != nil {
				if id, err := strconv.Atoi(fmt.Sprintf("%v", val)); err == nil && id > 0 {
					hasExplicitID = true
					if entry := s.FindByAniListForType(id, mediaType); entry != nil {
						return entry
					}
				}
			}
		}

		for _, k := range []string{"mal_id", "mal", "myanimelist"} {
			if val, ok := identifiers[k]; ok && val != nil {
				if id, err := strconv.Atoi(fmt.Sprintf("%v", val)); err == nil && id > 0 {
					hasExplicitID = true
					if entry := s.FindByMALForType(id, mediaType); entry != nil {
						return entry
					}
				}
			}
		}

		if family == "anime" {
			for _, k := range []string{"tvdb_id", "tvdb"} {
				if val, ok := identifiers[k]; ok && val != nil {
					strVal := strings.TrimSpace(fmt.Sprintf("%v", val))
					if strVal != "" {
						hasExplicitID = true
						var entry *Entry
						if season >= 0 {
							entry = s.FindByTVDB(strVal, season)
						} else {
							entry = s.FindByTVDB(strVal)
						}
						if entry != nil && MediaFamily(entry.Type) == family {
							return entry
						}
					}
				}
			}
			for _, k := range []string{"tmdb_id", "tmdb", "tmdb_show", "tmdb_movie"} {
				if val, ok := identifiers[k]; ok && val != nil {
					strVal := strings.TrimSpace(fmt.Sprintf("%v", val))
					if strVal != "" {
						hasExplicitID = true
						var entry *Entry
						if season >= 0 {
							entry = s.FindByTMDB(strVal, season)
						} else {
							entry = s.FindByTMDB(strVal)
						}
						if entry != nil && MediaFamily(entry.Type) == family {
							return entry
						}
					}
				}
			}
			for _, k := range []string{"imdb_id", "imdb"} {
				if val, ok := identifiers[k]; ok && val != nil {
					strVal := strings.TrimSpace(fmt.Sprintf("%v", val))
					if strVal != "" {
						hasExplicitID = true
						if entry := s.FindByIMDb(strVal); entry != nil && MediaFamily(entry.Type) == family {
							return entry
						}
					}
				}
			}
		}
	}

	if hasExplicitID {
		return nil
	}
	if title != "" {
		return s.FindByTitleForType(title, mediaType)
	}
	return nil
}

// Resolve finds a matching Entry across all provided external identifiers or title.
func (s *Service) Resolve(title string, identifiers map[string]any) *Entry {
	return s.ResolveWithSeason(title, -1, identifiers)
}

// ResolveWithSeason finds a matching Entry across external identifiers (including season-aware TVDB/TMDB) or title.
func (s *Service) ResolveWithSeason(title string, season int, identifiers map[string]any) *Entry {
	if !s.isLoaded.Load() {
		return nil
	}

	hasExplicitID := false
	if identifiers != nil {
		// Check AniList
		for _, k := range []string{"anilist_id", "anilist", "al_id", "al"} {
			if val, ok := identifiers[k]; ok && val != nil {
				if id, err := strconv.Atoi(fmt.Sprintf("%v", val)); err == nil && id > 0 {
					hasExplicitID = true
					if entry := s.FindByAniList(id); entry != nil {
						return entry
					}
				}
			}
		}

		// Check MyAnimeList
		for _, k := range []string{"mal_id", "mal", "myanimelist"} {
			if val, ok := identifiers[k]; ok && val != nil {
				if id, err := strconv.Atoi(fmt.Sprintf("%v", val)); err == nil && id > 0 {
					hasExplicitID = true
					if entry := s.FindByMAL(id); entry != nil {
						return entry
					}
				}
			}
		}

		// Check TVDB
		for _, k := range []string{"tvdb_id", "tvdb"} {
			if val, ok := identifiers[k]; ok && val != nil {
				strVal := strings.TrimSpace(fmt.Sprintf("%v", val))
				if strVal != "" {
					hasExplicitID = true
					var entry *Entry
					if season >= 0 {
						entry = s.FindByTVDB(strVal, season)
					} else {
						entry = s.FindByTVDB(strVal)
					}
					if entry != nil {
						return entry
					}
				}
			}
		}

		// Check TMDB
		for _, k := range []string{"tmdb_id", "tmdb", "tmdb_show", "tmdb_movie"} {
			if val, ok := identifiers[k]; ok && val != nil {
				strVal := strings.TrimSpace(fmt.Sprintf("%v", val))
				if strVal != "" {
					hasExplicitID = true
					var entry *Entry
					if season >= 0 {
						entry = s.FindByTMDB(strVal, season)
					} else {
						entry = s.FindByTMDB(strVal)
					}
					if entry != nil {
						return entry
					}
				}
			}
		}

		// Check IMDb
		for _, k := range []string{"imdb_id", "imdb"} {
			if val, ok := identifiers[k]; ok && val != nil {
				strVal := strings.TrimSpace(fmt.Sprintf("%v", val))
				if strVal != "" {
					hasExplicitID = true
					if entry := s.FindByIMDb(strVal); entry != nil {
						return entry
					}
				}
			}
		}
	}

	if hasExplicitID {
		return nil
	}
	// Fallback to title lookup
	if title != "" {
		return s.FindByTitle(title)
	}

	return nil
}

// CalculateVolume determines the physical volume number corresponding to a chapter number.
// In community-mapping, entry.Volumes maps volume numbers ("1", "2") to their ending chapters.
// Example: {"1": 47, "2": 68} ->
// Chapter 1..47 belongs to Volume 1
// Chapter 48..68 belongs to Volume 2
// Chapters outside known boundaries have no inferred volume.
func CalculateVolume(entry *Entry, chapter float64) int {
	if entry == nil || len(entry.Volumes) == 0 || chapter <= 0 {
		return 0
	}

	type volBoundary struct {
		vol    int
		endChp int
	}

	boundaries := make([]volBoundary, 0, len(entry.Volumes))
	for vStr, endChp := range entry.Volumes {
		if vNum, err := strconv.Atoi(vStr); err == nil && vNum > 0 {
			boundaries = append(boundaries, volBoundary{vol: vNum, endChp: endChp})
		}
	}

	if len(boundaries) == 0 {
		return 0
	}

	sort.Slice(boundaries, func(i, j int) bool {
		return boundaries[i].vol < boundaries[j].vol
	})

	chpInt := int(chapter)
	for _, b := range boundaries {
		if chpInt <= b.endChp {
			return b.vol
		}
	}

	return 0
}

// AbsoluteChapter projects volume-local numbering only across contiguous,
// strictly increasing chapter boundaries for the identified edition.
func AbsoluteChapter(entry *Entry, volume, local int) (int, bool) {
	if entry == nil || volume < 1 || volume > len(entry.Volumes) || local < 1 {
		return 0, false
	}
	previous := 0
	for v := 1; v <= volume; v++ {
		end := entry.Volumes[strconv.Itoa(v)]
		if end <= previous {
			return 0, false
		}
		if v == volume {
			if local > end-previous {
				return 0, false
			}
			return previous + local, true
		}
		previous = end
	}
	return 0, false
}

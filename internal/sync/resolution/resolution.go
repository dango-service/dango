package resolution

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync/matcher"
)

var ErrNeedsReview = outbox.ErrNeedsReview

func reviewSourceMediaType(item *model.OutboxItem) string {
	if item.SourceCategory != "" {
		return item.SourceCategory
	}
	return item.MediaType
}

// EpisodeMappingReviewError preserves the reason the source coordinates could
// not be translated, instead of hiding every review behind the same message.
func EpisodeMappingReviewError(svc *mappings.Service, item *model.OutboxItem, tracker, candidateID string) error {
	reason := "anime mapping dataset is not loaded"
	if svc != nil && svc.IsLoaded() {
		provider, sourceID, _ := strings.Cut(strings.ToLower(strings.TrimSpace(item.MediaItemID)), ":")
		entry, _, _, _, _ := svc.ResolveEpisodeMappingByProvider(provider, sourceID, tracker, item.SeasonNumber, item.EpisodeNumber)
		switch {
		case entry == nil:
			reason = "loaded dataset has no mapping for this source season"
		case !entry.HasMappedEpisode(item.EpisodeNumber):
			reason = "loaded mapping does not cover this source episode"
		default:
			reason = "catalog identity does not establish a consistent destination episode"
		}
	}
	identity := "no destination catalog ID resolved"
	if candidateID != "" && candidateID != "0" {
		identity = "catalog candidate " + tracker + ":" + candidateID
	}
	return fmt.Errorf("%w: %s S%02dE%02d: %s; %s", ErrNeedsReview, item.MediaItemID, item.SeasonNumber, item.EpisodeNumber, reason, identity)
}

// CreateEpisodeMappingReview stores an episode that cannot be safely translated
// by the catalog mappings, leaving the target ID and episode range for the user.
func CreateEpisodeMappingReview(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker string) error {
	return CreateEpisodeMappingReviewCandidate(ctx, db, item, tracker, "", "", 0, 0)
}

// CreateEpisodeMappingReviewCandidate stores a review while preserving a catalog
// identity already resolved by an exact external ID or a confident title match.
func CreateEpisodeMappingReviewCandidate(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker, candidateID, candidateTitle string, candidateYear int, confidence float64) error {
	if db == nil || item == nil {
		return fmt.Errorf("cannot create episode mapping review without database and event")
	}
	candidateID = strings.TrimSpace(candidateID)
	if candidateID == "0" || candidateID == "-1" {
		candidateID = ""
	}
	sourceProvider, sourceID := sourceIdentity(item)
	if tracker == "myanimelist" {
		tracker = "mal"
	}
	scope, _ := json.Marshal(map[string]any{
		"media_type": reviewSourceMediaType(item), "video_format": item.VideoFormat, "source_media_item_id": item.MediaItemID,
		"idempotency_key": item.IdempotencyKey, "source_season": item.SeasonNumber, "source_year": item.Year,
		"manual_episode_mapping": true,
	})
	return db.CreateReview(ctx, &model.ReviewItem{
		UserID: item.UserID, SeriesTitle: item.SeriesTitle, SourceProvider: sourceProvider,
		SourceID: sourceID, SourceScope: string(scope), Season: item.SeasonNumber,
		Episode: item.EpisodeNumber, TargetProvider: tracker, TargetID: candidateID,
		CandidateTargetID: candidateID, TargetTitle: candidateTitle, CandidateTitle: candidateTitle,
		CandidateYear: candidateYear, TargetRange: "", ProposedTargetRange: "",
		ProposedSrcRange: strconv.Itoa(item.EpisodeNumber), Confidence: confidence,
	})
}

// ApplyAnimeEpisodeMapping translates a TVDB-numbered anime episode through
// AniBridge before any tracker ID fallback is used. If the source episode has
// no explicit, consistent mapping, it creates a review instead of guessing
// that source and tracker episode numbers are the same.
func ApplyAnimeEpisodeMapping(ctx context.Context, db *database.DB, svc *mappings.Service, item *model.OutboxItem, tracker string) (string, error) {
	targetID, applied, err := TryApplyAnimeEpisodeMapping(svc, item, tracker)
	if err != nil {
		return "", err
	}
	if applied {
		return targetID, nil
	}
	if err := CreateEpisodeMappingReview(ctx, db, item, tracker); err != nil {
		return "", err
	}
	return "", ErrNeedsReview
}

// TryApplyAnimeEpisodeMapping applies an explicit AniBridge episode/season map
// without creating a review when coordinates are unknown. This lets trackers
// resolve a MAL/AniList identity first and then attach it to the review.
func TryApplyAnimeEpisodeMapping(svc *mappings.Service, item *model.OutboxItem, tracker string) (string, bool, error) {
	if item == nil || !strings.EqualFold(item.MediaType, "anime") {
		return "", true, nil
	}
	provider, sourceID, ok := strings.Cut(strings.ToLower(strings.TrimSpace(item.MediaItemID)), ":")
	if svc == nil || !svc.IsLoaded() || !ok {
		return "", false, nil
	}
	sourceEpisode := item.EpisodeNumber
	entry, targetID, targetSeason, targetEpisode, needsReview := svc.ResolveEpisodeMappingByProvider(provider, sourceID, tracker, item.SeasonNumber, sourceEpisode)
	if needsReview || entry == nil || !entry.HasMappedEpisode(sourceEpisode) {
		return "", false, nil
	}
	item.SeasonNumber, item.EpisodeNumber = targetSeason, targetEpisode
	return targetID, true, nil
}

func sourceIdentity(item *model.OutboxItem) (string, string) {
	sourceProvider, sourceID := "title", item.SeriesTitle
	if prefix, value, ok := strings.Cut(strings.TrimSpace(item.MediaItemID), ":"); ok && value != "" {
		switch strings.ToLower(prefix) {
		case "tvdb", "tmdb", "imdb", "anidb", "mal", "anilist", "simkl", "reading-pair":
			return strings.ToLower(prefix), value
		case "myanimelist":
			return "mal", value
		}
	}
	return sourceProvider, sourceID
}

func createUnmatchedTitleReview(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker string, query string) error {
	sourceProvider, sourceID := sourceIdentity(item)
	scope := map[string]any{
		"media_type": reviewSourceMediaType(item), "video_format": item.VideoFormat, "source_media_item_id": item.MediaItemID,
		"idempotency_key": item.IdempotencyKey, "manual_match": true, "source_year": item.Year,
	}
	if item.VolumeNumber != nil {
		scope["volume_number"] = *item.VolumeNumber
	}
	metadata, _ := json.Marshal(scope)
	review := &model.ReviewItem{
		UserID: item.UserID, SeriesTitle: item.SeriesTitle, SourceProvider: sourceProvider,
		SourceID: sourceID, SourceScope: string(metadata), Season: item.SeasonNumber,
		Episode: item.EpisodeNumber, TargetProvider: tracker, Confidence: 0,
		TargetTitle: query, CandidateTitle: query, ProposedSrcRange: "1-",
	}
	if model.IsReadingMediaType(item.MediaType) {
		review.ProposedTargetRange, review.TargetRange = "1-", "1-"
	}
	return db.CreateReview(ctx, review)
}

type Candidate struct {
	ID     string
	Title  string
	Titles []string
	Year   int
	Type   string
}

// SearchTitleVariants prefers official catalog titles and synonyms. Plex is
// only a fallback when the resolved catalog has no titles for this entry.
func SearchTitleVariants(item *model.OutboxItem, mapped *mappings.Entry) []string {
	if item == nil {
		return nil
	}
	queries := make([]string, 0, 8)
	seen := make(map[string]struct{}, 8)
	add := func(raw string) {
		title := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
		if title == "" {
			return
		}
		key := strings.ToLower(title)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		queries = append(queries, title)
	}
	if mapped != nil {
		add(mapped.Title)
		for _, synonym := range mapped.Synonyms {
			add(synonym)
			if len(queries) >= 8 {
				break
			}
		}
	}
	if len(queries) == 0 {
		add(item.SeriesTitle)
	}
	return queries
}

// SourceTitleVariants adds source-native titles only when an exact catalog ID
// identifies the profile's library entry, avoiding cross-work title guesses.
func SourceTitleVariants(ctx context.Context, db *database.DB, item *model.OutboxItem, mapped *mappings.Entry) ([]string, error) {
	existing := SearchTitleVariants(item, mapped)
	if db == nil || item == nil {
		return existing, nil
	}
	title, original, err := db.GetSourceTitlesByIdentity(ctx, item.UserID, item.MediaItemID, item.MediaType, item.VideoFormat)
	if err != nil {
		return nil, err
	}
	values := append([]string{original, title}, existing...)
	result := make([]string, 0, 8)
	seen := make(map[string]bool)
	for _, value := range values {
		value = strings.Join(strings.Fields(value), " ")
		key := strings.ToLower(value)
		if value == "" || seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, value)
		if len(result) == 8 {
			break
		}
	}
	return result, nil
}

// CommunityMapping finds a mapping through any identifier already attached to
// the event, preferring catalog IDs over title matching.
func CommunityMapping(svc *mappings.Service, item *model.OutboxItem) *mappings.Entry {
	if svc == nil || !svc.IsLoaded() || item == nil {
		return nil
	}
	hasExplicitCatalogID := false
	for _, candidateID := range []string{item.MediaItemID, item.TargetMediaID} {
		prefix, value, ok := strings.Cut(strings.TrimSpace(candidateID), ":")
		if !ok || value == "" {
			continue
		}
		switch strings.ToLower(prefix) {
		case "tvdb":
			hasExplicitCatalogID = true
			if entry := svc.FindByTVDB(value, item.SeasonNumber); entry != nil {
				return entry
			}
		case "tmdb":
			hasExplicitCatalogID = true
			if entry := svc.FindByTMDB(value, item.SeasonNumber); entry != nil {
				return entry
			}
		case "imdb":
			hasExplicitCatalogID = true
			if entry := svc.FindByIMDb(value); entry != nil {
				return entry
			}
		case "anidb":
			hasExplicitCatalogID = true
			if entry := svc.FindByAniDB(value); entry != nil {
				return entry
			}
		case "mal", "myanimelist":
			hasExplicitCatalogID = true
			if id, err := strconv.Atoi(value); err == nil {
				var entry *mappings.Entry
				if mappings.MediaFamily(item.MediaType) != "" {
					entry = svc.FindByMALForType(id, item.MediaType)
				} else {
					entry = svc.FindByMAL(id)
				}
				if entry != nil {
					return entry
				}
			}
		case "anilist":
			hasExplicitCatalogID = true
			if id, err := strconv.Atoi(value); err == nil {
				var entry *mappings.Entry
				if mappings.MediaFamily(item.MediaType) != "" {
					entry = svc.FindByAniListForType(id, item.MediaType)
				} else {
					entry = svc.FindByAniList(id)
				}
				if entry != nil {
					return entry
				}
			}
		}
	}
	// Never fall back to an unscoped title lookup when an explicit external
	// catalog ID failed to match or when resolving live-action shows/movies.
	if hasExplicitCatalogID || strings.EqualFold(item.MediaType, "show") || strings.EqualFold(item.MediaType, "series") || strings.EqualFold(item.MediaType, "movie") {
		return nil
	}
	return svc.FindByTitle(item.SeriesTitle)
}

// Resolve accepts a confident, clearly separated title match, persists the per-user
// override, and sends ambiguous candidates to the existing review queue.
func Resolve(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker, query string, candidates []Candidate) (string, error) {
	return ResolveWithAliases(ctx, db, item, tracker, query, nil, candidates)
}

// ResolveWithAliases uses alternate source titles as additional evidence while
// keeping the configured per-user confidence threshold and runner-up margin.
func ResolveWithAliases(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker, query string, queryAliases []string, candidates []Candidate) (string, error) {
	rejected, err := RejectedTargets(ctx, db, item, tracker)
	if err != nil {
		return "", err
	}
	filtered := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if !rejected[candidate.ID] {
			filtered = append(filtered, candidate)
		}
	}
	candidates = filtered
	if len(candidates) == 0 {
		if model.IsReadingMediaType(item.MediaType) {
			return "", NovelCatalogMissing(ctx, db, item, tracker, query, true)
		}
		if err := createUnmatchedTitleReview(ctx, db, item, tracker, query); err != nil {
			return "", fmt.Errorf("create %s unmatched-title review: %w", tracker, err)
		}
		return "", ErrNeedsReview
	}
	rules, err := db.GetSyncRules(ctx, item.UserID)
	if err != nil {
		return "", fmt.Errorf("load matching settings: %w", err)
	}
	threshold := float64(rules.SearchFallbackThreshold) / 100
	if rules.SearchFallbackThreshold < 0 {
		if err := createUnmatchedTitleReview(ctx, db, item, tracker, query); err != nil {
			return "", fmt.Errorf("create %s mappings-only review: %w", tracker, err)
		}
		return "", ErrNeedsReview
	}

	unique := make([]Candidate, 0, len(candidates))
	positions := make(map[string]int, len(candidates))
	for _, candidate := range candidates {
		if candidate.ID == "" {
			continue
		}
		if i, ok := positions[candidate.ID]; ok {
			if candidate.Title != "" {
				unique[i].Titles = append(unique[i].Titles, candidate.Title)
			}
			unique[i].Titles = append(unique[i].Titles, candidate.Titles...)
			continue
		}
		positions[candidate.ID] = len(unique)
		unique = append(unique, candidate)
	}
	bestIndex, bestScore, secondScore := -1, -1.0, -1.0
	const (
		readingMaxYearGap        = 1
		readingMinRawTitleScore  = 0.50
	)
	for i, candidate := range unique {
		if candidate.ID == "" || candidate.Title == "" {
			continue
		}
		if !compatibleType(item.MediaType, candidate.Type) {
			continue
		}
		isReading := model.IsReadingMediaType(item.MediaType)
		if isReading && item.Year > 0 && candidate.Year > 0 {
			diff := item.Year - candidate.Year
			if diff < 0 {
				diff = -diff
			}
			if diff > readingMaxYearGap {
				continue
			}
		}
		score := 0.0
		sourceTitles := append([]string{query}, queryAliases...)
		candidateTitles := append([]string{candidate.Title}, candidate.Titles...)
		for _, sourceTitle := range sourceTitles {
			for _, candidateTitle := range candidateTitles {
				aliasScore := matcher.Similarity(sourceTitle, candidateTitle)
				if isReading {
					aliasScore = matcher.ReadingTitleSimilarity(sourceTitle, candidateTitle)
				}
				if aliasScore > score {
					score = aliasScore
				}
			}
		}
		if isReading && score < readingMinRawTitleScore {
			continue
		}
		// Prefer the same release year when titles collide. For general TV and
		// movies, a conflicting known year is strong evidence of a different
		// work. Anime episode metadata may carry the current season's year, so
		// use a smaller penalty there as a tie-breaker rather than rejecting it.
		if item.Year > 0 && candidate.Year > 0 {
			if item.Year == candidate.Year {
				score = min(1, score+0.05)
			} else if strings.EqualFold(item.MediaType, "anime") {
				score = max(0, score-0.05)
			} else {
				score = max(0, score-0.20)
			}
		}
		if score > bestScore {
			secondScore = bestScore
			bestScore = score
			bestIndex = i
		} else if score > secondScore {
			secondScore = score
		}
	}
	if bestIndex < 0 {
		if model.IsReadingMediaType(item.MediaType) {
			return "", NovelCatalogMissing(ctx, db, item, tracker, query, true)
		}
		return "", fmt.Errorf("%s returned candidates without usable IDs or titles", tracker)
	}

	best := unique[bestIndex]
	requiresEdition := model.IsReadingMediaType(item.MediaType) && (strings.HasPrefix(item.MediaItemID, "anilist:") || strings.HasPrefix(item.MediaItemID, "mal:"))
	accepted := !requiresEdition && bestScore >= threshold && (secondScore < 0 || bestScore-secondScore >= 0.05)
	decision := "review"
	if accepted {
		decision = "accepted"
	}
	log.Printf("match resolver: tracker=%s decision=%s query=%q source_title=%q source_type=%s source_year=%d candidate=%q candidate_id=%s candidate_type=%s candidate_year=%d confidence=%.1f%% threshold=%d%% runner_up=%.1f%%",
		tracker, decision, query, item.SeriesTitle, item.MediaType, item.Year, best.Title, best.ID, best.Type, best.Year,
		bestScore*100, rules.SearchFallbackThreshold, max(0, secondScore)*100)
	if accepted {
		if existing, err := db.FindOverrideForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, tracker, item.MediaType, item.SeasonNumber, item.EpisodeNumber); err != nil {
			return "", fmt.Errorf("find existing %s match: %w", tracker, err)
		} else if existing != nil && !database.IsIdentityOnlyOverride(existing) && existing.TargetID != "" {
			return existing.TargetID, nil
		}
		if autoID, err := db.FindAutomaticIdentityForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, tracker, item.MediaType, item.SeasonNumber, item.EpisodeNumber); err != nil {
			return "", fmt.Errorf("find existing %s cache match: %w", tracker, err)
		} else if autoID != nil {
			return autoID.TargetID, nil
		} else if err := SaveIdentityOverride(ctx, db, item, tracker, best.ID); err != nil {
			return "", fmt.Errorf("persist %s title match: %w", tracker, err)
		}
		if model.IsReadingMediaType(item.MediaType) {
			if err := db.SaveNovelCatalogLookup(ctx, item, tracker, best.ID); err != nil {
				return "", err
			}
		}
		return best.ID, nil
	}

	if model.IsReadingMediaType(item.MediaType) && rules.NovelSkipMissingReview {
		return "", NovelCatalogMissing(ctx, db, item, tracker, query, true)
	}

	metadata, _ := json.Marshal(map[string]any{
		"media_type": reviewSourceMediaType(item), "video_format": item.VideoFormat, "source_media_item_id": item.MediaItemID,
		"idempotency_key": item.IdempotencyKey,
	})
	sourceProvider, sourceID := sourceIdentity(item)
	if err := db.CreateReview(ctx, &model.ReviewItem{
		UserID: item.UserID, SeriesTitle: item.SeriesTitle, SourceProvider: sourceProvider,
		SourceID: sourceID, SourceScope: string(metadata), Season: item.SeasonNumber,
		Episode: item.EpisodeNumber, TargetProvider: tracker, TargetID: best.ID,
		CandidateTargetID: best.ID, TargetTitle: best.Title, CandidateTitle: best.Title,
		CandidateYear: best.Year, Confidence: bestScore, ProposedSrcRange: "1-",
		ProposedTargetRange: "1-", TargetRange: "1-",
	}); err != nil {
		return "", fmt.Errorf("create %s match review: %w", tracker, err)
	}
	return "", ErrNeedsReview
}

// SaveIdentityOverride remembers the resolved catalog item in automatic_identity_cache
// without creating a manual override or altering source-to-target episode numbering.
func SaveIdentityOverride(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker, targetID string) error {
	if db == nil || item == nil || strings.TrimSpace(targetID) == "" {
		return nil
	}
	existing, err := db.FindOverrideForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, tracker, item.MediaType, item.SeasonNumber, item.EpisodeNumber)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}
	existingAuto, err := db.FindAutomaticIdentityForItem(ctx, item.UserID, item.MediaItemID, item.SeriesTitle, tracker, item.MediaType, item.SeasonNumber, item.EpisodeNumber)
	if err != nil {
		return err
	}
	if existingAuto != nil && existingAuto.TargetID == targetID {
		return nil
	}
	sourceProvider, sourceID := sourceIdentity(item)
	start, end := 1, 2147483647
	if strings.EqualFold(item.MediaType, "anime") {
		// A TVDB season can contain multiple anime entries (split cours).
		start, end = item.EpisodeNumber, item.EpisodeNumber
	}
	return db.SaveAutomaticIdentity(ctx, &model.AutomaticIdentity{
		UserID: item.UserID, SourceProvider: sourceProvider, SourceID: sourceID,
		MediaType: item.MediaType, SourceSeason: item.SeasonNumber,
		TargetProvider: tracker, TargetID: targetID, SrcStart: start, SrcEnd: end,
	})
}

func RejectedTargets(ctx context.Context, db *database.DB, item *model.OutboxItem, tracker string) (map[string]bool, error) {
	if db == nil || item == nil {
		return nil, nil
	}
	provider, id := sourceIdentity(item)
	return db.RejectedReviewTargets(ctx, item.UserID, provider, id, tracker, item.SeasonNumber, item.EpisodeNumber, item.MediaType)
}

func compatibleType(sourceType, candidateType string) bool {
	if model.IsReadingMediaType(sourceType) {
		return model.ReadingFormatsCompatible(sourceType, candidateType)
	}
	if strings.TrimSpace(candidateType) == "" {
		return true
	}
	sourceType = strings.ToLower(strings.TrimSpace(sourceType))
	candidateType = strings.ToLower(strings.TrimSpace(candidateType))
	switch sourceType {
	case "movie":
		return candidateType == "movie" || candidateType == "anime"
	case "anime":
		return candidateType == "anime" || candidateType == "tv" || candidateType == "show" || candidateType == "series" || candidateType == "movie" || candidateType == "ova" || candidateType == "ona" || candidateType == "special"
	case "show", "tv", "series":
		return candidateType == "tv" || candidateType == "show" || candidateType == "series"
	default:
		return true
	}
}

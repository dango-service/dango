package trakt

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/sync/resolution"
	gotrakt "github.com/dango-service/go-trakt"
)

func (d *Dispatcher) suggestEpisodeReview(ctx context.Context, client *gotrakt.Client, source *model.OutboxItem, ids gotrakt.IDs, title string, year int) error {
	suggestion, server, _ := d.readEpisodeSuggestion(ctx, client, source, ids)
	// Normal TV numbering needs no new rule when actual catalog episodes
	// establish the same coordinates. Anime also continues if unique episode
	// identity is proven by ID for this member.
	if suggestion != nil && suggestion.MappingKind == "same_numbering" {
		if source.MediaType != "anime" {
			return nil
		}
		if suggestionHasIDProof(suggestion, source.SeasonNumber, source.EpisodeNumber) {
			return nil
		}
	}
	targetID := traktIDString(ids)
	if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, source, "trakt", targetID, title, year, 1); err != nil {
		return err
	}
	if suggestion != nil {
		provider, sourceID := suggestionSourceIdentity(source)
		review := &model.ReviewItem{
			UserID: source.UserID, SeriesTitle: source.SeriesTitle,
			SourceProvider: provider, SourceID: sourceID,
			Season: source.SeasonNumber, Episode: source.EpisodeNumber,
			TargetProvider: "trakt", CandidateTargetID: targetID,
		}
		if err := d.db.SetReviewEpisodeSuggestion(ctx, review, suggestion, server); err != nil {
			return err
		}
	}
	return resolution.ErrNeedsReview
}

// suggestEpisodeConflictReview is invoked when an applied rule or override maps to
// coordinates that do not exist in the Trakt catalog. Even if the source coordinates
// match Trakt (same_numbering), the contradictory mapping must be paused for review.
func (d *Dispatcher) suggestEpisodeConflictReview(ctx context.Context, client *gotrakt.Client, source *model.OutboxItem, ids gotrakt.IDs, title string, year int) error {
	suggestion, server, _ := d.readEpisodeSuggestion(ctx, client, source, ids)
	targetID := traktIDString(ids)
	if err := resolution.CreateEpisodeMappingReviewCandidate(ctx, d.db, source, "trakt", targetID, title, year, 1); err != nil {
		return err
	}
	if suggestion != nil {
		provider, sourceID := suggestionSourceIdentity(source)
		review := &model.ReviewItem{
			UserID: source.UserID, SeriesTitle: source.SeriesTitle,
			SourceProvider: provider, SourceID: sourceID,
			Season: source.SeasonNumber, Episode: source.EpisodeNumber,
			TargetProvider: "trakt", CandidateTargetID: targetID,
		}
		if err := d.db.SetReviewEpisodeSuggestion(ctx, review, suggestion, server); err != nil {
			return err
		}
	}
	return resolution.ErrNeedsReview
}

func suggestionHasIDProof(suggestion *model.EpisodeSuggestion, season, episode int) bool {
	if suggestion == nil || suggestion.MappingKind != "same_numbering" || suggestion.SourceSeason != season {
		return false
	}
	for _, ev := range suggestion.Evidence {
		if ev.SourceEpisode == episode && ev.TargetEpisode == episode && strings.EqualFold(ev.MatchedBy, "id") {
			return true
		}
	}
	return false
}

func (d *Dispatcher) readEpisodeSuggestion(ctx context.Context, client *gotrakt.Client, source *model.OutboxItem, ids gotrakt.IDs) (*model.EpisodeSuggestion, string, error) {
	return d.readEpisodeSuggestionFor(ctx, client, source, ids, source.SeasonNumber, source.EpisodeNumber)
}

func (d *Dispatcher) readEpisodeSuggestionFor(ctx context.Context, client *gotrakt.Client, source *model.OutboxItem, ids gotrakt.IDs, season, episode int) (*model.EpisodeSuggestion, string, error) {
	catalogCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	sourceCat, server, err := d.sourceEpisodeCatalogWithMetadata(catalogCtx, source)
	if err != nil {
		return nil, server, err
	}
	targetCat, err := traktEpisodeCatalogWithMetadata(catalogCtx, client, ids)
	if err != nil && errors.Is(err, ErrCatalogUnavailable) {
		return &model.EpisodeSuggestion{
			SourceSeason:  season,
			SourceStart:   episode,
			SourceEnd:     episode,
			TargetSeason:  season,
			TargetStart:   episode,
			TargetEnd:     episode,
			MappingKind:   "other_reordering",
			Verification:  "unavailable",
			Checks: []model.SuggestionCheck{
				{
					Code:    "target_catalog_available",
					Passed:  false,
					Message: "El catálogo de Trakt no está disponible temporalmente (timeout o error de red); no se puede certificar la ausencia ni unión de temporadas.",
				},
			},
		}, server, err
	}
	if err != nil {
		return nil, server, err
	}
	suggestion := suggestEpisodeBlock(sourceCat.Episodes, targetCat.Episodes, season, episode, sourceCat, targetCat)
	matchedEpisodes := 0
	if suggestion != nil {
		matchedEpisodes = suggestion.SourceEnd - suggestion.SourceStart + 1
	}
	if (suggestion == nil || suggestion.MatchedByIDCount < matchedEpisodes) && client != nil && targetCat != nil && targetCat.ShowID != "" {
		enrichTargetTranslations(catalogCtx, client, targetCat, sourceCat.Episodes, season)
		suggestion = suggestEpisodeBlock(sourceCat.Episodes, targetCat.Episodes, season, episode, sourceCat, targetCat)
	}
	return suggestion, server, nil
}

func enrichTargetTranslations(ctx context.Context, client *gotrakt.Client, targetCat *EpisodeCatalog, sourceEpisodes []catalogEpisode, season int) {
	if client == nil || targetCat == nil || targetCat.ShowID == "" {
		return
	}
	hasSourceTitles := false
	for _, ep := range sourceEpisodes {
		if ep.Season == season && (ep.Title != "" || ep.OriginalTitle != "" || len(ep.ComparisonTitles) > 0) {
			hasSourceTitles = true
			break
		}
	}
	if !hasSourceTitles {
		return
	}

	count := 0
	for i := range targetCat.Episodes {
		ep := &targetCat.Episodes[i]
		if ep.Number <= 0 || ep.Season < 0 {
			continue
		}
		if len(ep.ComparisonTitles) > 1 {
			continue
		}
		if count >= 40 {
			break
		}
		count++
		translations, _, err := client.Shows.GetEpisodeTranslations(ctx, targetCat.ShowID, ep.Season, ep.Number)
		if err == nil && len(translations) > 0 {
			if ep.ComparisonTitles == nil {
				ep.ComparisonTitles = make(map[string]string)
			}
			for _, tr := range translations {
				if tr != nil && tr.Title != "" && tr.Language != "" {
					ep.ComparisonTitles[strings.ToLower(tr.Language)] = tr.Title
				}
			}
		}
	}
}

// SuggestReviewEpisodes analyzes an existing Trakt review. It only reads remote
// catalogs and stores a proposal; accepting it remains a separate user action.
func (d *Dispatcher) SuggestReviewEpisodes(ctx context.Context, item *model.OutboxItem, review *model.ReviewItem) (bool, error) {
	if item == nil || review == nil || review.TargetProvider != "trakt" || review.Status != "pending" || review.UserID != item.UserID {
		return false, errors.New("a pending Trakt review belonging to the source user is required")
	}
	settings, err := d.db.GetSyncSettings(ctx, item.UserID)
	if err != nil || settings == nil || !settings.TraktEpisodeSuggestions {
		return false, errors.New("Trakt episode suggestions are disabled")
	}
	auth, err := d.db.GetTrackerAuth(ctx, item.UserID, "trakt")
	if err != nil || auth == nil || !auth.IsEnabled || strings.TrimSpace(auth.ClientID) == "" {
		return false, errors.New("an active Trakt connection is required")
	}
	targetID := strings.TrimSpace(review.CandidateTargetID)
	if targetID == "" {
		targetID = strings.TrimSpace(review.TargetID)
	}
	ids := gotrakt.IDs{}
	if !setTraktTargetID(&ids, targetID) {
		return false, errors.New("the review has no Trakt candidate")
	}
	opts := append([]gotrakt.ClientOption{gotrakt.WithHTTPClient(d.httpClient)}, d.clientOpts...)
	client := gotrakt.NewClient(auth.ClientID, opts...)
	suggestion, server, err := d.readEpisodeSuggestionFor(ctx, client, item, ids, review.Season, review.Episode)
	if suggestion != nil && (suggestion.Verification == "unavailable" || errors.Is(err, ErrCatalogUnavailable)) {
		_ = d.db.SetReviewEpisodeSuggestion(ctx, review, suggestion, server)
		return false, err
	}
	if err != nil || suggestion == nil {
		return false, err
	}
	if err := d.db.SetReviewEpisodeSuggestion(ctx, review, suggestion, server); err != nil {
		return false, err
	}
	return true, nil
}

func suggestionSourceIdentity(item *model.OutboxItem) (string, string) {
	provider, id, ok := strings.Cut(strings.TrimSpace(item.MediaItemID), ":")
	if ok && id != "" {
		switch strings.ToLower(provider) {
		case "tvdb", "tmdb", "imdb", "anidb", "mal", "anilist", "simkl":
			return strings.ToLower(provider), id
		case "myanimelist":
			return "mal", id
		}
	}
	if strings.TrimSpace(item.SeriesTitle) != "" {
		return "title", strings.TrimSpace(item.SeriesTitle)
	}
	return "unknown", "unknown"
}

// Backfill starts at the accepted destination block, not episode one of the
// merged destination season. When an override maps 1:1 within the same season
// without shifting episode numbers (e.g. S1E5- -> S1E5-), backfill starts at 1.
func (d *Dispatcher) acceptedBackfillStart(ctx context.Context, source *model.OutboxItem) (int, error) {
	res, err := d.db.ResolveOverrideForItem(ctx, source.UserID, source.MediaItemID, source.SeriesTitle, "trakt", source.MediaType, source.SeasonNumber, source.EpisodeNumber)
	if err != nil || !res.Matched || res.Action == "skip" || database.IsIdentityOnlyOverride(res.Rule) {
		return 1, err
	}
	epRes, matched := database.ResolveOverrideEpisode(res.Rule, res.Rule.SrcStart)
	start := res.Rule.SrcStart
	if matched && epRes.Action != "skip" && epRes.MappedEpisode > 0 {
		start = epRes.MappedEpisode
	}
	sameSeason := epRes.TargetSeason == nil || *epRes.TargetSeason == source.SeasonNumber
	if sameSeason && start == res.Rule.SrcStart {
		return 1, nil
	}
	if start < 1 {
		start = 1
	}
	return start, nil
}

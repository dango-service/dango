package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	"github.com/google/uuid"
)

var errRatingIdentityConflict = errors.New("library catalog IDs conflict with the media mapping; review the item's IDs before rating it")

type explicitSourceRatingKey struct{}

// Validate before any combined progress/rating request changes local or remote
// state, so conflicting catalog identities leave the entire request untouched.
func (s *Server) validateLibraryRatingIdentity(entry *model.LibraryEntry) error {
	if entry == nil || s.mappingsSvc == nil || entry.MediaType != "anime" && !model.IsReadingMediaType(entry.MediaType) {
		return nil
	}
	aniID, malID := 0, 0
	if entry.AniListID != nil {
		aniID = *entry.AniListID
	}
	if entry.MALID != nil {
		malID = *entry.MALID
	}
	mapped := s.mappingsSvc.FindByAniListForType(aniID, entry.MediaType)
	if mapped == nil && aniID > 0 {
		// AniList IDs are globally unique across anime and manga; an opposite-family
		// hit on aniID indicates an invalid catalog ID on this library entry.
		if cross := s.mappingsSvc.FindByAniList(aniID); cross != nil && cross.Type != "" && model.IsReadingMediaType(cross.Type) != model.IsReadingMediaType(entry.MediaType) {
			return errRatingIdentityConflict
		}
	}
	if mapped == nil && malID > 0 {
		mapped = s.mappingsSvc.FindByMALForType(malID, entry.MediaType)
	}
	if mapped != nil && ((aniID > 0 && mapped.AniListID > 0 && aniID != mapped.AniListID) || (malID > 0 && mapped.MALID > 0 && malID != mapped.MALID) || mapped.Type != "" && model.IsReadingMediaType(mapped.Type) != model.IsReadingMediaType(entry.MediaType)) {
		return errRatingIdentityConflict
	}
	return nil
}

// Rating tasks deliberately contain no playback correction. A personal score
// cannot express an intention to complete, resume, or reset a title.
func (s *Server) enqueueLibraryRating(ctx context.Context, userID string, entry *model.LibraryEntry, score float64, source string, requireCompleted bool, allowedTrackers ...[]string) ([]string, error) {
	queued, _, err := s.enqueueLibraryRatingWithDiagnostics(ctx, userID, entry, score, source, requireCompleted, allowedTrackers...)
	return queued, err
}

func (s *Server) enqueueLibraryRatingWithDiagnostics(ctx context.Context, userID string, entry *model.LibraryEntry, score float64, source string, requireCompleted bool, allowedTrackers ...[]string) ([]string, map[string]string, error) {
	queued := []string{}
	diag := make(map[string]string)
	if entry == nil || entry.UserID != "" && entry.UserID != userID {
		return queued, diag, errors.New("rating needs a library entry belonging to this user")
	}
	if !validLibraryScore(score) {
		return queued, diag, errors.New("score must be between 0 and 10 with at most one decimal place")
	}
	if err := s.validateLibraryRatingIdentity(entry); err != nil {
		return queued, diag, err
	}
	groupID := uuid.NewString()
	if (strings.HasPrefix(source, "library-rating") || ctx.Value(explicitSourceRatingKey{}) == true) && entry.ID != "" {
		if _, err := s.db.RecordExplicitRatingEdit(ctx, userID, entry.ID, groupID, score); err != nil {
			return queued, diag, err
		}
	}
	reading := model.IsReadingMediaType(entry.MediaType)
	kind := strings.ToLower(entry.MediaType)
	if reading {
		kind = "manga"
	} else if kind == "series" {
		kind = "show"
	}
	if kind != "anime" && kind != "manga" && kind != "show" && kind != "movie" {
		return queued, diag, nil
	}
	aniID, malID, simklID := 0, 0, ""
	traktNativeID := ""
	traktLookupID := libraryRatingScreenIdentity(entry)
	if entry.AniListID != nil {
		aniID = *entry.AniListID
	}
	if entry.MALID != nil {
		malID = *entry.MALID
	}
	if (kind == "anime" || reading) && s.mappingsSvc != nil {
		mapped := s.mappingsSvc.FindByAniListForType(aniID, entry.MediaType)
		if mapped == nil && malID > 0 {
			mapped = s.mappingsSvc.FindByMALForType(malID, entry.MediaType)
		}
		if mapped != nil && model.IsReadingMediaType(mapped.Type) == reading {
			if aniID == 0 {
				aniID = mapped.AniListID
			}
			if malID == 0 {
				malID = mapped.MALID
			}
			if id, _, ok := mapped.FindTarget("simkl", 1); ok {
				simklID = id
			}
			if id, _, ok := mapped.FindTarget("trakt", 1); ok && id != "" {
				traktNativeID = "trakt:" + id
			}
			if kind == "anime" && traktLookupID == "" {
				traktLookupID = libraryRatingScreenIdentity(&model.LibraryEntry{
					TVDBID: &mapped.TVDBID, TMDBID: &mapped.TMDBID, IMDBID: &mapped.IMDbID,
				})
			}
		}
	}
	trackers, err := s.db.GetTrackersByUserID(ctx, userID)
	if err != nil {
		return queued, diag, err
	}
	for _, trk := range trackers {
		name := strings.ToLower(strings.TrimSpace(trk.Tracker))
		if name == "" {
			continue
		}
		if !trk.IsEnabled {
			diag[name] = "disabled"
			continue
		}
		if !s.trackerSupportsMediaType(trk, kind) {
			if reading && !trk.SyncManga {
				diag[name] = "reading_disabled"
			} else if (kind == "anime" && !trk.SyncAnime) || ((kind == "show" || kind == "movie") && !trk.SyncShows) {
				diag[name] = "sync_type_disabled"
			} else {
				diag[name] = "unsupported_media_type"
			}
			continue
		}
		if (name == "simkl" || name == "trakt") && strings.TrimSpace(trk.ClientID) == "" {
			diag[name] = "missing_client_id"
		}
	}
	sourceID := ""
	if kind == "anime" || reading {
		if aniID > 0 {
			sourceID = fmt.Sprintf("anilist:%d", aniID)
		} else if malID > 0 {
			sourceID = fmt.Sprintf("mal:%d", malID)
		}
	} else {
		sourceID = traktLookupID
	}
	if sourceID == "" && entry.ID != "" {
		for _, trk := range trackers {
			bound, err := s.db.ExplicitRatingBinding(ctx, userID, trk.Tracker, kind, entry.ID)
			if err != nil {
				return queued, diag, err
			}
			if bound != nil {
				sourceID = "library:" + entry.ID
				break
			}
		}
	}
	if sourceID == "" {
		for _, trk := range trackers {
			name := strings.ToLower(strings.TrimSpace(trk.Tracker))
			if diag[name] == "" {
				diag[name] = "missing_id"
			}
		}
		return queued, diag, nil
	}
	enabled, _ := s.enabledTrackerNames(trackers, kind)
	beforeSource := ""
	if entry.ID != "" {
		beforeSource, err = s.db.LibraryRatingSource(ctx, userID, entry.ID)
		if err != nil {
			return queued, diag, err
		}
	}
	afterSource := beforeSource
	if strings.HasPrefix(source, "library-rating") {
		afterSource = "dango"
	}
	for _, provider := range []string{"plex", "jellyfin"} {
		if strings.HasPrefix(source, provider+"-rating:") {
			afterSource = provider
		}
	}
	reg := s.ProviderRegistry()
	for _, tracker := range enabled {
		if len(allowedTrackers) > 0 && !ratingTrackerAllowed(tracker, allowedTrackers[0]) {
			continue
		}
		canonicalTracker := strings.ToLower(strings.TrimSpace(tracker))
		if reg != nil {
			if mod, ok := reg.GetTracker(tracker); ok {
				desc := mod.Describe()
				canonicalTracker = desc.ID
				if !desc.Capabilities.SupportsRatings {
					diag[canonicalTracker] = "unsupported_ratings"
					continue
				}
				mt := contracts.MediaType(kind)
				if reading {
					if !desc.Capabilities.SupportsMediaType(contracts.MediaTypeManga) && !desc.Capabilities.SupportsMediaType(contracts.MediaTypeNovel) {
						diag[canonicalTracker] = "unsupported_media_type"
						continue
					}
				} else if !desc.Capabilities.SupportsMediaType(mt) {
					diag[canonicalTracker] = "unsupported_media_type"
					continue
				}
			}
		}
		targetID := "unmapped"
		var explicitBinding *model.RatingGroup
		if entry.ID != "" {
			var err error
			explicitBinding, err = s.db.ExplicitRatingBinding(ctx, userID, canonicalTracker, kind, entry.ID)
			if err != nil {
				return queued, diag, err
			}
		}
		if explicitBinding != nil {
			targetID = explicitBinding.TargetID
		} else {
			switch canonicalTracker {
			case "anilist":
				if (kind != "anime" && !reading) || aniID <= 0 {
					diag[canonicalTracker] = "missing_id"
					continue
				}
				targetID = fmt.Sprintf("anilist:%d", aniID)
			case "myanimelist", "mal":
				if (kind != "anime" && !reading) || malID <= 0 {
					diag[strings.ToLower(strings.TrimSpace(tracker))] = "missing_id"
					continue
				}
				targetID = fmt.Sprintf("mal:%d", malID)
			case "simkl":
				if reading {
					diag[canonicalTracker] = "unsupported_media_type"
					continue
				}
				if simklID != "" {
					targetID = "simkl:" + simklID
				} else if (kind == "anime" && aniID == 0 && malID == 0) || (kind != "anime" && traktLookupID == "") {
					// Local rating parts have no catalog identity Simkl can resolve.
					diag[canonicalTracker] = "missing_id"
					continue
				}
			case "trakt":
				if traktNativeID != "" {
					targetID = traktNativeID
					break
				}
				if traktLookupID == "" && (kind == "anime" || kind == "show" || kind == "movie") {
					diag[canonicalTracker] = "missing_id"
					continue
				}
				if kind == "anime" {
					// Preserve the anime identity as the source, and carry an exact
					// screen-catalog ID for Trakt's show-rating lookup without
					// changing the episode coordinates.
					if traktLookupID == "" {
						diag[canonicalTracker] = "missing_id"
						continue
					}
					targetID = traktLookupID
				} else if kind != "show" && kind != "movie" {
					diag[canonicalTracker] = "unsupported_media_type"
					continue
				}
			default:
				if reg == nil {
					continue
				}
				if _, ok := reg.GetTracker(tracker); !ok {
					continue
				}
				targetID = sourceID
			}
		}
		task := &model.OutboxItem{ID: uuid.NewString(), IdempotencyKey: source + ":" + userID + ":" + groupID,
			UserID: userID, Tracker: tracker, MediaType: "rate_" + kind, MediaItemID: sourceID,
			TargetMediaID: targetID, SeriesTitle: entry.Title, SeasonNumber: 1}
		if entry.Year != nil {
			task.Year = *entry.Year
		}
		if err := s.db.SaveRatingChange(ctx, task.ID, score, requireCompleted); err != nil {
			return queued, diag, err
		}
		if entry.ID != "" && !strings.HasPrefix(source, "group-rating:") {
			if err := s.db.SaveLibraryRatingEdit(ctx, task.ID, groupID, entry.ID, entry.Score); err != nil {
				return queued, diag, err
			}
			if err := s.db.SaveRatingSource(ctx, task.ID, beforeSource, afterSource); err != nil {
				return queued, diag, err
			}
		}
		// Known native groups can offer a conditional choice immediately. The
		// provider still rechecks the actual target and remote score before writing.
		if entry.ID != "" {
			bound, err := s.db.KnownRatingBinding(ctx, userID, canonicalTracker, kind, entry.ID)
			if err != nil {
				return queued, diag, err
			}
			if bound != nil {
				probe := *task
				probe.TargetMediaID = bound.TargetID
				var normalize func(float64) float64
				if reg != nil {
					if mod, ok := reg.GetTracker(canonicalTracker); ok {
						if provider, ok := mod.(contracts.RatingPolicyProvider); ok {
							normalize = provider.NormalizeRating
						}
					}
				}
				decision, err := s.db.PlanRating(ctx, &probe, score, bound.RemoteScore, normalize)
				if err != nil {
					return queued, diag, err
				}
				if decision.Review {
					task.Status = "review"
				}
			}
		}
		if err := s.outboxRepo.Enqueue(ctx, task); err != nil {
			return queued, diag, err
		}
		diag[strings.ToLower(strings.TrimSpace(tracker))] = "queued"
		queued = append(queued, tracker)
	}
	return queued, diag, nil
}

func libraryRatingScreenIdentity(entry *model.LibraryEntry) string {
	for _, candidate := range []struct {
		prefix string
		id     *string
	}{{"imdb", entry.IMDBID}, {"tvdb", entry.TVDBID}, {"tmdb", entry.TMDBID}} {
		if candidate.id != nil && strings.TrimSpace(*candidate.id) != "" {
			return candidate.prefix + ":" + strings.TrimSpace(*candidate.id)
		}
	}
	return ""
}

func ratingTrackerAllowed(tracker string, allowed []string) bool {
	for _, candidate := range allowed {
		if candidate == tracker || candidate == "mal" && tracker == "myanimelist" || candidate == "myanimelist" && tracker == "mal" {
			return true
		}
	}
	return false
}

func validLibraryScore(score float64) bool {
	return !math.IsNaN(score) && !math.IsInf(score, 0) && score >= 0 && score <= 10 && math.Abs(score*10-math.Round(score*10)) < 1e-8
}

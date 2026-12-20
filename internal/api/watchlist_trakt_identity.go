package api

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/catalog"
	"github.com/dango-service/dango/internal/providers/contracts"
	gotrakt "github.com/dango-service/go-trakt"
)

func isWatchlistAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "401") ||
		strings.Contains(msg, "unauthorized") ||
		strings.Contains(msg, "invalid_token") ||
		strings.Contains(msg, "invalid_grant") ||
		strings.Contains(msg, "invalid url") ||
		strings.Contains(msg, "token expired") ||
		strings.Contains(msg, "has expired")
}

func (s *Server) prepareWatchlistTrackerToken(ctx context.Context, user, tracker string, e *model.WatchlistImportEntry) (*model.TrackerAuth, string, bool, error) {
	auth, err := s.db.GetTrackerAuth(ctx, user, tracker)
	if err != nil {
		return nil, "", false, err
	}
	if auth == nil || !auth.IsEnabled || !s.trackerSupportsMediaType(*auth, e.MediaType) || auth.ClientID == "" || auth.AccessToken == "" {
		return nil, "", false, nil
	}
	if strings.TrimSpace(auth.AuthError) != "" {
		e.Diagnostics = append(e.Diagnostics, tracker+": "+strings.TrimSpace(auth.AuthError))
		return nil, "", false, nil
	}
	if auth.ExpiresAt != nil && time.Now().After(*auth.ExpiresAt) && strings.TrimSpace(auth.RefreshToken) != "" {
		if mod, ok := s.ProviderRegistry().GetTracker(tracker); ok {
			if binding, bindErr := s.buildTrackerAccountBinding(ctx, tracker, tracker, user); bindErr == nil {
				if _, refreshErr := mod.OpenAccount(ctx, binding); refreshErr != nil {
					s.recordWatchlistTrackerLookupError(ctx, auth, tracker, e, refreshErr)
					return nil, "", false, nil
				}
				if fresh, loadErr := s.db.GetTrackerAuth(ctx, user, tracker); loadErr == nil && fresh != nil {
					auth = fresh
				}
			}
		}
	}
	token, err := crypto.Decrypt(auth.AccessToken, s.encKey)
	if err != nil {
		return nil, "", false, err
	}
	return auth, token, true, nil
}

func (s *Server) recordWatchlistTrackerLookupError(ctx context.Context, auth *model.TrackerAuth, tracker string, e *model.WatchlistImportEntry, err error) {
	if err == nil {
		return
	}
	if auth != nil && isWatchlistAuthError(err) {
		auth.AuthError = err.Error()
		_ = s.db.UpsertTrackerAuth(ctx, auth)
	}
	e.Diagnostics = append(e.Diagnostics, tracker+": "+err.Error())
}

// Resolve only external identities, never a localized title similarity.
func (s *Server) enrichWatchlistTraktIdentity(ctx context.Context, user string, e *model.WatchlistImportEntry, source contracts.WatchlistEntry) error {
	wanted := false
	for _, name := range e.RequestedTrackers {
		wanted = wanted || name == "trakt"
	}
	if !wanted {
		return nil
	}
	for _, id := range e.IDs {
		if id.Provider == "trakt" {
			return nil
		}
	}
	auth, token, ok, err := s.prepareWatchlistTrackerToken(ctx, user, "trakt", e)
	if err != nil || !ok {
		return err
	}
	client := gotrakt.NewClient(auth.ClientID, gotrakt.WithToken(token), gotrakt.WithHTTPClient(s.liveHTTPClient()))
	expected := "show"
	if e.MediaType == "movie" || source.MediaType == contracts.MediaTypeMovie {
		expected = "movie"
	}
	for _, identity := range source.ProviderIDs {
		provider := strings.ToLower(identity.Provider)
		if provider != "tvdb" && provider != "tmdb" && provider != "imdb" {
			continue
		}
		if expected == "movie" && provider == "tvdb" {
			continue
		}
		found, _, err := client.Search.FindByExternalID(ctx, provider, identity.ID, gotrakt.WithSearchType(expected), gotrakt.WithSearchExtended(expected == "show"))
		if err != nil {
			s.recordWatchlistTrackerLookupError(ctx, auth, "trakt", e, err)
			return nil
		}
		target := 0
		anime := false
		for _, candidate := range found {
			if candidate == nil || candidate.Type != expected {
				continue
			}
			id := 0
			if expected == "show" && candidate.Show != nil {
				id = candidate.Show.IDs.Trakt
				anime = anime || catalog.TraktSeriesIsAnime(candidate.Show)
			}
			if expected == "movie" && candidate.Movie != nil {
				id = candidate.Movie.IDs.Trakt
			}
			if id <= 0 {
				continue
			}
			if target > 0 && target != id {
				e.ReviewReason = "Conflicting Trakt identities for this watchlist title"
				return nil
			}
			target = id
		}
		if target > 0 {
			if anime && e.MediaType == "show" {
				if err := s.db.RecordAnimeSeries(ctx, user, provider+":"+identity.ID); err != nil {
					return err
				}
			}
			e.IDs = append(e.IDs, model.CatalogIdentity{Provider: "trakt", ID: strconv.Itoa(target)})
			return nil
		}
	}
	return nil
}

package api

import (
	"context"
	"net/url"
	"strconv"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/catalog"
	"github.com/dango-service/dango/internal/providers/contracts"
	gosimkl "github.com/dango-service/go-simkl"
)

func (s *Server) enrichWatchlistSimklIdentity(ctx context.Context, user string, e *model.WatchlistImportEntry, source contracts.WatchlistEntry) error {
	if e.MediaType == "anime" {
		return nil
	}
	wanted := false
	for _, name := range e.RequestedTrackers {
		wanted = wanted || name == "simkl"
	}
	if !wanted {
		return nil
	}
	for _, id := range e.IDs {
		if id.Provider == "simkl" {
			return nil
		}
	}
	auth, token, ok, err := s.prepareWatchlistTrackerToken(ctx, user, "simkl", e)
	if err != nil || !ok {
		return err
	}
	client := gosimkl.NewClient(auth.ClientID, gosimkl.WithToken(token), gosimkl.WithHTTPClient(s.liveHTTPClient()))
	for _, identity := range source.ProviderIDs {
		if identity.Provider != "tvdb" && identity.Provider != "tmdb" && identity.Provider != "imdb" {
			continue
		}
		if e.MediaType == "movie" && identity.Provider == "tvdb" {
			continue
		}
		found, _, err := client.Search.FindByExternalID(ctx, identity.Provider, identity.ID, func(params url.Values) {
			if identity.Provider == "tmdb" {
				params.Set("type", e.MediaType)
			}
		})
		if err != nil {
			s.recordWatchlistTrackerLookupError(ctx, auth, "simkl", e, err)
			return nil
		}
		if e.MediaType == "show" && catalog.SimklSeriesIsAnime(found) {
			if err := s.db.RecordAnimeSeries(ctx, user, identity.Provider+":"+identity.ID); err != nil {
				return err
			}
		}
		target := 0
		for _, candidate := range found {
			if candidate == nil {
				continue
			}
			matches := e.MediaType == "movie" && candidate.Type == "movie" || e.MediaType == "show" && (candidate.Type == "tv" || candidate.Type == "show")
			if !matches || candidate.IDs.PrimaryID() <= 0 {
				continue
			}
			if target > 0 && target != candidate.IDs.PrimaryID() {
				e.ReviewReason = "Conflicting Simkl identities for this watchlist title"
				return nil
			}
			target = candidate.IDs.PrimaryID()
		}
		if target > 0 {
			e.IDs = append(e.IDs, model.CatalogIdentity{Provider: "simkl", ID: strconv.Itoa(target)})
			return nil
		}
	}
	return nil
}

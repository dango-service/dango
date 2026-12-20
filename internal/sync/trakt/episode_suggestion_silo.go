package trakt

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	silomod "github.com/dango-service/dango/internal/providers/libraries/silo"
	siloconn "github.com/dango-service/go-silo"
)

func (d *Dispatcher) siloEpisodeCatalog(ctx context.Context, item *model.OutboxItem, obs *model.PlaybackObservation) (catalog *EpisodeCatalog, source string, retErr error) {
	defer func() { retErr = silomod.NormalizeReadError(retErr) }()
	const provider = "silo"
	parts := strings.SplitN(obs.SourceKey, ":", 5)
	if len(parts) != 5 {
		return nil, provider, fmt.Errorf("Silo source identity is incomplete")
	}
	profile, e := url.QueryUnescape(parts[2])
	if e != nil {
		return nil, provider, e
	}
	library, e := url.QueryUnescape(parts[3])
	if e != nil {
		return nil, provider, e
	}
	native, e := url.QueryUnescape(parts[4])
	if e != nil {
		return nil, provider, e
	}
	conn, e := d.db.GetConnectionByID(ctx, parts[1], item.UserID)
	if e != nil {
		return nil, provider, e
	}
	if conn == nil || !conn.IsActive || conn.ServerType != provider || conn.RemoteUserID != profile {
		return nil, provider, fmt.Errorf("Silo source connection or profile is unavailable")
	}
	token, e := crypto.Decrypt(conn.ServerToken, d.encKey)
	if e != nil {
		return nil, provider, e
	}
	client, e := siloconn.NewClient(conn.ServerURL, token, siloconn.WithProfile(profile), siloconn.WithHTTPClient(d.httpClient))
	if e != nil {
		return nil, provider, e
	}
	episode, e := client.Catalog.Item(ctx, native)
	if e != nil {
		return nil, provider, e
	}
	if episode.Type != "episode" || episode.SeriesID == "" || episode.Season == nil || episode.Episode == nil || *episode.Season != item.SeasonNumber || *episode.Episode != item.EpisodeNumber {
		return nil, provider, fmt.Errorf("Silo source episode coordinates could not be verified")
	}
	series, e := client.Catalog.Item(ctx, episode.SeriesID)
	if e != nil {
		return nil, provider, e
	}
	seasons, e := client.Catalog.Seasons(ctx, episode.SeriesID, library)
	if e != nil {
		return nil, provider, e
	}
	if len(seasons) > 50 {
		return nil, provider, fmt.Errorf("Silo source catalog exceeds the season query budget")
	}
	cat := &EpisodeCatalog{Provider: provider, ShowID: episode.SeriesID, ShowTitle: series.Title, Order: OrderUnknown, Coverage: CoveragePartial, CoverageReason: "local_library_subset", FetchedAt: time.Now().UTC(), Seasons: map[int]SeasonCoverage{}}
	for _, season := range seasons {
		episodes, e := client.Catalog.Episodes(ctx, episode.SeriesID, library, season.Number)
		if e != nil {
			return nil, provider, e
		}
		cat.Seasons[season.Number] = SeasonCoverage{SeasonNumber: season.Number, AvailableEpisodes: len(episodes), TotalSource: "observed_source_prefix"}
		for _, ep := range episodes {
			if ep.Season != season.Number || ep.Number < 1 {
				continue
			}
			cat.Episodes = append(cat.Episodes, catalogEpisode{Season: ep.Season, Number: ep.Number, Title: ep.Title, ComparisonTitles: map[string]string{"display": ep.Title}, IDs: map[string]string{"tvdb": ep.TVDB, "tmdb": ep.TMDB, "imdb": ep.IMDB}, Order: OrderUnknown, AiredDate: ep.Aired, DurationMs: int64(ep.Runtime) * 60000})
		}
	}
	cat.Episodes = sortedCatalog(cat.Episodes)
	return cat, provider, nil
}

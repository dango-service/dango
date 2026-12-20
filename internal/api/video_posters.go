package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var tvdbPosterPattern = regexp.MustCompile(`https://artworks\.thetvdb\.com/banners/v4/series/([0-9]+)/posters/[a-zA-Z0-9_-]+\.(?:jpg|jpeg|png|webp)`)
var imdbIDPattern = regexp.MustCompile(`^tt[0-9]+$`)
var moviePosterMeta = regexp.MustCompile(`(?i)<meta\s+(?:property|name)="(?:og:image|twitter:image)"\s+content="(https://(?:media\.themoviedb\.org|image\.tmdb\.org)/t/p/w[0-9]+/[a-zA-Z0-9_-]+\.(?:jpg|jpeg|png|webp))"`)

func positivePosterID(id string) bool {
	n, err := strconv.ParseUint(id, 10, 64)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == id
}

func tvmazePosters(ctx context.Context, client *http.Client, key, id string) []posterSource {
	if key == "thetvdb" && !positivePosterID(id) || key == "imdb" && !imdbIDPattern.MatchString(id) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := getPosterJSON(ctx, client, "https://api.tvmaze.com/lookup/shows?"+key+"="+id)
	if err != nil {
		return nil
	}
	var show struct {
		Externals struct {
			TVDB int    `json:"thetvdb"`
			IMDb string `json:"imdb"`
		}
		Image struct{ Original, Medium string }
	}
	if json.Unmarshal(raw, &show) != nil || key == "thetvdb" && strconv.Itoa(show.Externals.TVDB) != id || key == "imdb" && show.Externals.IMDb != id {
		return nil
	}
	var sources []posterSource
	for _, u := range []string{show.Image.Medium, show.Image.Original} {
		if strings.HasPrefix(u, "https://static.tvmaze.com/uploads/images/") {
			sources = append(sources, posterSource{URL: u, Provider: "TVmaze"})
		}
	}
	return sources
}

// Only accept poster artwork embedded in an exact catalog record. TVDB
// includes cast and related works on the same page, each under its own ID.
func tvdbSeriesPosters(ctx context.Context, client *http.Client, id string) []posterSource {
	if !positivePosterID(id) {
		return nil
	}
	page := posterCatalogPage(ctx, client, "https://thetvdb.com/dereferrer/series/"+id)
	var sources []posterSource
	for _, m := range tvdbPosterPattern.FindAllSubmatch(page, -1) {
		if string(m[1]) == id {
			sources = append(sources, posterSource{URL: string(m[0]), Provider: "TheTVDB"})
			break
		}
	}
	return sources
}

func tmdbPosters(ctx context.Context, client *http.Client, kind, id string) []posterSource {
	if (kind != "movie" && kind != "tv") || !positivePosterID(id) {
		return nil
	}
	page := posterCatalogPage(ctx, client, "https://www.themoviedb.org/"+kind+"/"+id)
	if m := moviePosterMeta.FindSubmatch(page); len(m) > 0 {
		return []posterSource{{URL: string(m[1]), Provider: "TMDB"}}
	}
	return nil
}

func cinemetaPosters(ctx context.Context, client *http.Client, kind, imdbID string) []posterSource {
	if (kind != "movie" && kind != "series") || !imdbIDPattern.MatchString(imdbID) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := getPosterJSON(ctx, client, "https://v3-cinemeta.strem.io/meta/"+kind+"/"+imdbID+".json")
	if err != nil {
		return nil
	}
	var payload struct {
		Meta struct {
			IMDbID string `json:"imdb_id"`
			ID     string `json:"id"`
			Poster string `json:"poster"`
		} `json:"meta"`
	}
	if json.Unmarshal(raw, &payload) != nil || !isAbsoluteHTTPURL(payload.Meta.Poster) {
		return nil
	}
	if payload.Meta.IMDbID != "" && payload.Meta.IMDbID != imdbID {
		return nil
	}
	if payload.Meta.IMDbID == "" && payload.Meta.ID != "" && payload.Meta.ID != imdbID {
		return nil
	}
	return []posterSource{{URL: payload.Meta.Poster, Provider: "Cinemeta"}}
}

func cinemetaSearchPosters(ctx context.Context, client *http.Client, kind string, titles []string, threshold int) []posterSource {
	if (kind != "movie" && kind != "series") || threshold < 0 || client == nil {
		return nil
	}
	mediaType := "movie"
	if kind == "series" {
		mediaType = "show"
	}
	seen := make(map[string]struct{}, len(titles))
	for _, title := range titles {
		title = strings.TrimSpace(title)
		if title == "" {
			continue
		}
		if _, ok := seen[strings.ToLower(title)]; ok {
			continue
		}
		seen[strings.ToLower(title)] = struct{}{}
		endpoint := "https://v3-cinemeta.strem.io/catalog/" + kind + "/top/search=" + url.PathEscape(title) + ".json"
		raw, err := getPosterJSON(ctx, client, endpoint)
		if err != nil {
			continue
		}
		var payload struct {
			Metas []struct {
				Name   string `json:"name"`
				Poster string `json:"poster"`
			} `json:"metas"`
		}
		if json.Unmarshal(raw, &payload) != nil {
			continue
		}
		bestScore := -1.0
		var best []posterSource
		for _, meta := range payload.Metas {
			if !isAbsoluteHTTPURL(meta.Poster) {
				continue
			}
			score := posterMatchScore(title, []string{meta.Name}, mediaType)
			if score*100 < float64(threshold) || score < bestScore {
				continue
			}
			bestScore = score
			best = []posterSource{{URL: meta.Poster, Provider: "Cinemeta"}}
		}
		if len(best) > 0 {
			return best
		}
	}
	return nil
}

func tvmazeSearchPosters(ctx context.Context, client *http.Client, titles []string, threshold int) []posterSource {
	if threshold < 0 || client == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(titles))
	for _, title := range titles {
		title = strings.TrimSpace(title)
		if title == "" {
			continue
		}
		if _, ok := seen[strings.ToLower(title)]; ok {
			continue
		}
		seen[strings.ToLower(title)] = struct{}{}
		raw, err := getPosterJSON(ctx, client, "https://api.tvmaze.com/search/shows?q="+url.QueryEscape(title))
		if err != nil {
			continue
		}
		var results []struct {
			Show struct {
				Name  string `json:"name"`
				Image struct {
					Medium   string `json:"medium"`
					Original string `json:"original"`
				} `json:"image"`
			} `json:"show"`
		}
		if json.Unmarshal(raw, &results) != nil {
			continue
		}
		bestScore := -1.0
		var best []posterSource
		for _, r := range results {
			score := posterMatchScore(title, []string{r.Show.Name}, "show")
			if score*100 < float64(threshold) || score < bestScore {
				continue
			}
			var urls []posterSource
			for _, u := range []string{r.Show.Image.Medium, r.Show.Image.Original} {
				if isAbsoluteHTTPURL(u) {
					urls = append(urls, posterSource{URL: u, Provider: "TVmaze"})
				}
			}
			if len(urls) > 0 {
				bestScore = score
				best = urls
			}
		}
		if len(best) > 0 {
			return best
		}
	}
	return nil
}

func posterCatalogPage(ctx context.Context, client *http.Client, endpoint string) []byte {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "Dango/1.0 (Media Poster Proxy)")
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	if resp.Request != nil {
		final := resp.Request.URL
		if final.Host != req.URL.Host || final.Scheme != "https" {
			return nil
		}
		if req.URL.Host == "www.themoviedb.org" && final.Path != req.URL.Path && !strings.HasPrefix(final.Path, fmt.Sprintf("%s-", req.URL.Path)) {
			return nil
		}
	}
	const limit = 2 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return nil
	}
	return body
}

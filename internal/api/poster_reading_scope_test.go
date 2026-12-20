package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestReadingPosterUsesExactOfficialMALRecord(t *testing.T) {
	server, db, user, _ := setupTestServer(t)
	defer db.Close()
	if err := db.UpsertTrackerAuth(context.Background(), &model.TrackerAuth{ID: "poster-mal", UserID: user.ID, Tracker: "myanimelist", ClientID: "fixture", IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	format := "novel"
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v2/manga/162032" || req.Header.Get("X-MAL-CLIENT-ID") != "fixture" {
			t.Fatalf("unexpected official MAL request: %s", req.URL)
		}
		body := fmt.Sprintf(`{"id":162032,"media_type":%q,"main_picture":{"large":"https://covers.test/novel.jpg"}}`, format)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	if sources := server.imageFromOfficialMAL(context.Background(), client, 162032, "novel", user.ID); len(sources) == 0 || sources[0].URL != "https://covers.test/novel.jpg" {
		t.Fatalf("expected official novel cover: %+v", sources)
	}
	format = "manga"
	if sources := server.imageFromOfficialMAL(context.Background(), client, 162032, "novel", user.ID); len(sources) != 0 {
		t.Fatalf("comic cover accepted for novel: %+v", sources)
	}
}

func TestReadingPosterUsesCorrectCatalogScope(t *testing.T) {
	for _, mediaType := range []string{"anime", "manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter", "light_novel", "one_shot", " MANGA "} {
		for _, provider := range []string{"anilist_id", "mal_id", "mal_search"} {
			t.Run(mediaType+"/"+provider, func(t *testing.T) {
				resource, remoteType := "manga", "MANGA"
				format := "MANGA"
				if strings.EqualFold(strings.TrimSpace(mediaType), "novel") || mediaType == "light_novel" {
					format = "NOVEL"
				}
				if mediaType == "anime" {
					resource, remoteType = "anime", "ANIME"
				}
				image := testPosterJPEG(t)
				metadataReads, imageReads := 0, 0
				client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					response := func(contentType string, body []byte) *http.Response {
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(bytes.NewReader(body))}
					}
					switch req.URL.Host {
					case "graphql.anilist.co":
						if provider != "anilist_id" {
							t.Errorf("unexpected AniList fallback for %s", provider)
							return nil, fmt.Errorf("unexpected AniList request")
						}
						metadataReads++
						body := fmt.Sprintf(`{"data":{"Media":{"id":123,"type":%q,"format":%q,"coverImage":{"large":"https://covers.test/image.jpg"}}}}`, remoteType, format)
						return response("application/json", []byte(body)), nil
					case "api.jikan.moe":
						metadataReads++
						expectedPath := "/v4/" + resource
						if provider == "mal_id" {
							expectedPath += "/456"
						}
						if req.URL.Path != expectedPath {
							t.Errorf("poster lookup used %q, want %q", req.URL.Path, expectedPath)
							return nil, fmt.Errorf("wrong catalog namespace")
						}
						body := fmt.Sprintf(`{"title":"Fixture","type":%q,"images":{"jpg":{"image_url":"https://covers.test/image.jpg"}}}`, format)
						if provider == "mal_search" {
							if req.URL.Query().Get("q") != "Fixture" {
								t.Errorf("unexpected search query: %s", req.URL.RawQuery)
							}
							body = "[" + body + "]"
						}
						return response("application/json", []byte(`{"data":`+body+`}`)), nil
					case "covers.test":
						imageReads++
						return response("image/jpeg", image), nil
					default:
						return nil, fmt.Errorf("unexpected request: %s", req.URL.Host)
					}
				})}
				ids := posterIDs{}
				var titles []string
				switch provider {
				case "anilist_id":
					ids.AniList = 123
				case "mal_id":
					ids.MAL = 456
				case "mal_search":
					titles = []string{"Fixture"}
				}
				server := &Server{}
				data, contentType, _, err := server.resolvePosterImage(context.Background(), client, nil, ids, titles, mediaType, "")
				if err != nil || len(data) == 0 || !strings.HasPrefix(contentType, "image/") {
					t.Fatalf("poster not resolved: type=%q bytes=%d err=%v", contentType, len(data), err)
				}
				if metadataReads != 1 || imageReads != 1 {
					t.Fatalf("expected one exact catalog lookup and one image download, got %d and %d", metadataReads, imageReads)
				}
			})
		}
	}
}

func TestNovelPosterRejectsComicCoverEvenWhenTitleMatches(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Host {
		case "graphql.anilist.co":
			body = `{"data":{"Media":{"id":188249,"type":"MANGA","format":"MANGA","title":{"romaji":"Lord of Mysteries"},"coverImage":{"large":"https://covers.test/comic.jpg"}}}}`
		case "api.jikan.moe":
			body = `{"data":{"title":"Lord of Mysteries","type":"Manhwa","images":{"jpg":{"image_url":"https://covers.test/comic.jpg"}}}}`
		default:
			t.Fatalf("wrong-edition image was requested: %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	if got := imageFromAniListID(context.Background(), client, 188249, "novel"); len(got) != 0 {
		t.Fatalf("accepted comic as novel cover: %+v", got)
	}
	if got := imageFromJikan(context.Background(), client, 162032, "", "novel", 85); len(got) != 0 {
		t.Fatalf("accepted manhwa as novel cover: %+v", got)
	}
}

func TestLongPosterTitleFallbackChecksOriginalTitle(t *testing.T) {
	const title = "Sono Akuyaku Kizoku, Mama Heroine ga Sukisugiru ～Shinshi na Doryoku de Saikyou to nari Fuguu na Oshikyara Tasukemakuru～"
	const canonical = "Sono Akuyaku Kizoku, Mama Heroine ga Suki Sugiru: Shinshi na Doryoku de Saikyou to Nari Fuguu na Oshi Chara Tasukemakuru"
	const prefix = "Sono Akuyaku Kizoku"
	for _, provider := range []string{"anilist", "jikan"} {
		for _, mode := range []string{"correct_title", "prefix_only", "disabled_search", "cancelled"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				var queries []string
				client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					query := req.URL.Query().Get("q")
					if provider == "anilist" {
						var body struct {
							Variables struct {
								Search string `json:"search"`
								Type   string `json:"type"`
							} `json:"variables"`
						}
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							t.Fatal(err)
						}
						query = body.Variables.Search
						if body.Variables.Type != "MANGA" {
							t.Errorf("AniList search used %q instead of MANGA", body.Variables.Type)
						}
					}
					queries = append(queries, query)
					if len(queries) > 4 {
						t.Fatal("exceeded the four-query budget for this title")
					}
					items := "[]"
					if query == prefix {
						candidate := canonical
						if mode == "prefix_only" {
							candidate = prefix
						}
						if provider == "anilist" {
							items = fmt.Sprintf(`[{"id":186330,"type":"MANGA","title":{"romaji":%q},"coverImage":{"large":"https://covers.test/image.jpg"}}]`, candidate)
						} else {
							items = fmt.Sprintf(`[{"title":%q,"type":"Manga","images":{"jpg":{"image_url":"https://covers.test/image.jpg"}}}]`, candidate)
						}
					} else if query != title && query != "Sono Akuyaku Kizoku, Mama Heroine ga Sukisugiru" && query != "Sono Akuyaku Kizoku, Mama Heroine ga" {
						t.Errorf("unexpected query %q", query)
					}
					response := `{"data":` + items + `}`
					if provider == "anilist" {
						response = `{"data":{"Page":{"media":` + items + `}}}`
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response))}, nil
				})}
				threshold := 85
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if mode == "disabled_search" {
					threshold = -1
				}
				if mode == "cancelled" {
					cancel()
				}
				var sources []posterSource
				if provider == "anilist" {
					sources = imageFromAniList(ctx, client, title, "manga", threshold)
				} else {
					sources = imageFromJikan(ctx, client, 0, title, "manga", threshold)
				}
				if mode == "correct_title" && len(sources) != 1 {
					t.Fatalf("failed to find matching full title via shorter search: sources=%v, queries=%v", sources, queries)
				}
				if mode != "correct_title" && len(sources) != 0 {
					t.Fatalf("unexpected accepted source: %v", sources)
				}
				wantQueries := 4
				if mode == "disabled_search" || mode == "cancelled" {
					wantQueries = 0
				}
				if len(queries) != wantQueries {
					t.Fatalf("queries=%v, want %d requests", queries, wantQueries)
				}
			})
		}
	}
}

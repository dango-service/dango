package jellyfin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/dango-service/go-jellyfin"
)

func TestServiceGetFavoriteItems(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/Users/profile-2/Items" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		query := r.URL.Query()
		for key, want := range map[string]string{"filters": "IsFavorite", "includeItemTypes": "Series,Movie", "recursive": "true", "startIndex": "20", "limit": "10"} {
			if got := query.Get(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		if !strings.Contains(query.Get("fields"), "UserData") || !strings.Contains(query.Get("fields"), "ProviderIds") {
			t.Error("favorites query omitted watch state or provider IDs")
		}
		if r.Header.Get("X-Emby-Token") != "fixture-key" || !strings.Contains(r.Header.Get("Authorization"), `Client="favorites-test"`) {
			t.Error("SDK authentication or client options were not preserved")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jellyfin.QueryResult{StartIndex: 20, TotalRecordCount: 21, Items: []jellyfin.BaseItemDto{
			{ID: "series-1", Type: "Series", ProviderIds: jellyfin.ProviderIds{"Tvdb": "123"}, UserData: &jellyfin.UserItemDataDto{IsFavorite: true}},
		}})
	}))
	defer server.Close()
	service := NewService("favorites-test", jellyfin.WithHTTPClient(server.Client()))
	page, err := service.GetFavoriteItems(context.Background(), server.URL, "fixture-key", "profile-2", 20, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.StartIndex != 20 || page.TotalRecordCount != 21 || len(page.Items) != 1 || page.Items[0].ProviderIds.TVDB() != "123" || page.Items[0].UserData == nil || !page.Items[0].UserData.IsFavorite {
		t.Fatalf("unexpected favorites page: %+v", page)
	}
}

func TestServiceHasWatchActivityItemState(t *testing.T) {
	for _, tc := range []struct {
		name string
		data jellyfin.UserItemDataDto
		want bool
	}{
		{name: "unstarted"},
		{name: "played", data: jellyfin.UserItemDataDto{Played: true}, want: true},
		{name: "play count", data: jellyfin.UserItemDataDto{PlayCount: 1}, want: true},
		{name: "paused", data: jellyfin.UserItemDataDto{PlaybackPositionTicks: 1}, want: true},
		{name: "partial percentage", data: jellyfin.UserItemDataDto{PlayedPercentage: 0.1}, want: true},
		{name: "previous watch date", data: jellyfin.UserItemDataDto{LastPlayedDate: "2026-11-17T10:00:00Z"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := NewService("favorites-test")
			item := &jellyfin.BaseItemDto{ID: "movie-1", Type: "Movie", UserData: &tc.data}
			got, err := service.HasWatchActivity(context.Background(), "http://unused.invalid", "fixture", "profile-2", item)
			if err != nil || got != tc.want {
				t.Fatalf("HasWatchActivity = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestServiceHasWatchActivitySeries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		activity  *jellyfin.UserItemDataDto
		empty     bool
		missing   bool
		repeated  bool
		want      bool
		wantErr   string
		wantPages int
	}{
		{name: "all episodes unstarted", wantPages: 2},
		{name: "played second page", activity: &jellyfin.UserItemDataDto{Played: true}, want: true, wantPages: 2},
		{name: "paused second page", activity: &jellyfin.UserItemDataDto{PlaybackPositionTicks: 100}, want: true, wantPages: 2},
		{name: "partial percentage second page", activity: &jellyfin.UserItemDataDto{PlayedPercentage: 5}, want: true, wantPages: 2},
		{name: "previous watch date second page", activity: &jellyfin.UserItemDataDto{LastPlayedDate: "2026-11-17T10:00:00Z"}, want: true, wantPages: 2},
		{name: "empty unreleased series", empty: true, wantPages: 1},
		{name: "episode missing userdata", missing: true, wantErr: "episode watch state is missing", wantPages: 2},
		{name: "server ignores pagination", repeated: true, wantErr: "pagination", wantPages: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Method != http.MethodGet || r.URL.Path != "/Shows/series-1/Episodes" || r.URL.Query().Get("userId") != "profile-2" || r.URL.Query().Get("limit") != "100" {
					t.Errorf("unexpected episode request: %s %s", r.Method, r.URL)
				}
				if !strings.Contains(r.URL.Query().Get("fields"), "UserData") {
					t.Error("episode query omitted user data")
				}
				start, err := strconv.Atoi(r.URL.Query().Get("startIndex"))
				if err != nil || (start != 0 && start != 100) {
					t.Errorf("invalid episode start: %q", r.URL.Query().Get("startIndex"))
				}
				var episodes []jellyfin.BaseItemDto
				if !tc.empty {
					if tc.repeated {
						start = 0
					}
					count := 100
					if start > 0 {
						count = 1
					}
					for index := 0; index < count; index++ {
						episodes = append(episodes, jellyfin.BaseItemDto{ID: fmt.Sprintf("episode-%d", start+index), Type: "Episode", UserData: &jellyfin.UserItemDataDto{}})
					}
					if start > 0 {
						if tc.missing {
							episodes[0].UserData = nil
						} else if tc.activity != nil {
							episodes[0].UserData = tc.activity
						}
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(jellyfin.QueryResult{Items: episodes, TotalRecordCount: 101})
			}))
			defer server.Close()
			service := NewService("favorites-test", jellyfin.WithHTTPClient(server.Client()))
			got, err := service.HasWatchActivity(context.Background(), server.URL, "fixture", "profile-2", &jellyfin.BaseItemDto{ID: "series-1", Type: "Series", UserData: &jellyfin.UserItemDataDto{}})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("HasWatchActivity = %v, %v; want %v", got, err, tc.want)
			}
			if requests != tc.wantPages {
				t.Fatalf("requests = %d, want %d", requests, tc.wantPages)
			}
		})
	}
}

func TestServiceHasWatchActivityLastPlayedDateStopsEarly(t *testing.T) {
	for _, kind := range []string{"Movie", "Series", "Episode"} {
		t.Run(kind, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if kind != "Episode" {
					t.Error("title watch date should avoid episode requests")
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(jellyfin.QueryResult{Items: []jellyfin.BaseItemDto{
					{ID: "episode-1", UserData: &jellyfin.UserItemDataDto{LastPlayedDate: "2026-11-17T10:00:00Z"}},
					{ID: "episode-2"}, // Further state need not be examined once activity is established.
				}})
			}))
			defer server.Close()
			item := &jellyfin.BaseItemDto{ID: "title-1", Type: kind, UserData: &jellyfin.UserItemDataDto{LastPlayedDate: "2026-11-17T10:00:00Z"}}
			if kind == "Episode" {
				item.Type = "Series"
				item.UserData.LastPlayedDate = ""
			}
			service := NewService("favorites-test", jellyfin.WithHTTPClient(server.Client()))
			started, err := service.HasWatchActivity(context.Background(), server.URL, "fixture", "profile-2", item)
			if err != nil || !started {
				t.Fatalf("HasWatchActivity = %v, %v; want true", started, err)
			}
			wantRequests := 0
			if kind == "Episode" {
				wantRequests = 1
			}
			if requests != wantRequests {
				t.Fatalf("requests = %d, want %d", requests, wantRequests)
			}
		})
	}
}

func TestServiceFavoritesErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	service := NewService("favorites-test", jellyfin.WithHTTPClient(server.Client()))
	if _, err := service.GetFavoriteItems(context.Background(), server.URL, "fixture", "profile-2", 0, 100); err == nil {
		t.Error("favorites HTTP error was ignored")
	}
	if _, err := service.HasWatchActivity(context.Background(), server.URL, "fixture", "profile-2", &jellyfin.BaseItemDto{ID: "series", Type: "Series", UserData: &jellyfin.UserItemDataDto{}}); err == nil {
		t.Error("episodes HTTP error was ignored")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := service.GetFavoriteItems(ctx, server.URL, "fixture", "profile-2", 0, 100); !errors.Is(err, context.Canceled) {
		t.Fatalf("favorites error = %v, want context.Canceled", err)
	}
	if _, err := service.HasWatchActivity(ctx, server.URL, "fixture", "profile-2", &jellyfin.BaseItemDto{ID: "series", Type: "Series", UserData: &jellyfin.UserItemDataDto{}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("episodes error = %v, want context.Canceled", err)
	}
	for _, item := range []*jellyfin.BaseItemDto{nil, {ID: "movie", Type: "Movie"}, {ID: "series", Type: "Series"}, {ID: "season", Type: "Season", UserData: &jellyfin.UserItemDataDto{}}} {
		if _, err := service.HasWatchActivity(context.Background(), server.URL, "fixture", "profile-2", item); err == nil {
			t.Fatalf("missing or unsupported watch state was accepted: %+v", item)
		}
	}
	if _, err := service.HasWatchActivity(context.Background(), server.URL, "fixture", "", &jellyfin.BaseItemDto{ID: "movie", Type: "Movie", UserData: &jellyfin.UserItemDataDto{}}); err == nil {
		t.Error("watch state lookup without a selected profile was accepted")
	}
	for _, page := range [][2]int{{-1, 100}, {0, 0}} {
		if _, err := service.GetFavoriteItems(context.Background(), server.URL, "fixture", "profile-2", page[0], page[1]); err == nil {
			t.Errorf("invalid favorites page was accepted: %v", page)
		}
	}
}

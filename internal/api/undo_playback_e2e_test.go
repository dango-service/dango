package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
	trackersync "github.com/dango-service/dango/internal/sync"
)

type undoPlaybackRemote struct {
	rewatchMockTracker
	exists     bool
	writes     int
	failWrites int
}

func (m *undoPlaybackRemote) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(m.request)}
}

func (m *undoPlaybackRemote) request(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Host, "myanimelist") {
		if r.Method == http.MethodDelete {
			m.exists, m.writes = false, m.writes+1
			return watchlistResponse(r, `{}`), nil
		}
		if r.Method == http.MethodPatch {
			if m.failWrites > 0 {
				m.failWrites--
				m.writes++
				response := watchlistResponse(r, `{}`)
				response.StatusCode = http.StatusServiceUnavailable
				return response, nil
			}
			_ = r.ParseForm()
			m.exists, m.writes = true, m.writes+1
			if r.PostForm.Has("status") {
				m.status = r.PostForm.Get("status")
			}
			for key, target := range map[string]*int{"num_watched_episodes": &m.progress, "num_times_rewatched": &m.repeats} {
				if r.PostForm.Has(key) {
					*target, _ = strconv.Atoi(r.PostForm.Get(key))
				}
			}
			if r.PostForm.Has("is_rewatching") {
				m.rewatching = r.PostForm.Get("is_rewatching") == "true"
			}
			if r.PostForm.Has("start_date") {
				m.startedAt = r.PostForm.Get("start_date")
			}
			if r.PostForm.Has("finish_date") {
				m.finishedAt = r.PostForm.Get("finish_date")
			}
		}
		state := fmt.Sprintf(`{"status":%q,"num_episodes_watched":%d,"num_times_rewatched":%d,"is_rewatching":%t,"start_date":%q,"finish_date":%q}`, m.status, m.progress, m.repeats, m.rewatching, m.startedAt, m.finishedAt)
		if r.Method == http.MethodPatch {
			return watchlistResponse(r, state), nil
		}
		if !m.exists {
			state = "null"
		}
		return watchlistResponse(r, `{"id":20,"title":"Rewatch anime","status":"finished_airing","num_episodes":12,"my_list_status":`+state+`}`), nil
	}
	var request struct {
		Query     string          `json:"query"`
		Variables json.RawMessage `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		return nil, err
	}
	if strings.Contains(request.Query, "DeleteMediaListEntry") {
		m.exists, m.writes = false, m.writes+1
		return watchlistResponse(r, `{"data":{"DeleteMediaListEntry":{"deleted":true}}}`), nil
	}
	if strings.Contains(request.Query, "MediaList(") && !m.exists {
		return watchlistResponse(r, `{"data":{"MediaList":null}}`), nil
	}
	if strings.Contains(request.Query, "SaveMediaListEntry") {
		if m.failWrites > 0 {
			m.failWrites--
			m.writes++
			response := watchlistResponse(r, `{}`)
			response.StatusCode = http.StatusServiceUnavailable
			return response, nil
		}
		m.exists, m.writes = true, m.writes+1
	}
	encoded, _ := json.Marshal(request)
	r.Body = io.NopCloser(strings.NewReader(string(encoded)))
	return m.rewatchMockTracker.request(r)
}

func TestPlaybackUndoRestoresDatesCountersAndExplicitResync(t *testing.T) {
	for _, tracker := range []string{"anilist", "myanimelist"} {
		for _, mode := range []string{"completion", "episode_one_resync", "inherited_episode_resync", "creation", "later_finish_edit", "date_only"} {
			t.Run(tracker+"/"+mode, func(t *testing.T) {
				s, db, user, session := setupTestServer(t)
				defer db.Close()
				ctx := context.Background()
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				must(db.UpsertSyncSettings(ctx, &model.SyncSettings{UserID: user.ID, AutoComplete: true, AutoRewatch: true}))
				must(db.SaveSyncRules(ctx, user.ID, &model.SyncRules{StartedAt: true, FinishedAt: true, UpdateDatesOnRewatch: true, Repeats: true}))
				token, err := crypto.Encrypt("undo-token", s.encKey)
				must(err)
				must(db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "auth", UserID: user.ID, Tracker: tracker, AccessToken: token, ClientID: "client", IsEnabled: true, SyncAnime: true}))
				must(os.MkdirAll(filepath.Join(s.cfg.DataDir, "mappings"), 0755))
				must(os.WriteFile(filepath.Join(s.cfg.DataDir, "mappings", "anime_mapping.json"), []byte(`{"tvdb_show:200:s1":{"anilist:10":{"1-12":"1-12"},"mal:20":{"1-12":"1-12"}}}`), 0600))
				s.SetMappingsService(mappings.NewService(s.cfg.DataDir, nil))
				remote := &undoPlaybackRemote{rewatchMockTracker: rewatchMockTracker{status: "REPEATING", progress: 11, repeats: 2, rewatching: true, startedAt: "2026-10-01"}, exists: true}
				episode := 12
				if mode == "episode_one_resync" || mode == "inherited_episode_resync" || mode == "date_only" {
					remote.status, remote.progress, remote.rewatching = "COMPLETED", 12, false
					remote.startedAt, remote.finishedAt = "2026-01-01", "2026-01-15"
					if mode == "episode_one_resync" {
						episode = 1
					} else if mode == "inherited_episode_resync" {
						episode = 2
					}
				} else if mode == "creation" {
					remote.rewatchMockTracker, remote.exists, episode = rewatchMockTracker{}, false, 1
				}
				if tracker == "myanimelist" && remote.exists {
					remote.status = "watching"
					if mode == "episode_one_resync" || mode == "inherited_episode_resync" || mode == "date_only" {
						remote.status = "completed"
					}
				}
				beforeStatus, beforeProgress, beforeRepeats, beforeRewatching := remote.status, remote.progress, remote.repeats, remote.rewatching
				beforeStarted, beforeFinished := remote.startedAt, remote.finishedAt
				if remote.exists {
					localStatus, column, targetID := "REPEATING", "anilist_id", 10
					if !beforeRewatching {
						localStatus = "COMPLETED"
					}
					if tracker == "myanimelist" {
						column, targetID = "mal_id", 20
					}
					_, err := db.SQLDB().ExecContext(ctx, `INSERT INTO library_entries(id,user_id,media_type,title,status,progress,started_at,finished_at,repeats,rewatching,`+column+`) VALUES('library',?,'anime','Rewatch anime',?,?,?,?,?,?,?)`, user.ID, localStatus, beforeProgress, beforeStarted, beforeFinished, beforeRepeats, beforeRewatching, targetID)
					must(err)
				}
				s.SetHTTPClient(remote.client())
				dispatcher := trackersync.NewMultiDispatcher(db, s.encKey, remote.client(), nil, nil, nil, nil)
				dispatcher.SetMappingsService(s.mappingsSvc)
				observedAt := time.Date(2026, 11, 18, 20, 0, 0, 0, time.UTC)
				if mode == "inherited_episode_resync" {
					firstAt := observedAt.Add(-time.Hour)
					first := &model.OutboxItem{ID: "first-failed", IdempotencyKey: "plex:first-failed", UserID: user.ID, Tracker: tracker, MediaType: "anime", MediaItemID: "tvdb:200", SeriesTitle: "Rewatch anime", SeasonNumber: 1, EpisodeNumber: 1}
					must(db.SavePlaybackObservation(ctx, first.ID, &model.PlaybackObservation{SourceKey: "plex:first-failed", WatchedAt: &firstAt}))
					must(s.outboxRepo.Enqueue(ctx, first))
					remote.failWrites = 1
					if err := dispatcher.Dispatch(ctx, first); err == nil {
						t.Fatal("episode one must fail before the later episode absorbs its playback plan")
					}
				}
				item := &model.OutboxItem{ID: "undo-playback", IdempotencyKey: "plex:undo-playback", UserID: user.ID, Tracker: tracker, MediaType: "anime", MediaItemID: "tvdb:200", SeriesTitle: "Rewatch anime", SeasonNumber: 1, EpisodeNumber: episode}
				must(db.SavePlaybackObservation(ctx, item.ID, &model.PlaybackObservation{SourceKey: "plex:playback:1234", WatchedAt: &observedAt}))
				must(s.outboxRepo.Enqueue(ctx, item))
				must(dispatcher.Dispatch(ctx, item))
				must(s.outboxRepo.MarkCompleted(ctx, item.ID))
				if mode == "later_finish_edit" {
					remote.finishedAt = "2026-11-19"
				}
				writes := remote.writes
				undo := httptest.NewRecorder()
				s.ServeHTTP(undo, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", session, nil))
				if mode == "later_finish_edit" {
					if undo.Code != http.StatusConflict || remote.writes != writes {
						t.Fatalf("later tracker date must be preserved: undo=%d body=%s writes=%d", undo.Code, undo.Body.String(), remote.writes-writes)
					}
					return
				}
				if undo.Code != http.StatusOK {
					t.Fatalf("undo=%d: %s", undo.Code, undo.Body.String())
				}
				var libraryStatus, libraryStarted, libraryFinished string
				var libraryProgress, libraryRepeats int
				var libraryRewatching bool
				must(db.SQLDB().QueryRowContext(ctx, `SELECT status, progress, repeats, rewatching, COALESCE(started_at,''), COALESCE(finished_at,'') FROM library_entries WHERE user_id = ?`, user.ID).Scan(&libraryStatus, &libraryProgress, &libraryRepeats, &libraryRewatching, &libraryStarted, &libraryFinished))
				if mode == "creation" {
					if libraryStatus != "PLANNING" || libraryProgress != 0 || libraryStarted != "" {
						t.Fatalf("new local entry was not restored: status=%s progress=%d started=%q", libraryStatus, libraryProgress, libraryStarted)
					}
				} else if libraryProgress != beforeProgress || libraryRepeats != beforeRepeats || libraryRewatching != beforeRewatching || libraryFinished != beforeFinished || mode == "episode_one_resync" && libraryStarted != beforeStarted {
					t.Fatalf("local playback differs after undo: status=%s progress=%d repeats=%d rewatching=%t dates=%q/%q", libraryStatus, libraryProgress, libraryRepeats, libraryRewatching, libraryStarted, libraryFinished)
				}
				if mode == "creation" {
					if remote.exists {
						t.Fatal("undo must delete a newly created entry with Dango's own automatic date")
					}
					return
				}
				if remote.status != beforeStatus || remote.progress != beforeProgress || remote.repeats != beforeRepeats || remote.rewatching != beforeRewatching || remote.startedAt != beforeStarted || remote.finishedAt != beforeFinished {
					t.Fatalf("undo did not restore original playback: status=%s progress=%d repeats=%d rewatching=%t dates=%q/%q", remote.status, remote.progress, remote.repeats, remote.rewatching, remote.startedAt, remote.finishedAt)
				}
				if mode != "episode_one_resync" && mode != "inherited_episode_resync" {
					return
				}
				resync := httptest.NewRecorder()
				s.ServeHTTP(resync, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/resync", session, nil))
				if resync.Code != http.StatusAccepted {
					t.Fatalf("resync=%d: %s", resync.Code, resync.Body.String())
				}
				var result struct {
					EventID string `json:"event_id"`
				}
				must(json.Unmarshal(resync.Body.Bytes(), &result))
				queued, err := db.GetOutboxItemByID(ctx, result.EventID)
				must(err)
				if queued == nil || queued.ID == item.ID {
					t.Fatal("resync must create a new durable event")
				}
				observation, err := db.GetPlaybackObservation(ctx, queued.ID)
				must(err)
				if observation == nil || observation.SourceKey != "plex:playback:1234" || observation.WatchedAt == nil || !observation.WatchedAt.Equal(observedAt) {
					t.Fatalf("resync lost playback identity/date: %+v", observation)
				}
				must(dispatcher.Dispatch(ctx, queued))
				if remote.progress != episode || !remote.rewatching || remote.startedAt != "2026-11-18" || remote.finishedAt != "" || remote.repeats != 2 {
					t.Fatalf("resync did not reapply rewatch: progress=%d repeating=%t dates=%q/%q repeats=%d", remote.progress, remote.rewatching, remote.startedAt, remote.finishedAt, remote.repeats)
				}
			})
		}
	}
}

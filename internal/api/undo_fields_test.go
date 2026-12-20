package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	anilistadapter "github.com/dango-service/dango/internal/providers/trackers/anilist"
	"github.com/dango-service/dango/internal/sync/bridge"
)

func TestUndoProgressPreservesIndependentLaterFields(t *testing.T) {
	for _, tracker := range []string{"anilist", "myanimelist"} {
		for _, changedProgress := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/newer_progress=%t", tracker, changedProgress), func(t *testing.T) {
				srv, db, user, session := setupTestServer(t)
				defer db.Close()
				ctx := context.Background()
				encrypted, err := crypto.Encrypt("token", srv.encKey)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{ID: "undo-auth", UserID: user.ID, Tracker: tracker, IsEnabled: true, ClientID: "client", AccessToken: encrypted}); err != nil {
					t.Fatal(err)
				}
				prefix, status := "anilist", "CURRENT"
				if tracker == "myanimelist" {
					prefix, status = "mal", "reading"
				}
				item := &model.OutboxItem{ID: "progress", IdempotencyKey: "jellyfin:chapter", UserID: user.ID, Tracker: tracker, MediaType: "manga", MediaItemID: prefix + ":123", TargetMediaID: prefix + ":123", EpisodeNumber: 6}
				if err := srv.outboxRepo.Enqueue(ctx, item); err != nil {
					t.Fatal(err)
				}
				if err := db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: database.TrackerState{Exists: true, Status: status, Progress: 5, Volumes: 2}, After: database.TrackerState{Exists: true, Status: status, Progress: 6, Volumes: 2}}); err != nil {
					t.Fatal(err)
				}
				if err := srv.outboxRepo.MarkCompleted(ctx, item.ID); err != nil {
					t.Fatal(err)
				}
				progress, writes := 6, 0
				if changedProgress {
					progress = 7
				}
				srv.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if tracker == "anilist" {
						var body struct {
							Query     string         `json:"query"`
							Variables map[string]any `json:"variables"`
						}
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							t.Fatal(err)
						}
						if strings.Contains(body.Query, "Viewer") {
							return watchlistResponse(req, `{"data":{"Viewer":{"id":1}}}`), nil
						}
						if strings.Contains(body.Query, "SaveMediaListEntry") {
							writes++
							if len(body.Variables) != 2 || body.Variables["progress"] != float64(5) {
								t.Fatalf("undo must only restore progress: %+v", body.Variables)
							}
							return watchlistResponse(req, `{"data":{"SaveMediaListEntry":{"id":1,"status":"PAUSED","progress":5,"progressVolumes":8,"score":9}}}`), nil
						}
						return watchlistResponse(req, fmt.Sprintf(`{"data":{"MediaList":{"id":1,"status":"PAUSED","progress":%d,"progressVolumes":8,"score":9}}}`, progress)), nil
					}
					if req.Method == http.MethodPatch {
						writes++
						if err := req.ParseForm(); err != nil || len(req.PostForm) != 1 || req.PostForm.Get("num_chapters_read") != "5" {
							t.Fatalf("undo must only restore progress: %+v %v", req.PostForm, err)
						}
						return watchlistResponse(req, `{"status":"on_hold","num_chapters_read":5,"num_volumes_read":8,"score":9}`), nil
					}
					return watchlistResponse(req, fmt.Sprintf(`{"id":123,"my_list_status":{"status":"on_hold","num_chapters_read":%d,"num_volumes_read":8,"score":9}}`, progress)), nil
				})})
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, authenticatedRequest(http.MethodPost, "/api/v1/events/"+item.ID+"/undo", session, nil))
				wantStatus, wantWrites := http.StatusOK, 1
				if changedProgress {
					wantStatus, wantWrites = http.StatusConflict, 0
				}
				if rec.Code != wantStatus || writes != wantWrites {
					t.Fatalf("undo=%d %s writes=%d", rec.Code, rec.Body.String(), writes)
				}
			})
		}
	}
}

func TestUndoSupportRejectsUnconfirmedHistory(t *testing.T) {
	for _, tracker := range []string{"trakt", "simkl"} {
		legacy := &database.UndoSnapshot{After: database.TrackerState{Exists: true, Progress: 6}}
		if undoSnapshotSupported(tracker, "show", legacy) {
			t.Fatal("unconfirmed history exposed undo")
		}
		confirmed := &database.UndoSnapshot{Before: database.TrackerState{WatchStateComplete: true}, After: database.TrackerState{Exists: true, WatchStateComplete: true, HistoryIDs: []int64{1}}}
		if !undoSnapshotSupported(tracker, "show", confirmed) {
			t.Fatal("confirmed history did not expose undo")
		}
	}
}

func TestUndoPlaybackDatesPreserveUnknownComponentsAndFieldOwnership(t *testing.T) {
	partial := "2020-00-00"
	date, err := anilistadapter.ParseFuzzyDate(&partial)
	if err != nil || date.Year == nil || *date.Year != 2020 || date.Month != nil || date.Day != nil {
		t.Fatalf("partial AniList date was not preserved: %+v %v", date, err)
	}
	empty := ""
	cleared, err := anilistadapter.ParseFuzzyDate(&empty)
	if err != nil || cleared.Year != nil || cleared.Month != nil || cleared.Day != nil {
		t.Fatalf("clearing a date must retain empty components: %+v %v", cleared, err)
	}
	before, after, independent := "2026-01-01", "2026-11-18", "2026-11-19"
	snapshot := &database.UndoSnapshot{
		Before: database.TrackerState{Exists: true, Status: "CURRENT", Progress: 1, StartedAt: &before},
		After:  database.TrackerState{Exists: true, Status: "CURRENT", Progress: 1, StartedAt: &after, PlaybackFields: []string{"started_at"}},
	}
	if !undoSnapshotSupported("anilist", "anime", snapshot) {
		t.Fatal("an automatic date change without progress changes must expose Undo")
	}
	if err := bridge.ValidateUndoPlayback(snapshot, database.TrackerState{StartedAt: &after, FinishedAt: &independent, Repeats: 9}); err != nil {
		t.Fatalf("independent fields must survive undo: %v", err)
	}
	if err := bridge.ValidateUndoPlayback(snapshot, database.TrackerState{StartedAt: &independent}); err == nil {
		t.Fatal("a later edit to the date being undone must block the mutation")
	}
}

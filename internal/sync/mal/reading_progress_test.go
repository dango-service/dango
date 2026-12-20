package mal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gomal "github.com/dango-service/go-myanimelist"
)

func TestReadingProgressUsesMALPreviousAndPreventsRollback(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "mal-reading.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user := &model.User{ID: "reader", Username: "reader", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	key := crypto.DeriveKey("mal-reading-test-key")
	token, err := crypto.Encrypt("mal-token", key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: user.ID, Tracker: "myanimelist", AccessToken: token, IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	remoteProgress, writes := 25, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manga/194701" && r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 194701, "title": "Manga", "num_chapters": 40,
				"my_list_status": map[string]any{"num_chapters_read": remoteProgress, "status": "reading"}})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/my_list_status") {
			_ = r.ParseForm()
			progress, _ := strconv.Atoi(r.Form.Get("num_chapters_read"))
			remoteProgress = progress
			writes++
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "reading", "num_chapters_read": progress})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	dispatcher := NewDispatcher(db, key, server.Client(), gomal.WithBaseURL(server.URL))
	first := &model.OutboxItem{ID: "first", UserID: user.ID, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:194701", SeriesTitle: "Manga", SeasonNumber: 1, EpisodeNumber: 34}
	if err := dispatcher.Dispatch(ctx, first); err != nil {
		t.Fatal(err)
	}
	previous, err := db.GetPreviousProgress(ctx, first.ID)
	if err != nil || previous == nil || *previous != 25 {
		t.Fatalf("previous MAL chapter: %v, %v", previous, err)
	}
	if remoteProgress != 34 || writes != 1 {
		t.Fatalf("MAL progress = %d, writes = %d", remoteProgress, writes)
	}
	lower := &model.OutboxItem{ID: "lower", UserID: user.ID, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:194701", SeriesTitle: "Manga", SeasonNumber: 1, EpisodeNumber: 33}
	if err := dispatcher.Dispatch(ctx, lower); !errors.Is(err, outbox.ErrSuperseded) {
		t.Fatalf("expected older chapter to be skipped, got %v", err)
	}
	if remoteProgress != 34 || writes != 1 {
		t.Fatalf("older chapter changed MAL: %d, %d writes", remoteProgress, writes)
	}
}

func TestSettingsAuditMALStatusSwitchPreservesDropped(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "status.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user := &model.User{ID: "reader", Username: "reader", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	key := crypto.DeriveKey("fixture-key")
	token, _ := crypto.Encrypt("fixture-token", key)
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: user.ID, Tracker: "myanimelist", AccessToken: token, IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	off := false
	rules, _ := db.GetSyncRules(ctx, user.ID)
	rules.Status = &off
	if err := db.SaveSyncRules(ctx, user.ID, rules); err != nil {
		t.Fatal(err)
	}
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			json.NewEncoder(w).Encode(map[string]any{"id": 194701, "title": "Manga", "num_chapters": 40, "my_list_status": map[string]any{"num_chapters_read": 3, "status": "dropped"}})
			return
		}
		r.ParseForm()
		if _, exists := r.Form["status"]; exists {
			t.Error("disabled status still sent", r.Form)
		}
		if r.Form.Get("num_chapters_read") != "4" {
			t.Error("progress was lost", r.Form)
		}
		writes++
		json.NewEncoder(w).Encode(map[string]any{"status": "dropped", "num_chapters_read": 4})
	}))
	defer server.Close()
	dispatcher := NewDispatcher(db, key, server.Client(), gomal.WithBaseURL(server.URL))
	if err := dispatcher.Dispatch(ctx, &model.OutboxItem{ID: "status-disabled", UserID: user.ID, Tracker: "myanimelist", MediaType: "manga", MediaItemID: "mal:194701", SeriesTitle: "Manga", EpisodeNumber: 4}); err != nil {
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatal(writes)
	}
}

func TestReadingFinishedWorkExceedingCatalogChaptersIsSuperseded(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "novel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user := &model.User{ID: "novel-reader", Username: "novel-reader", Enabled: true}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	key := crypto.DeriveKey("fixture-key")
	token, _ := crypto.Encrypt("fixture-token", key)
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{UserID: user.ID, Tracker: "myanimelist", AccessToken: token, IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	remoteStatus := "reading"
	remoteChapters := 365
	remoteVolumes := 18
	writes := 0
	var lastFormStatus, lastFormChapters, lastFormVolumes, lastFinishDate string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			json.NewEncoder(w).Encode(map[string]any{
				"id":           162032,
				"title":        "Guimi Zhi Zhu",
				"media_type":   "novel",
				"status":       "finished",
				"num_chapters": 366,
				"num_volumes":  18,
				"my_list_status": map[string]any{
					"status":            remoteStatus,
					"num_chapters_read": remoteChapters,
					"num_volumes_read":  remoteVolumes,
				},
			})
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		writes++
		lastFormStatus = r.Form.Get("status")
		lastFormChapters = r.Form.Get("num_chapters_read")
		lastFormVolumes = r.Form.Get("num_volumes_read")
		lastFinishDate = r.Form.Get("finish_date")
		remoteStatus = lastFormStatus
		remoteChapters = 366
		json.NewEncoder(w).Encode(map[string]any{
			"status":            remoteStatus,
			"num_chapters_read": remoteChapters,
			"num_volumes_read":  remoteVolumes,
			"finish_date":       lastFinishDate,
		})
	}))
	defer server.Close()

	dispatcher := NewDispatcher(db, key, server.Client(), gomal.WithBaseURL(server.URL))
	vol := 18
	for _, over := range []int{367, 1394} {
		err := dispatcher.Dispatch(ctx, &model.OutboxItem{
			ID:            "novel-over-" + strconv.Itoa(over),
			UserID:        user.ID,
			Tracker:       "myanimelist",
			MediaType:     "novel",
			MediaItemID:   "mal:162032",
			SeriesTitle:   "Guimi Zhi Zhu",
			EpisodeNumber: over,
			VolumeNumber:  &vol,
			CreatedAt:     time.Date(2026, 12, 8, 22, 15, 0, 0, time.UTC),
		})
		if !errors.Is(err, outbox.ErrSuperseded) {
			t.Fatalf("chapter %d expected ErrSuperseded, got %v", over, err)
		}
	}
	if writes != 0 || remoteStatus != "reading" || remoteChapters != 365 {
		t.Fatalf("out-of-bounds chapter mutated MAL: writes=%d status=%q chapters=%d", writes, remoteStatus, remoteChapters)
	}

	if err := dispatcher.Dispatch(ctx, &model.OutboxItem{
		ID:            "novel-exact-366",
		UserID:        user.ID,
		Tracker:       "myanimelist",
		MediaType:     "novel",
		MediaItemID:   "mal:162032",
		SeriesTitle:   "Guimi Zhi Zhu",
		EpisodeNumber: 366,
		VolumeNumber:  &vol,
		CreatedAt:     time.Date(2026, 12, 8, 22, 16, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("exact final chapter 366 failed: %v", err)
	}
	if writes != 1 {
		t.Fatalf("expected 1 write for chapter 366, got %d", writes)
	}
	if lastFormStatus != "completed" || lastFormChapters != "366" || lastFormVolumes != "18" || lastFinishDate == "" {
		t.Fatalf("unexpected MAL form values: status=%q chapters=%q volumes=%q finish_date=%q", lastFormStatus, lastFormChapters, lastFormVolumes, lastFinishDate)
	}
}

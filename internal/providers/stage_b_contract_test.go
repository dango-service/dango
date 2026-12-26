package providers_test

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
	"github.com/dango-service/dango/internal/providers/contracts"
	anilistadapter "github.com/dango-service/dango/internal/providers/trackers/anilist"
	maladapter "github.com/dango-service/dango/internal/providers/trackers/mal"
	simkladapter "github.com/dango-service/dango/internal/providers/trackers/simkl"
	traktadapter "github.com/dango-service/dango/internal/providers/trackers/trakt"
	trackersync "github.com/dango-service/dango/internal/sync"
	goanilist "github.com/dango-service/go-anilist"
	gomal "github.com/dango-service/go-myanimelist"
	gosimkl "github.com/dango-service/go-simkl"
	gotrakt "github.com/dango-service/go-trakt"
)

func TestStageBBuiltinsHaveNoOutboxBypass(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "stage_b_no_bypass.db"))
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	defer db.Close()

	d := trackersync.NewMultiDispatcher(db, nil, http.DefaultClient, nil, nil, nil, nil)
	for _, id := range []string{"anilist", "myanimelist", "trakt", "simkl"} {
		mod, ok := d.Registry().GetTracker(id)
		if !ok {
			t.Fatalf("expected builtin tracker %q in registry", id)
		}
		if _, hasBypass := mod.(interface {
			DispatchOutboxItem(context.Context, *model.OutboxItem) error
		}); hasBypass {
			t.Fatalf("builtin tracker %q still implements DispatchOutboxItem bypass", id)
		}
	}
}

func TestStageBAllFourBuiltinsExecuteViaOpenAccountAndExecuteContract(t *testing.T) {
	ctx := context.Background()
	encKey := []byte("01234567890123456789012345678901")

	db, err := database.Open(filepath.Join(t.TempDir(), "stage_b_all_builtins.db"))
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	defer db.Close()

	user := &model.User{
		ID:           "stage-b-user",
		Username:     "stageb",
		PasswordHash: "secret",
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	var aniSavedVars map[string]any
	aniServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-anilist-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "Viewer"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Viewer": map[string]any{"id": 777, "name": "ani"}}})
		case req.Variables["userId"] != nil && req.Variables["mediaId"] != nil:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaList": nil}})
		case req.Variables["id"] != nil:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": map[string]any{
				"id": 101, "episodes": 12, "status": "FINISHED", "title": map[string]string{"romaji": "StageB Ani"},
			}}})
		case req.Variables["mediaId"] != nil:
			aniSavedVars = req.Variables
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"SaveMediaListEntry": map[string]any{
				"id": 9001, "mediaId": 101, "progress": req.Variables["progress"], "status": req.Variables["status"], "updatedAt": time.Now().Unix(),
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer aniServer.Close()

	var malStatus, malChapters string
	malServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-mal-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/manga/404") {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 404, "title": "StageB Manga", "num_chapters": 20, "num_volumes": 4, "status": "finished"})
			return
		}
		if (r.Method == http.MethodPatch || r.Method == http.MethodPut) && r.URL.Path == "/manga/404/my_list_status" {
			_ = r.ParseForm()
			malStatus = r.Form.Get("status")
			malChapters = r.Form.Get("num_chapters_read")
			progressVal, _ := strconv.Atoi(malChapters)
			vols, _ := strconv.Atoi(r.Form.Get("num_volumes_read"))
			resp := map[string]any{
				"status": statusOr(malStatus, "reading"), "num_chapters_read": progressVal, "num_volumes_read": vols, "is_rereading": false,
			}
			if startDate := r.Form.Get("start_date"); startDate != "" {
				resp["start_date"] = startDate
			}
			if finishDate := r.Form.Get("finish_date"); finishDate != "" {
				resp["finish_date"] = finishDate
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/anime/5114") {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 5114, "title": "FMAB", "num_episodes": 64, "status": "finished_airing"})
			return
		}
		if (r.Method == http.MethodPatch || r.Method == http.MethodPut) && strings.HasSuffix(r.URL.Path, "/my_list_status") {
			_ = r.ParseForm()
			malStatus = r.Form.Get("status")
			prog, _ := strconv.Atoi(r.Form.Get("num_watched_episodes"))
			resp := map[string]any{"status": malStatus, "score": 0, "num_episodes_watched": prog, "is_rewatching": false}
			if startDate := r.Form.Get("start_date"); startDate != "" {
				resp["start_date"] = startDate
			}
			if finishDate := r.Form.Get("finish_date"); finishDate != "" {
				resp["finish_date"] = finishDate
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		http.NotFound(w, r)
	}))
	defer malServer.Close()

	var traktBatchCount int
	var traktPlays []*gotrakt.HistoryItem
	traktPlayID := int64(200)
	traktServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-trakt-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sync/history/shows/1234":
			_ = json.NewEncoder(w).Encode(traktPlays)
		case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
			var body gotrakt.SyncItems
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, show := range body.Shows {
				for _, s := range show.Seasons {
					for _, ep := range s.Episodes {
						traktBatchCount++
						traktPlayID++
						traktPlays = append(traktPlays, &gotrakt.HistoryItem{
							ID:        traktPlayID,
							WatchedAt: ep.WatchedAt,
							Show:      &gotrakt.Show{IDs: gotrakt.IDs{Trakt: 1234}},
							Episode:   &gotrakt.Episode{Season: s.Number, Number: ep.Number},
						})
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"episodes": traktBatchCount}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer traktServer.Close()

	simklWatched := map[int]bool{}
	simklServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-simkl-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sync/all-items/"):
			rows := make([]any, 0, len(simklWatched))
			for ep := range simklWatched {
				rows = append(rows, map[string]int{"number": ep})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shows": []any{map[string]any{
					"show": map[string]any{"ids": map[string]int{"simkl": 44444}}, "status": "watching",
					"watched_episodes_count": len(rows), "seasons": []any{map[string]any{"number": 2, "episodes": rows}},
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sync/history":
			var body gosimkl.HistoryInput
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, sh := range body.Shows {
				for _, s := range sh.Seasons {
					for _, ep := range s.Episodes {
						simklWatched[ep.Number] = true
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"added": map[string]int{"episodes": 1}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer simklServer.Close()

	seedAuth := func(tracker, rawToken, clientID string) {
		enc, err := crypto.Encrypt(rawToken, encKey)
		if err != nil {
			t.Fatalf("Encrypt: %v", err)
		}
		if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
			ID: "auth-" + tracker, UserID: user.ID, Tracker: tracker, AccessToken: enc, ClientID: clientID,
			IsEnabled: true, SyncAnime: true, SyncShows: true, SyncManga: true, UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("UpsertTrackerAuth(%s): %v", tracker, err)
		}
	}
	seedAuth("anilist", "valid-anilist-token", "")
	seedAuth("myanimelist", "valid-mal-token", "mal-cid")
	seedAuth("trakt", "valid-trakt-token", "trakt-cid")
	seedAuth("simkl", "valid-simkl-token", "simkl-cid")

	d := trackersync.NewMultiDispatcher(
		db, encKey, http.DefaultClient,
		[]goanilist.ClientOption{goanilist.WithBaseURL(aniServer.URL)},
		[]gomal.ClientOption{gomal.WithBaseURL(malServer.URL)},
		[]gotrakt.ClientOption{gotrakt.WithBaseURL(traktServer.URL)},
		[]gosimkl.ClientOption{gosimkl.WithBaseURL(simklServer.URL)},
	)
	repo := outbox.NewRepository(db.SQLDB())
	watchedAt := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)

	// 1. AniList direct manual edit via MultiDispatcher -> OpenAccount/Execute carrying req.Status
	aniItem := &model.OutboxItem{
		ID: "stageb-ani-edit", IdempotencyKey: "edit:stageb-ani", UserID: user.ID, Tracker: "anilist",
		MediaType: "edit_anime", MediaItemID: "anilist:101", TargetMediaID: "anilist:101",
		SeriesTitle: "StageB Ani", EpisodeNumber: 7, Status: "pending", MaxRetries: 3, CreatedAt: watchedAt, UpdatedAt: watchedAt,
	}
	if err := repo.Enqueue(ctx, aniItem); err != nil {
		t.Fatalf("Enqueue anilist: %v", err)
	}
	if err := db.SaveManualCorrection(ctx, aniItem.ID, "grp-1", "lib-1", "PAUSED", "CURRENT", 0); err != nil {
		t.Fatalf("SaveManualCorrection: %v", err)
	}
	if err := d.Dispatch(ctx, aniItem); err != nil {
		t.Fatalf("AniList Dispatch: %v", err)
	}
	if aniSavedVars["status"] != "PAUSED" || int(aniSavedVars["progress"].(float64)) != 7 {
		t.Fatalf("AniList received wrong payload across boundary: %#v", aniSavedVars)
	}

	// 2. MAL manga with VolumeNumber carried over SyncRequest boundary
	vol := 2
	malItem := &model.OutboxItem{
		ID: "stageb-mal-vol", IdempotencyKey: "manga:stageb-mal", UserID: user.ID, Tracker: "myanimelist",
		MediaType: "manga", MediaItemID: "mal:404", TargetMediaID: "mal:404", VolumeNumber: &vol,
		SeriesTitle: "StageB Manga", EpisodeNumber: 8, Status: "pending", MaxRetries: 3, CreatedAt: watchedAt, UpdatedAt: watchedAt,
	}
	if err := repo.Enqueue(ctx, malItem); err != nil {
		t.Fatalf("Enqueue mal: %v", err)
	}
	if err := d.Dispatch(ctx, malItem); err != nil {
		t.Fatalf("MAL Dispatch: %v", err)
	}
	if malChapters != "8" || malStatus != "reading" {
		t.Fatalf("MAL did not receive expected manga progress/status across boundary: status=%q chapters=%q", malStatus, malChapters)
	}

	// 3. Trakt historical batch carried over SyncRequest.BatchEpisodes + Historical
	traktItem := &model.OutboxItem{
		ID: "stageb-trakt-batch", IdempotencyKey: "batch:stageb-trakt", UserID: user.ID, Tracker: "trakt",
		MediaType: "show", MediaItemID: "trakt:1234", TargetMediaID: "trakt:1234",
		SeriesTitle: "StageB Show", SeasonNumber: 1, EpisodeNumber: 2, Status: "pending", MaxRetries: 3, CreatedAt: watchedAt, UpdatedAt: watchedAt,
	}
	if err := repo.Enqueue(ctx, traktItem); err != nil {
		t.Fatalf("Enqueue trakt: %v", err)
	}
	if err := db.SavePlaybackObservation(ctx, traktItem.ID, &model.PlaybackObservation{
		SourceKey: "src-batch-1", WatchedAt: &watchedAt, Historical: true,
	}); err != nil {
		t.Fatalf("SavePlaybackObservation: %v", err)
	}
	if err := db.SaveHistoryBatch(ctx, traktItem.ID, []model.HistoryEpisode{
		{Season: 1, Number: 1, WatchedAt: &watchedAt},
		{Season: 1, Number: 2, WatchedAt: &watchedAt},
	}); err != nil {
		t.Fatalf("SaveHistoryBatch: %v", err)
	}
	if err := d.Dispatch(ctx, traktItem); err != nil {
		t.Fatalf("Trakt Dispatch: %v", err)
	}
	if traktBatchCount != 2 {
		t.Fatalf("expected Trakt batch count=2 across SyncRequest boundary, got %d", traktBatchCount)
	}

	// 4. SIMKL show progress + persisted target update + direct OpenAccount/Execute check
	simklItem := &model.OutboxItem{
		ID: "stageb-simkl-show", IdempotencyKey: "simkl:stageb", UserID: user.ID, Tracker: "simkl",
		MediaType: "show", MediaItemID: "simkl:44444", TargetMediaID: "simkl:44444", Year: 2020,
		SeriesTitle: "StageB Simkl", SeasonNumber: 2, EpisodeNumber: 3, Status: "pending", MaxRetries: 3, CreatedAt: watchedAt, UpdatedAt: watchedAt,
	}
	if err := repo.Enqueue(ctx, simklItem); err != nil {
		t.Fatalf("Enqueue simkl: %v", err)
	}
	if err := d.Dispatch(ctx, simklItem); err != nil {
		t.Fatalf("SIMKL Dispatch: %v", err)
	}
	if !simklWatched[3] {
		t.Fatalf("SIMKL episode 3 was not recorded")
	}

	// Verify direct OpenAccount -> Execute works cleanly for all 4 built-in modules without legacy bypasses.
	aniMod := anilistadapter.NewModule(db, encKey, aniServer.Client(), goanilist.WithBaseURL(aniServer.URL))
	aniAcct, err := aniMod.OpenAccount(ctx, contracts.AccountBinding{UserID: user.ID, AccessToken: "valid-anilist-token", Enabled: true})
	if err != nil {
		t.Fatalf("AniList OpenAccount: %v", err)
	}
	aniRes, err := aniAcct.Execute(ctx, contracts.SyncRequest{
		EventID: "direct-ani-review", UserID: user.ID, MediaType: "anime", MediaItemID: "anilist:101", TargetMediaID: "anilist:101", SeriesTitle: "StageB Ani", SeasonNumber: 1, Progress: 4,
	})
	if !errors.Is(err, contracts.ErrNeedsReview) || aniRes.Status != contracts.SyncNeedsReview || !aniRes.ReviewAlreadyRecorded || aniRes.RemoteID != "anilist:101" {
		t.Fatalf("expected AniList direct Execute SyncNeedsReview with ReviewAlreadyRecorded, got res=%+v err=%v", aniRes, err)
	}
	aniAppliedRes, err := aniAcct.Execute(ctx, contracts.SyncRequest{
		EventID: "direct-ani-edit", UserID: user.ID, MediaType: "edit_anime", TargetMediaID: "anilist:101", Status: "COMPLETED", Progress: 12,
	})
	if err != nil || aniAppliedRes.Status != contracts.SyncApplied || aniAppliedRes.RemoteID != "anilist:101" {
		t.Fatalf("AniList direct edit Execute failed: res=%+v err=%v", aniAppliedRes, err)
	}

	malMod := maladapter.NewModule(db, encKey, malServer.Client(), nil, gomal.WithBaseURL(malServer.URL))
	malAcct, err := malMod.OpenAccount(ctx, contracts.AccountBinding{UserID: user.ID, ClientID: "mal-cid", AccessToken: "valid-mal-token", Enabled: true})
	if err != nil {
		t.Fatalf("MAL OpenAccount: %v", err)
	}
	malRes, err := malAcct.Execute(ctx, contracts.SyncRequest{
		EventID: "direct-mal-edit", UserID: user.ID, MediaType: "edit_anime", TargetMediaID: "mal:5114", Status: "PAUSED", EpisodeNumber: 12,
	})
	if err != nil || malRes.Status != contracts.SyncApplied || malRes.RemoteID != "mal:5114" {
		t.Fatalf("MAL direct Execute failed: res=%+v err=%v", malRes, err)
	}

	traktMod := traktadapter.NewModule(db, encKey, traktServer.Client(), gotrakt.WithBaseURL(traktServer.URL))
	traktAcct, err := traktMod.OpenAccount(ctx, contracts.AccountBinding{UserID: user.ID, ClientID: "trakt-cid", AccessToken: "valid-trakt-token", Enabled: true})
	if err != nil {
		t.Fatalf("Trakt OpenAccount: %v", err)
	}
	traktRes, err := traktAcct.Execute(ctx, contracts.SyncRequest{
		EventID: "direct-trakt", UserID: user.ID, MediaType: "show", TargetMediaID: "trakt:1234", SeriesTitle: "StageB Show",
		SeasonNumber: 1, EpisodeNumber: 2, Historical: true, BatchEpisodes: []model.HistoryEpisode{{Season: 1, Number: 1, WatchedAt: &watchedAt}},
	})
	if !errors.Is(err, contracts.ErrSuperseded) || traktRes.Status != contracts.SyncAlreadySatis {
		t.Fatalf("expected Trakt direct Execute ErrSuperseded/SyncAlreadySatis (already watched ep 1), got res=%+v err=%v", traktRes, err)
	}

	simklMod := simkladapter.NewModule(db, encKey, simklServer.Client(), nil, gosimkl.WithBaseURL(simklServer.URL))
	simklAcct, err := simklMod.OpenAccount(ctx, contracts.AccountBinding{UserID: user.ID, ClientID: "simkl-cid", AccessToken: "valid-simkl-token", Enabled: true})
	if err != nil {
		t.Fatalf("SIMKL OpenAccount: %v", err)
	}
	simklRes, err := simklAcct.Execute(ctx, contracts.SyncRequest{
		EventID: "direct-simkl", UserID: user.ID, MediaType: "show", TargetMediaID: "simkl:44444", SeriesTitle: "StageB Simkl", SeasonNumber: 2, EpisodeNumber: 4,
	})
	if err != nil || simklRes.Status != contracts.SyncApplied || simklRes.RemoteID != "simkl:44444" {
		t.Fatalf("SIMKL direct Execute failed: res=%+v err=%v", simklRes, err)
	}

	// SIMKL client_id_failed permanent error mapping through OpenAccount/Execute
	simklBadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPreconditionFailed)
		_, _ = w.Write([]byte(`{"error":"client_id_failed"}`))
	}))
	defer simklBadServer.Close()
	simklBadMod := simkladapter.NewModule(db, encKey, simklBadServer.Client(), nil, gosimkl.WithBaseURL(simklBadServer.URL))
	simklBadAcct, err := simklBadMod.OpenAccount(ctx, contracts.AccountBinding{UserID: user.ID, ClientID: "bad-cid", AccessToken: "tok", Enabled: true})
	if err != nil {
		t.Fatalf("SIMKL bad OpenAccount: %v", err)
	}
	_, badErr := simklBadAcct.Execute(ctx, contracts.SyncRequest{
		EventID: "bad-cid-ev", UserID: user.ID, MediaType: "show", TargetMediaID: "simkl:44444", SeasonNumber: 2, EpisodeNumber: 5,
	})
	if !errors.Is(badErr, contracts.ErrPermanentConfig) {
		t.Fatalf("expected ErrPermanentConfig for client_id_failed, got %v", badErr)
	}
}

func TestStageBNeedsReviewDoesNotDuplicateAlreadyRecordedReview(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "stage_b_review.db"))
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	defer db.Close()

	user := &model.User{
		ID: "review-user", Username: "rev", PasswordHash: "x", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := db.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := db.UpsertTrackerAuth(ctx, &model.TrackerAuth{
		UserID: user.ID, Tracker: "custom-recorded", AccessToken: "tok", IsEnabled: true, SyncAnime: true, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertTrackerAuth: %v", err)
	}

	d := trackersync.NewMultiDispatcher(db, nil, http.DefaultClient, nil, nil, nil, nil)
	if err := d.Registry().RegisterTracker(&reviewRecordingTracker{db: db}); err != nil {
		t.Fatalf("RegisterTracker: %v", err)
	}
	err = d.Dispatch(ctx, &model.OutboxItem{
		ID: "ev-rec-1", IdempotencyKey: "k-rec-1", UserID: user.ID, Tracker: "custom-recorded",
		MediaType: "anime", MediaItemID: "tvdb:10", SeriesTitle: "AlreadyRecorded", SeasonNumber: 1, EpisodeNumber: 1,
	})
	if !errors.Is(err, contracts.ErrNeedsReview) {
		t.Fatalf("expected ErrNeedsReview, got %v", err)
	}
	reviews, err := db.GetReviews(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetReviews: %v", err)
	}
	if len(reviews) != 1 || reviews[0].ID != "pre-recorded-review-id" {
		t.Fatalf("expected exactly 1 pre-recorded review row, got %+v", reviews)
	}
}

type reviewRecordingTracker struct{ db *database.DB }

func (r *reviewRecordingTracker) Describe() contracts.ProviderDescriptor {
	return contracts.ProviderDescriptor{
		ID: "custom-recorded", Role: contracts.RoleTracker, Available: true,
		Capabilities: contracts.Capabilities{
			MediaTypes:       []contracts.MediaType{contracts.MediaTypeAnime},
			SupportsProgress: true,
		},
	}
}

func (r *reviewRecordingTracker) OpenAccount(_ context.Context, _ contracts.AccountBinding) (contracts.TrackerAccount, error) {
	return &reviewRecordingAccount{db: r.db, desc: r.Describe()}, nil
}

type reviewRecordingAccount struct {
	db   *database.DB
	desc contracts.ProviderDescriptor
}

func (a *reviewRecordingAccount) Descriptor() contracts.ProviderDescriptor { return a.desc }

func (a *reviewRecordingAccount) Execute(ctx context.Context, req contracts.SyncRequest) (contracts.SyncResult, error) {
	if err := a.db.CreateReview(ctx, &model.ReviewItem{
		ID: "pre-recorded-review-id", UserID: req.UserID, SeriesTitle: req.SeriesTitle,
		SourceProvider: "tvdb", SourceID: "10", SourceScope: `{"idempotency_key":"k-rec-1","media_type":"anime"}`,
		Season: 1, Episode: 1, TargetProvider: "custom-recorded", CandidateTargetID: "99",
		CandidateTitle: "AlreadyRecorded", ProposedSrcRange: "1-1", ProposedTargetRange: "1-1", Confidence: 0.9, Status: "pending",
	}); err != nil {
		return contracts.SyncResult{Status: contracts.SyncFailed, Message: err.Error()}, err
	}
	return contracts.SyncResult{
		Status:                contracts.SyncNeedsReview,
		NeedsReview:           true,
		ReviewAlreadyRecorded: true,
		ReviewReason:          "already recorded detailed review",
	}, contracts.ErrNeedsReview
}

func statusOr(val, fallback string) string {
	if val != "" {
		return val
	}
	return fallback
}

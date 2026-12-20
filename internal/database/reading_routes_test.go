package database

import (
	"context"
	"path/filepath"
	"testing"
)

func TestReadingTrackerEnabled(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "routes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, tc := range []struct {
		name, raw, tracker string
		want, wantErr      bool
	}{
		{"default", "", "anilist", true, false},
		{"default_mal_alias", "{}", "mal", true, false},
		{"video_only", `{"Anime":["anilist"]}`, "myanimelist", true, false},
		{"enabled", `{"__manga_reading__":["myanimelist"]}`, "myanimelist", true, false},
		{"disabled", `{"__manga_reading__":[]}`, "anilist", false, false},
		{"excluded", `{"__manga_reading__":["anilist"]}`, "myanimelist", false, false},
		{"normalized", `{"__manga_reading__":[" MAL "]}`, "myanimelist", true, false},
		{"unsupported", "", "trakt", false, false},
		{"malformed", `{`, "anilist", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.SetSetting(ctx, "sync_routing_user", tc.raw); err != nil {
				t.Fatal(err)
			}
			got, err := db.ReadingTrackerEnabled(ctx, "user", tc.tracker)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("enabled=%v err=%v", got, err)
			}
		})
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := db.ReadingTrackerEnabled(cancelled, "user", "anilist"); err == nil {
		t.Fatal("read failure was ignored")
	}
}

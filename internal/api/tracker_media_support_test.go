package api

import (
	"testing"

	"github.com/dango-service/dango/internal/model"
)

func TestTrackerSupportsMediaType(t *testing.T) {
	tests := []struct {
		tracker   string
		mediaType string
		want      bool
	}{
		{tracker: "anilist", mediaType: "anime", want: true},
		{tracker: "myanimelist", mediaType: "anime", want: true},
		{tracker: "simkl", mediaType: "anime", want: true},
		{tracker: "trakt", mediaType: "anime", want: true},
		{tracker: "kitsu", mediaType: "anime", want: false},
		{tracker: "anilist", mediaType: "manga", want: true},
		{tracker: "myanimelist", mediaType: "manhwa", want: true},
		{tracker: "kitsu", mediaType: "manga", want: false},
		{tracker: "simkl", mediaType: "manga", want: false},
		{tracker: "trakt", mediaType: "manga", want: false},
		{tracker: "simkl", mediaType: "show", want: true},
		{tracker: "trakt", mediaType: "movie", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.tracker+"/"+tt.mediaType, func(t *testing.T) {
			tracker := model.TrackerAuth{Tracker: tt.tracker, SyncAnime: true, SyncManga: true, SyncShows: true}
			if got := trackerSupportsMediaType(tracker, tt.mediaType); got != tt.want {
				t.Fatalf("trackerSupportsMediaType(%q, %q) = %t, want %t", tt.tracker, tt.mediaType, got, tt.want)
			}
		})
	}
}

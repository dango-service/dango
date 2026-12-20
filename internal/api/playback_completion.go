package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/go-jellyfin"
)

func (s *Server) enqueuePlayback(ctx context.Context, item *model.OutboxItem, observation *model.PlaybackObservation) (bool, error) {
	if collector, _ := ctx.Value(scanHistoryBatchKey{}).(*scanHistoryCollector); collector != nil && collector.collect(ctx, item, observation) {
		return true, nil
	}
	if err := s.db.SavePlaybackObservation(ctx, item.ID, observation); err != nil {
		return false, err
	}
	return s.outboxRepo.EnqueueWithResult(ctx, item)
}

type scanPlaybackContextKey struct{}

func sourceVideoFormat(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "movie":
		return "movie"
	case "episode", "series", "show":
		return "series"
	default:
		return ""
	}
}

// A scan reconciles saved watch state; it is not a live player notification.
func withScanPlayback(r *http.Request, historical bool) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), scanPlaybackContextKey{}, historical))
}

func playbackThreshold(rules *model.SyncRules) float64 {
	if rules != nil && rules.ScrobbleThreshold > 0 && rules.ScrobbleThreshold <= 1 {
		return rules.ScrobbleThreshold
	}
	return 0.85
}

func reachedPlaybackThreshold(position, duration int64, threshold float64) bool {
	return duration > 0 && position >= 0 && float64(position)/float64(duration) >= threshold
}

func playbackMatchingWindow(durationMS int64) time.Duration {
	if durationMS > 0 && durationMS < int64((24*time.Hour)/time.Millisecond) {
		return time.Duration(durationMS)*time.Millisecond + time.Minute
	}
	return 30 * time.Minute
}

func jellyfinPlaybackComplete(payload *jellyfin.WebhookPayload, threshold float64) bool {
	// Explicit position wins over a server flag which can describe an earlier
	// viewing. PlayedToCompletion is useful when no position was supplied.
	position, hasPosition := jellyfinPlaybackPosition(payload)
	duration := jellyfinPlaybackDuration(payload)
	if hasPosition && duration > 0 {
		return reachedPlaybackThreshold(position, duration, threshold)
	}
	if hasPosition && position <= 0 {
		return false
	}
	return payload.PlayedToCompletion
}

func jellyfinPlaybackPosition(payload *jellyfin.WebhookPayload) (int64, bool) {
	if payload.HasPlaybackPositionTicks() {
		return payload.PlaybackPositionTicks, true
	}
	if position, ok := playbackClock(payload.PlaybackPosition); ok {
		return int64(position) / 100, true
	}
	return 0, false
}

func jellyfinPlaybackDuration(payload *jellyfin.WebhookPayload) int64 {
	if payload.RunTimeTicks > 0 {
		return payload.RunTimeTicks
	}
	if duration, ok := playbackClock(payload.RunTime); ok {
		return int64(duration) / 100
	}
	return 0
}

func jellyfinSavedPlaybackComplete(item *jellyfin.BaseItemDto, threshold float64) bool {
	if item == nil || !item.IsPlayed() {
		return false
	}
	// Played remains true during a rewatch; a new resume position still has to
	// cross this viewing's threshold before LastPlayedDate becomes an occurrence.
	if position := item.UserData.PlaybackPositionTicks; position > 0 {
		return item.UserData.PlayCount > 0 && reachedPlaybackThreshold(position, item.RunTimeTicks, threshold)
	}
	return true
}

func playbackClock(value string) (time.Duration, bool) {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) != 3 {
		return 0, false
	}
	hours, errH := strconv.ParseUint(parts[0], 10, 32)
	minutes, errM := strconv.ParseUint(parts[1], 10, 8)
	seconds, errS := strconv.ParseFloat(parts[2], 64)
	if errH != nil || errM != nil || errS != nil || minutes >= 60 || seconds < 0 || seconds >= 60 {
		return 0, false
	}
	return time.Duration(float64(hours)*float64(time.Hour) + float64(minutes)*float64(time.Minute) + seconds*float64(time.Second)), true
}

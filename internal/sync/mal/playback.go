package mal

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync/playback"
	gomal "github.com/dango-service/go-myanimelist"
)

const (
	// MyAnimeList omits num_times_rewatched and comments from bare my_list_status lookups.
	malAnimeStatusFields = "my_list_status{status,score,num_episodes_watched,is_rewatching,updated_at,start_date,finish_date,num_times_rewatched,comments}"
	malMangaStatusFields = "my_list_status{status,score,num_volumes_read,num_chapters_read,is_rereading,updated_at,start_date,finish_date,comments}"
)

func malAnimePlaybackState(entry *gomal.AnimeListStatus) database.TrackerState {
	if entry == nil {
		return database.TrackerState{}
	}
	return database.TrackerState{Exists: true, Status: entry.Status, Progress: entry.NumEpisodesWatched,
		Repeats: entry.NumTimesRewatched, Rewatching: entry.IsRewatching, StartedAt: &entry.StartDate, FinishedAt: &entry.FinishDate}
}

func malMangaPlaybackState(entry *gomal.MangaListStatus) database.TrackerState {
	if entry == nil {
		return database.TrackerState{}
	}
	return database.TrackerState{Exists: true, Status: entry.Status, Progress: entry.NumChaptersRead, Volumes: entry.NumVolumesRead,
		Rewatching: entry.IsRereading, StartedAt: &entry.StartDate, FinishedAt: &entry.FinishDate}
}

func (d *Dispatcher) planPlayback(ctx context.Context, item *model.OutboxItem, before database.TrackerState, total, totalVolumes int, finished, validateTotal bool) (*model.PlaybackPlan, error) {
	settings, err := d.db.GetSyncSettings(ctx, item.UserID)
	if err != nil {
		return nil, err
	}
	if settings == nil {
		return nil, errors.New("playback settings are unavailable")
	}
	rules, err := d.db.GetSyncRules(ctx, item.UserID)
	if err != nil {
		return nil, err
	}
	if rules == nil {
		return nil, errors.New("playback rules are unavailable")
	}
	plan, err := d.db.PreparePlaybackPlan(ctx, item, before, func(observation *model.PlaybackObservation, cursor *model.PlaybackCursor, effectiveBefore database.TrackerState) (model.PlaybackPlan, error) {
		plan, err := playback.BuildPlan(playback.Input{Before: effectiveBefore, Progress: item.EpisodeNumber, Total: total, TotalVolumes: totalVolumes,
			Volume: item.VolumeNumber, TargetFinished: finished, ValidateTotal: validateTotal, ReceivedAt: item.CreatedAt, DirectLive: strings.HasPrefix(item.IdempotencyKey, model.DirectVideoKeyPrefix), Reading: model.IsReadingMediaType(item.MediaType), Settings: *settings, Rules: *rules,
			Observation: observation, Cursor: cursor})
		// MAL exposes a rereading flag, but no reread count in this SDK.
		if model.IsReadingMediaType(item.MediaType) {
			plan.Repeats = nil
		}
		return plan, err
	})
	if err != nil {
		return nil, err
	}
	if plan != nil && plan.SkipReason != "" {
		return plan, fmt.Errorf("%w: %s", outbox.ErrSuperseded, plan.SkipReason)
	}
	if plan == nil || plan.Skip {
		unit := "episode"
		if model.IsReadingMediaType(item.MediaType) {
			unit = "chapter"
		}
		return plan, fmt.Errorf("%w: MAL has progress=%d volumes=%d status=%q is_rereading=%t; received %s=%d", outbox.ErrSuperseded, before.Progress, before.Volumes, before.Status, before.Rewatching, unit, item.EpisodeNumber)
	}
	return plan, nil
}

func malPlaybackStatus(plan *model.PlaybackPlan, reading bool) string {
	switch plan.Status {
	case "PAUSED":
		return "on_hold"
	case "DROPPED":
		return "dropped"
	case "PLANNING":
		if reading {
			return "plan_to_read"
		}
		return "plan_to_watch"
	}
	if plan.Status == "COMPLETED" {
		return "completed"
	}
	if reading {
		return "reading"
	}
	return "watching"
}

func malPlanAfter(before database.TrackerState, plan *model.PlaybackPlan, reading bool, volumes *int) database.TrackerState {
	after := before
	after.Exists, after.Progress = true, plan.Progress
	if plan.SkipStatus && before.Exists && before.Status != "" {
		after.Status = before.Status
	} else {
		after.Status = malPlaybackStatus(plan, reading)
	}
	after.PlaybackFields = nil
	if volumes != nil && !plan.SkipProgress {
		after.Volumes = *volumes
	}
	if plan.StartedAt != nil {
		after.StartedAt = plan.StartedAt
		after.PlaybackFields = append(after.PlaybackFields, "started_at")
	}
	if plan.FinishedAt != nil {
		after.FinishedAt = plan.FinishedAt
		after.PlaybackFields = append(after.PlaybackFields, "finished_at")
	}
	if plan.Repeats != nil {
		after.Repeats = *plan.Repeats
		after.PlaybackFields = append(after.PlaybackFields, "repeats")
	}
	if plan.Rewatching != nil {
		after.Rewatching = *plan.Rewatching
		after.PlaybackFields = append(after.PlaybackFields, "rewatching")
	}
	return after
}

func verifyMALAnimePlayback(entry *gomal.AnimeListStatus, plan *model.PlaybackPlan) error {
	if entry == nil || !plan.SkipStatus && entry.Status != malPlaybackStatus(plan, false) || !plan.SkipProgress && entry.NumEpisodesWatched != plan.Progress {
		return errors.New("MAL did not confirm the requested playback state")
	}
	if plan.Repeats != nil && entry.NumTimesRewatched != *plan.Repeats {
		return errors.New("MAL did not confirm the repeat count")
	}
	if plan.Rewatching != nil && entry.IsRewatching != *plan.Rewatching {
		return errors.New("MAL did not confirm the rewatch flag")
	}
	if plan.StartedAt != nil && entry.StartDate != *plan.StartedAt {
		return errors.New("MAL did not confirm the started date")
	}
	if plan.FinishedAt != nil && entry.FinishDate != *plan.FinishedAt {
		return errors.New("MAL did not confirm the finished date")
	}
	return nil
}

func verifyMALMangaPlayback(entry *gomal.MangaListStatus, plan *model.PlaybackPlan) error {
	if entry == nil || !plan.SkipStatus && entry.Status != malPlaybackStatus(plan, true) || !plan.SkipProgress && entry.NumChaptersRead != plan.Progress {
		return errors.New("MAL did not confirm the requested reading state")
	}
	if plan.StartedAt != nil && entry.StartDate != *plan.StartedAt {
		return errors.New("MAL did not confirm the started date")
	}
	if plan.FinishedAt != nil && entry.FinishDate != *plan.FinishedAt {
		return errors.New("MAL did not confirm the finished date")
	}
	if plan.Rewatching != nil && entry.IsRereading != *plan.Rewatching {
		return errors.New("MAL did not confirm the reread flag")
	}
	return nil
}

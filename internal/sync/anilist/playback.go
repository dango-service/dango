package anilist

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync/playback"
	goanilist "github.com/dango-service/go-anilist"
)

func aniListPlaybackState(entry *goanilist.MediaListEntry) database.TrackerState {
	if entry == nil {
		return database.TrackerState{}
	}
	return database.TrackerState{Exists: true, EntryID: entry.ID, Status: string(entry.Status),
		Progress: entry.Progress, Volumes: entry.ProgressVolumes, Repeats: entry.Repeat,
		Rewatching: entry.Status == goanilist.MediaListStatusRepeating, Private: entry.Private,
		StartedAt: aniListDateString(entry.StartedAt), FinishedAt: aniListDateString(entry.CompletedAt)}
}

func aniListDateString(date *goanilist.FuzzyDate) *string {
	value := ""
	if date != nil {
		year, month, day := 0, 0, 0
		if date.Year != nil {
			year = *date.Year
		}
		if date.Month != nil {
			month = *date.Month
		}
		if date.Day != nil {
			day = *date.Day
		}
		if year != 0 || month != 0 || day != 0 {
			value = fmt.Sprintf("%04d-%02d-%02d", year, month, day)
		}
	}
	return &value
}

func aniListDateInput(value *string) (*goanilist.FuzzyDate, error) {
	if value == nil {
		return nil, nil
	}
	if *value == "" {
		return &goanilist.FuzzyDate{}, nil
	}
	parts := strings.Split(*value, "-")
	if len(parts) != 3 {
		return nil, errors.New("invalid playback date")
	}
	values := [3]int{}
	for index, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("invalid playback date: %w", err)
		}
		values[index] = number
	}
	return &goanilist.FuzzyDate{Year: &values[0], Month: &values[1], Day: &values[2]}, nil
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
		return playback.BuildPlan(playback.Input{Before: effectiveBefore, Progress: item.EpisodeNumber, Total: total, TotalVolumes: totalVolumes,
			Volume: item.VolumeNumber, TargetFinished: finished, ValidateTotal: validateTotal, ReceivedAt: item.CreatedAt, DirectLive: strings.HasPrefix(item.IdempotencyKey, model.DirectVideoKeyPrefix), Reading: model.IsReadingMediaType(item.MediaType), Settings: *settings, Rules: *rules,
			Observation: observation, Cursor: cursor})
	})
	if err != nil {
		return nil, err
	}
	if plan != nil && plan.SkipReason != "" {
		return plan, fmt.Errorf("%w: %s", outbox.ErrSuperseded, plan.SkipReason)
	}
	if plan == nil || plan.Skip {
		return plan, fmt.Errorf("%w: AniList has progress=%d volumes=%d status=%q; received progress=%d", outbox.ErrSuperseded, before.Progress, before.Volumes, before.Status, item.EpisodeNumber)
	}
	return plan, nil
}

func aniListPlanAfter(before database.TrackerState, plan *model.PlaybackPlan, volumes *int) database.TrackerState {
	after := before
	after.Exists, after.Status, after.Progress = true, plan.Status, plan.Progress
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

func verifyAniListPlayback(entry *goanilist.MediaListEntry, plan *model.PlaybackPlan) error {
	if entry == nil || !plan.SkipStatus && string(entry.Status) != plan.Status || !plan.SkipProgress && entry.Progress != plan.Progress {
		return errors.New("AniList did not confirm the requested playback state")
	}
	if plan.Repeats != nil && entry.Repeat != *plan.Repeats {
		return errors.New("AniList did not confirm the repeat count")
	}
	if plan.StartedAt != nil && *aniListDateString(entry.StartedAt) != *plan.StartedAt {
		return errors.New("AniList did not confirm the started date")
	}
	if plan.FinishedAt != nil && *aniListDateString(entry.CompletedAt) != *plan.FinishedAt {
		return errors.New("AniList did not confirm the finished date")
	}
	return nil
}

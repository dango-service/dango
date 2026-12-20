package mal

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	gomal "github.com/dango-service/go-myanimelist"
)

func (d *Dispatcher) dispatchManual(ctx context.Context, client *gomal.Client, item *model.OutboxItem) error {
	return d.dispatchManualWithRequest(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchManualWithRequest(ctx context.Context, client *gomal.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	mediaID, err := strconv.Atoi(strings.TrimPrefix(item.TargetMediaID, "mal:"))
	if err != nil || mediaID <= 0 || !strings.HasPrefix(item.TargetMediaID, "mal:") {
		return errors.New("MAL correction needs a catalog ID")
	}
	desired := ""
	if req != nil && req.Status != "" {
		desired = req.Status
	} else {
		desired, err = d.db.GetManualCorrection(ctx, item.ID)
		if err != nil {
			return err
		}
	}
	if item.MediaType == "edit_manga" {
		statuses := map[string]string{"CURRENT": gomal.MangaStatusReading, "COMPLETED": gomal.MangaStatusCompleted,
			"PAUSED": gomal.MangaStatusOnHold, "DROPPED": gomal.MangaStatusDropped, "PLANNING": gomal.MangaStatusPlanToRead, "REPEATING": gomal.MangaStatusReading}
		status, ok := statuses[desired]
		if !ok {
			return fmt.Errorf("unsupported MAL manga correction status %q", desired)
		}
		manga, _, err := client.Manga.GetByID(ctx, mediaID, malMangaStatusFields)
		if err != nil {
			return err
		}
		if manga == nil {
			return errors.New("MAL returned no manga")
		}
		before := database.TrackerState{}
		if state := manga.MyListStatus; state != nil {
			before = malMangaPlaybackState(state)
		}
		if err := d.db.SupersedePlaybackPlans(ctx, item.UserID, "myanimelist", item.TargetMediaID, true); err != nil {
			return err
		}
		rewatching := desired == "REPEATING"
		if before.Exists && before.Status == status && before.Progress == item.EpisodeNumber && before.Rewatching == rewatching {
			return nil
		}
		after := before
		after.Exists, after.Status, after.Progress, after.Rewatching = true, status, item.EpisodeNumber, rewatching
		after.PlaybackFields = []string{"rewatching"}
		if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
			return err
		}
		progress := item.EpisodeNumber
		updated, _, err := client.Manga.UpdateStatus(ctx, mediaID, &gomal.UpdateMangaStatusInput{Status: &status, NumChaptersRead: &progress, IsRereading: &rewatching})
		if err == nil && (updated == nil || updated.NumChaptersRead != progress || updated.Status != status || updated.IsRereading != rewatching) {
			return errors.New("MAL did not confirm the requested reading correction")
		}
		return err
	}
	statuses := map[string]string{"CURRENT": gomal.AnimeStatusWatching, "COMPLETED": gomal.AnimeStatusCompleted,
		"PAUSED": gomal.AnimeStatusOnHold, "DROPPED": gomal.AnimeStatusDropped, "PLANNING": gomal.AnimeStatusPlanToWatch, "REPEATING": gomal.AnimeStatusWatching}
	status, ok := statuses[desired]
	if !ok {
		return fmt.Errorf("unsupported MAL anime correction status %q", desired)
	}
	anime, _, err := client.Anime.GetByID(ctx, mediaID, malAnimeStatusFields)
	if err != nil {
		return err
	}
	if anime == nil {
		return errors.New("MAL returned no anime")
	}
	before := database.TrackerState{}
	if state := anime.MyListStatus; state != nil {
		before = malAnimePlaybackState(state)
	}
	if err := d.db.SupersedePlaybackPlans(ctx, item.UserID, "myanimelist", item.TargetMediaID); err != nil {
		return err
	}
	rewatching := desired == "REPEATING"
	if before.Exists && before.Status == status && before.Progress == item.EpisodeNumber && before.Rewatching == rewatching {
		return nil
	}
	after := before
	after.Exists, after.Status, after.Progress, after.Rewatching = true, status, item.EpisodeNumber, rewatching
	after.PlaybackFields = []string{"rewatching"}
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		return err
	}
	progress := item.EpisodeNumber
	_, _, err = client.Anime.UpdateStatus(ctx, mediaID, &gomal.UpdateStatusInput{Status: &status, NumWatchedEpisodes: &progress, IsRewatching: &rewatching})
	return err
}

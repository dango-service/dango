package mal

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	gomal "github.com/dango-service/go-myanimelist"
)

func (d *Dispatcher) dispatchPlan(ctx context.Context, client *gomal.Client, item *model.OutboxItem) error {
	mediaID, err := strconv.Atoi(strings.TrimPrefix(item.TargetMediaID, "mal:"))
	if err != nil || mediaID <= 0 || !strings.HasPrefix(item.TargetMediaID, "mal:") {
		return errors.New("MAL plan needs a catalog ID")
	}
	before := database.TrackerState{}
	if item.MediaType == "plan_manga" {
		manga, _, err := client.Manga.GetByID(ctx, mediaID, malMangaStatusFields)
		if err != nil {
			return err
		}
		if manga == nil {
			return errors.New("MAL returned no manga")
		}
		if manga.MyListStatus != nil {
			return outbox.ErrSuperseded
		}
		status, progress := gomal.MangaStatusPlanToRead, 0
		if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before,
			After: database.TrackerState{Exists: true, Status: status, Progress: 0, Volumes: before.Volumes}}); err != nil {
			return err
		}
		_, _, err = client.Manga.UpdateStatus(ctx, mediaID, &gomal.UpdateMangaStatusInput{Status: &status, NumChaptersRead: &progress})
		return err
	}
	anime, _, err := client.Anime.GetByID(ctx, mediaID, malAnimeStatusFields)
	if err != nil {
		return err
	}
	if anime == nil {
		return errors.New("MAL returned no anime")
	}
	if anime.MyListStatus != nil {
		return outbox.ErrSuperseded
	}
	status, progress := gomal.AnimeStatusPlanToWatch, 0
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before,
		After: database.TrackerState{Exists: true, Status: status, Progress: 0}}); err != nil {
		return fmt.Errorf("save MAL plan undo state: %w", err)
	}
	_, _, err = client.Anime.UpdateStatus(ctx, mediaID, &gomal.UpdateStatusInput{Status: &status, NumWatchedEpisodes: &progress})
	return err
}

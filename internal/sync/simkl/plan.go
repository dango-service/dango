package simkl

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/providers/contracts"
	gosimkl "github.com/dango-service/go-simkl"
)

func (d *Dispatcher) dispatchPlan(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem) error {
	kind := strings.TrimPrefix(item.MediaType, "plan_")
	if kind != "anime" && kind != "show" && kind != "movie" {
		return contracts.ErrNotSupported
	}
	id, err := strconv.Atoi(strings.TrimPrefix(item.TargetMediaID, "simkl:"))
	if err != nil || id <= 0 || !strings.HasPrefix(item.TargetMediaID, "simkl:") {
		if kind != "anime" {
			return errors.New("Simkl planning requires a verified native catalog ID")
		}
		service, externalID, ok := strings.Cut(item.MediaItemID, ":")
		if !ok || (service != "anilist" && service != "mal") || externalID == "" {
			return errors.New("Simkl plan needs a Simkl, AniList, or MAL catalog ID")
		}
		results, _, lookupErr := client.Search.FindByExternalID(ctx, service, externalID)
		if lookupErr != nil {
			return fmt.Errorf("resolve Simkl watchlist ID from %s:%s: %w", service, externalID, lookupErr)
		}
		for _, result := range results {
			if result == nil || result.IDs.PrimaryID() <= 0 || result.Type != "anime" {
				continue
			}
			if id != 0 && id != result.IDs.PrimaryID() {
				return errors.New("multiple Simkl anime match this external ID")
			}
			id = result.IDs.PrimaryID()
		}
		if id <= 0 {
			return errors.New("no Simkl anime matches this external ID")
		}
		item.TargetMediaID = fmt.Sprintf("simkl:%d", id)
		if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
			return err
		}
	}
	probe := *item
	probe.MediaType = kind
	current, err := ReadWatchState(ctx, client, &probe, id, 0)
	if err != nil {
		return err
	}
	if current.Exists {
		return outbox.ErrSuperseded
	}
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: current,
		After: database.TrackerState{Exists: true, Status: "plantowatch", Progress: 0}}); err != nil {
		return fmt.Errorf("save Simkl plan undo state: %w", err)
	}
	entry := &gosimkl.SyncItem{Title: item.SeriesTitle, IDs: gosimkl.IDs{Simkl: id}}
	input := &gosimkl.AddToListInput{To: "plantowatch"}
	switch kind {
	case "anime":
		input.Anime = []*gosimkl.SyncItem{entry}
	case "show":
		input.Shows = []*gosimkl.SyncItem{entry}
	case "movie":
		input.Movies = []*gosimkl.SyncItem{entry}
	}
	result, _, err := client.Sync.AddToList(ctx, input)
	if err == nil {
		added := false
		if result != nil {
			for _, value := range result.Added {
				if entries, ok := value.([]any); ok && len(entries) > 0 {
					added = true
				}
			}
		}
		if !added {
			return errors.New("Simkl did not add this anime to Plan to Watch")
		}
	}
	if err == nil && kind != "anime" {
		confirmed, readErr := ReadWatchState(ctx, client, &probe, id, 0)
		if readErr != nil {
			return readErr
		}
		if !confirmed.Exists || confirmed.Status != "plantowatch" || confirmed.Progress != 0 {
			return errors.New("Simkl did not confirm the planned title")
		}
	}
	return err
}

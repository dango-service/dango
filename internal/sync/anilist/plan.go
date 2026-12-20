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
	"github.com/dango-service/dango/internal/providers/contracts"
	anilist "github.com/dango-service/go-anilist"
)

func (d *Dispatcher) dispatchPlan(ctx context.Context, client *anilist.Client, item *model.OutboxItem, requests ...*contracts.SyncRequest) error {
	private := len(requests) > 0 && requests[0] != nil && requests[0].Private
	mediaID, err := strconv.Atoi(strings.TrimPrefix(item.TargetMediaID, "anilist:"))
	if err != nil || mediaID <= 0 || !strings.HasPrefix(item.TargetMediaID, "anilist:") {
		return errors.New("AniList plan needs a catalog ID")
	}
	viewer, _, err := client.User.CurrentUser(ctx)
	if err != nil {
		return err
	}
	if viewer == nil {
		return errors.New("AniList returned no user")
	}
	before := database.TrackerState{}
	entry, _, err := client.MediaList.GetEntry(ctx, viewer.ID, mediaID)
	if err != nil && !errors.Is(err, anilist.ErrNotFound) {
		return err
	}
	if entry != nil {
		if private && (entry.Private == nil || !*entry.Private) {
			value := true
			updated, _, err := client.MediaList.SaveEntry(ctx, anilist.SaveMediaListEntryInput{MediaID: mediaID, Private: &value})
			if err != nil {
				return err
			}
			if updated == nil || updated.Private == nil || !*updated.Private {
				return errors.New("AniList did not confirm the requested privacy")
			}
		}
		// Importing a watchlist adds missing entries; any existing list entry
		// belongs to the user, including paused or dropped titles at zero.
		return outbox.ErrSuperseded
	}
	status, progress := anilist.MediaListStatusPlanning, 0
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before,
		After: database.TrackerState{Exists: true, Status: string(status), Progress: 0, Volumes: before.Volumes}}); err != nil {
		return fmt.Errorf("save AniList plan undo state: %w", err)
	}
	input := anilist.SaveMediaListEntryInput{MediaID: mediaID, Status: &status, Progress: &progress}
	if private {
		input.Private = &private
	}
	updated, _, err := client.MediaList.SaveEntry(ctx, input)
	if err == nil && private && (updated == nil || updated.Private == nil || !*updated.Private) {
		return errors.New("AniList did not confirm the requested privacy")
	}
	return err
}

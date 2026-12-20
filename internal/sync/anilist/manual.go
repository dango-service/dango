package anilist

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	anilist "github.com/dango-service/go-anilist"
)

func (d *Dispatcher) dispatchManual(ctx context.Context, client *anilist.Client, item *model.OutboxItem) error {
	return d.dispatchManualWithRequest(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchManualWithRequest(ctx context.Context, client *anilist.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	mediaID, err := strconv.Atoi(strings.TrimPrefix(item.TargetMediaID, "anilist:"))
	if err != nil || mediaID <= 0 || !strings.HasPrefix(item.TargetMediaID, "anilist:") {
		return errors.New("AniList correction needs a catalog ID")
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
	statuses := map[string]anilist.MediaListStatus{
		"CURRENT": anilist.MediaListStatusCurrent, "COMPLETED": anilist.MediaListStatusCompleted,
		"PAUSED": anilist.MediaListStatusPaused, "DROPPED": anilist.MediaListStatusDropped,
		"PLANNING": anilist.MediaListStatusPlanning, "REPEATING": anilist.MediaListStatusRepeating,
	}
	status, ok := statuses[desired]
	if !ok {
		return fmt.Errorf("unsupported AniList correction status %q", desired)
	}
	viewer, _, err := client.User.CurrentUser(ctx)
	if err != nil {
		return err
	}
	if viewer == nil {
		return errors.New("AniList returned no user")
	}
	entry, _, err := client.MediaList.GetEntry(ctx, viewer.ID, mediaID)
	if err != nil && !errors.Is(err, anilist.ErrNotFound) {
		return err
	}
	before := database.TrackerState{}
	if entry != nil {
		before = aniListPlaybackState(entry)
	}
	if err := d.db.SupersedePlaybackPlans(ctx, item.UserID, "anilist", item.TargetMediaID, item.MediaType == "edit_manga"); err != nil {
		return err
	}
	private := req != nil && req.Private
	if before.Exists && before.Status == string(status) && before.Progress == item.EpisodeNumber && (!private || entry.Private != nil && *entry.Private) {
		return nil
	}
	after := before
	after.Exists, after.Status, after.Progress, after.Rewatching = true, string(status), item.EpisodeNumber, desired == "REPEATING"
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		return err
	}
	progress := item.EpisodeNumber
	input := anilist.SaveMediaListEntryInput{MediaID: mediaID, Status: &status, Progress: &progress}
	if private {
		input.Private = &private
	}
	updated, _, err := client.MediaList.SaveEntry(ctx, input)
	if err == nil && private && (updated == nil || updated.Private == nil || !*updated.Private) {
		return errors.New("AniList did not confirm the requested privacy")
	}
	if item.MediaType == "edit_manga" && err == nil && (updated == nil || updated.Status != status || updated.Progress != progress) {
		return errors.New("AniList did not confirm the requested reading correction")
	}
	return err
}

package simkl

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	gosimkl "github.com/dango-service/go-simkl"
)

func (d *Dispatcher) dispatchManual(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem) error {
	return d.dispatchManualWithRequest(ctx, client, item, nil)
}

func (d *Dispatcher) dispatchManualWithRequest(ctx context.Context, client *gosimkl.Client, item *model.OutboxItem, req *contracts.SyncRequest) error {
	if item.EpisodeNumber < 0 || item.EpisodeNumber > 10000 {
		return errors.New("Simkl correction progress must be between 0 and 10000")
	}
	desired := ""
	if req != nil && req.Status != "" {
		desired = req.Status
	} else {
		var err error
		desired, err = d.db.GetManualCorrection(ctx, item.ID)
		if err != nil {
			return err
		}
	}
	// Simkl's normal list status has no rewatching value. An explicit Dango
	// correction uses watching without requesting its premium rewatch feature.
	statuses := map[string]string{"CURRENT": "watching", "REPEATING": "watching", "COMPLETED": "completed", "PAUSED": "hold", "DROPPED": "dropped", "PLANNING": "plantowatch"}
	status, ok := statuses[desired]
	if !ok {
		return fmt.Errorf("unsupported Simkl correction status %q", desired)
	}
	id, err := strconv.Atoi(strings.TrimPrefix(item.TargetMediaID, "simkl:"))
	if err != nil || id <= 0 || !strings.HasPrefix(item.TargetMediaID, "simkl:") {
		service, externalID, ok := strings.Cut(item.MediaItemID, ":")
		if !ok || (service != "anilist" && service != "mal") {
			return errors.New("Simkl correction needs an AniList, MAL, or Simkl ID")
		}
		found, _, err := client.Search.FindByExternalID(ctx, service, externalID)
		if err != nil {
			return err
		}
		for _, result := range found {
			if result != nil && result.Type == "anime" && result.IDs.PrimaryID() > 0 {
				if id > 0 && id != result.IDs.PrimaryID() {
					return errors.New("multiple Simkl anime match this ID")
				}
				id = result.IDs.PrimaryID()
			}
		}
		if id <= 0 {
			return errors.New("Simkl has no anime matching this ID")
		}
		item.TargetMediaID = fmt.Sprintf("simkl:%d", id)
		if err := d.db.UpdateOutboxTargetMediaID(ctx, item.ID, item.TargetMediaID); err != nil {
			return err
		}
	}
	probe := *item
	probe.MediaType = "anime"
	before, err := ReadWatchState(ctx, client, &probe, id, 0)
	if err != nil {
		return err
	}
	regular := make([]database.TrackerEpisode, 0, len(before.Episodes))
	after := database.TrackerState{Exists: true, Status: status, Progress: item.EpisodeNumber}
	for _, episode := range before.Episodes {
		switch episode.Season {
		case 0:
			// Specials have their own numbering and do not count toward regular
			// anime progress. Keep them in the undo state without changing them.
			after.Episodes = append(after.Episodes, episode)
		case 1:
			regular = append(regular, episode)
		default:
			return errors.New("Simkl correction cannot safely change an anime with multiple seasons")
		}
	}
	if before.Progress > len(regular) && item.EpisodeNumber < before.Progress {
		return errors.New("Simkl does not expose the original watched episodes for this title; reducing progress would be unsafe")
	}
	want := make(map[int]bool, item.EpisodeNumber)
	if item.EpisodeNumber == before.Progress {
		for _, episode := range regular {
			want[episode.Number] = true
			after.Episodes = append(after.Episodes, episode)
		}
	} else if before.Progress > len(regular) {
		for _, episode := range regular {
			want[episode.Number] = true
			after.Episodes = append(after.Episodes, episode)
		}
		for number := before.Progress + 1; number <= item.EpisodeNumber; number++ {
			want[number] = true
			after.Episodes = append(after.Episodes, database.TrackerEpisode{Season: 1, Number: number})
		}
	} else {
		for number := 1; number <= item.EpisodeNumber; number++ {
			want[number] = true
			after.Episodes = append(after.Episodes, database.TrackerEpisode{Season: 1, Number: number})
		}
	}
	have := make(map[int]bool, len(regular))
	remove := []gosimkl.SyncEpisode{}
	for _, episode := range regular {
		have[episode.Number] = true
		if !want[episode.Number] {
			remove = append(remove, gosimkl.SyncEpisode{Number: episode.Number})
		}
	}
	add := []gosimkl.SyncEpisode{}
	for number := 1; number <= item.EpisodeNumber; number++ {
		if want[number] && !have[number] {
			add = append(add, gosimkl.SyncEpisode{Number: number})
		}
	}
	if before.Exists && before.Status == status && len(remove) == 0 && len(add) == 0 {
		return nil
	}
	if err := d.db.SaveUndoSnapshot(ctx, database.UndoSnapshot{EventID: item.ID, TargetMediaID: item.TargetMediaID, Before: before, After: after}); err != nil {
		return err
	}
	entry := &gosimkl.SyncItem{IDs: gosimkl.IDs{Simkl: id}}
	if len(remove) > 0 {
		entry.Episodes = remove
		result, _, err := client.Sync.RemoveHistory(ctx, &gosimkl.HistoryInput{Anime: []*gosimkl.SyncItem{entry}})
		if err != nil {
			return fmt.Errorf("remove Simkl episodes: %w", err)
		}
		if err := checkSyncResult(result); err != nil {
			return fmt.Errorf("remove Simkl episodes: %w", err)
		}
	}
	if len(add) > 0 {
		entry.Episodes = add
		result, _, err := client.Sync.AddHistory(ctx, &gosimkl.HistoryInput{Anime: []*gosimkl.SyncItem{entry}})
		if err != nil {
			return fmt.Errorf("add Simkl episodes: %w", err)
		}
		if err := checkSyncResult(result); err != nil {
			return fmt.Errorf("add Simkl episodes: %w", err)
		}
	}
	entry.Episodes = nil
	result, _, err := client.Sync.AddToList(ctx, &gosimkl.AddToListInput{To: status, Anime: []*gosimkl.SyncItem{entry}})
	if err != nil {
		return err
	}
	if err := checkSyncResult(result); err != nil {
		return fmt.Errorf("set Simkl watchlist status: %w", err)
	}
	added := false
	if result != nil {
		for _, value := range result.Added {
			if entries, ok := value.([]any); ok && len(entries) > 0 {
				added = true
			}
		}
	}
	if !added {
		return errors.New("Simkl did not accept the requested watchlist status")
	}
	current, err := ReadWatchState(ctx, client, &probe, id, 0)
	if err != nil {
		return fmt.Errorf("verify Simkl correction: %w", err)
	}
	if !current.Exists || current.Status != after.Status || current.Progress != after.Progress || !sameEpisodeHistory(current.Episodes, after.Episodes) {
		return fmt.Errorf("Simkl did not apply the requested correction: wanted %s progress %d, got %s progress %d", after.Status, after.Progress, current.Status, current.Progress)
	}
	return nil
}

// A successful HTTP status can still contain rejected titles or episodes.
// Zero additions/deletions are valid when a previous attempt already applied.
func checkSyncResult(result *gosimkl.SyncResult) error {
	if result == nil {
		return errors.New("Simkl returned no sync result")
	}
	for kind, rejected := range result.NotFound {
		switch value := rejected.(type) {
		case nil:
			continue
		case []any:
			if len(value) == 0 {
				continue
			}
		case map[string]any:
			if len(value) == 0 {
				continue
			}
		}
		return fmt.Errorf("Simkl did not find requested %s (not_found)", kind)
	}
	return nil
}

func sameEpisodeHistory(left, right []database.TrackerEpisode) bool {
	if len(left) != len(right) {
		return false
	}
	episodes := make(map[database.TrackerEpisode]int, len(left))
	for _, episode := range left {
		episodes[episode]++
	}
	for _, episode := range right {
		if episodes[episode] == 0 {
			return false
		}
		episodes[episode]--
	}
	return true
}

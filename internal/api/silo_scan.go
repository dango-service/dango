package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
	silomod "github.com/dango-service/dango/internal/providers/libraries/silo"
	"github.com/google/uuid"
)

// Serialize full/poll reads of one binding, including manual and scheduled scans.
var siloScanLocks sync.Map

func (s *Server) runSiloScan(w http.ResponseWriter, r *http.Request, u *model.User, trigger ScanTrigger, conn *model.MediaConnection, mod contracts.LibraryModule) {
	lockKey := fmt.Sprintf("%p:%s:%s", s.db, u.ID, conn.ID)
	if _, busy := siloScanLocks.LoadOrStore(lockKey, true); busy {
		writeError(w, 409, "A Silo scan is already running for this connection")
		return
	}
	defer siloScanLocks.Delete(lockKey)
	rules, err := s.db.GetSyncRules(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Could not read synchronization rules")
		return
	}
	trackers, err := s.db.GetTrackersByUserID(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "Could not read trackers")
		return
	}
	// Read routing once, distinguishing an explicit empty allowlist from a
	// persistence/decoding failure. A broken configuration must hold the checkpoint.
	rawRoutes, err := s.db.GetSetting(r.Context(), "sync_routing_"+u.ID)
	if err != nil {
		writeError(w, 500, "Could not read Silo library routes")
		return
	}
	var routes map[string][]string
	if strings.TrimSpace(rawRoutes) != "" {
		if err := json.Unmarshal([]byte(rawRoutes), &routes); err != nil {
			writeError(w, 500, "Invalid saved Silo library routes")
			return
		}
	}
	client, err := s.siloClient(conn)
	if err != nil {
		writeError(w, 500, "Could not read Silo credentials")
		return
	}
	available, err := client.Library.List(r.Context())
	if err != nil {
		s.writeSiloError(w, err)
		return
	}
	var libraries []string
	for _, library := range available {
		if silomod.VideoLibrary(library.Type) && len(routes[model.LibraryRouteKey("silo", conn.ID, library.ID)]) > 0 {
			libraries = append(libraries, library.ID)
		}
	}
	slices.Sort(libraries)
	if len(libraries) == 0 {
		writeJSON(w, 200, map[string]any{"status": "empty", "source": "silo", "queued_tasks": 0, "tasks_queued": 0, "reviews_created": 0, "reason": "Enable Silo library routes in Sync Routing before synchronizing"})
		return
	}
	token, err := crypto.Decrypt(conn.ServerToken, s.encKey)
	if err != nil {
		writeError(w, 500, "Could not read Silo credentials")
		return
	}
	lib, err := mod.OpenConnection(r.Context(), contracts.ConnectionBinding{ConnectionID: conn.ID, UserID: u.ID, ServerURL: conn.ServerURL, ProfileID: conn.RemoteUserID, Token: token, Scopes: libraries})
	if err != nil {
		s.writeSiloError(w, err)
		return
	}
	scopeLibraries, _ := json.Marshal(libraries)
	mode := "full"
	if strings.Contains(r.URL.Path, "poll") || r.URL.Query().Get("recent") == "true" || r.URL.Query().Get("poll") == "true" {
		mode = "poll"
	}
	checkpointKey := "silo_playback_checkpoint_" + u.ID + "_" + conn.ID
	watermarks, err := s.playbackCheckpoints(r.Context(), checkpointKey, conn, trackers)
	if err != nil {
		writeError(w, 500, "Could not load Silo playback routes")
		return
	}
	checkpoint := int64(0)
	if mode == "poll" {
		raw, e := watermarks.load(r.Context(), s.db)
		if e != nil {
			writeError(w, 500, "Could not read Silo checkpoint")
			return
		}
		if raw != "" {
			checkpoint, e = strconv.ParseInt(raw, 10, 64)
			if e != nil {
				writeError(w, 500, "Invalid Silo checkpoint")
				return
			}
		}
	}
	scope := scanContinuationScope{DestinationScope: watermarks.signature, Provider: "silo", UserID: u.ID, ConnectionID: conn.ID, ServerURL: conn.ServerURL, ProfileID: conn.RemoteUserID, ProfileUser: conn.RemoteUsername, Mode: mode, AllowedLibs: string(scopeLibraries), BaseCheckpointUnix: checkpoint}
	key := scanContinuationKey("silo", mode, u.ID, conn.ID)
	state, cursor, since, until, resumed, code, msg := s.loadScanContinuation(r.Context(), key, scope, r.URL.Query().Get("cursor"))
	if msg != "" {
		writeError(w, code, msg)
		return
	}
	if !resumed {
		until = time.Now().UTC().Unix()
		if checkpoint > 120 {
			since = checkpoint - 120
		} else if mode == "poll" && until > 300 {
			since = until - 300
		}
	}
	baseReq := contracts.ScanRequest{Trigger: string(trigger), Limit: 50, Until: time.Unix(until, 0).UTC(), VerifyExclusions: syncRulesHaveExclusions(rules)}
	if since > 0 {
		baseReq.Since = time.Unix(since, 0).UTC()
	}
	var anchors []scanAnchor
	incomplete := false
	warnings := []string{}
	if resumed {
		var ecode int
		var emsg string
		cursor, anchors, incomplete, warnings, ecode, emsg = s.realignScanContinuation(r.Context(), lib, baseReq, state, cursor)
		if emsg != "" {
			if pause := s.siloPauseForURL(conn.ServerURL); pause != nil {
				s.writeSiloError(w, pause)
			} else {
				writeError(w, ecode, emsg)
			}
			return
		}
	}
	ctx, collector := withScanHistoryBatches(r.Context(), "silo", conn.ID)
	queued, checked, skipped := 0, 0, 0
	exhausted := false
	lastCursor := cursor
	seen := map[string]bool{cursor: true}
	for n := 0; n < s.scanPageLimit(); n++ {
		if err := ctx.Err(); err != nil {
			writeError(w, 408, "Silo scan cancelled")
			return
		}
		req := baseReq
		req.Cursor = cursor
		page, e := lib.ReadObservations(ctx, req)
		if e != nil {
			if ctx.Err() != nil {
				writeError(w, 408, "Silo scan cancelled")
			} else {
				s.writeSiloError(w, e)
			}
			return
		}
		if anchor, ok := makeScanAnchor(cursor, page); ok {
			anchors = mergeScanAnchors(anchors, []scanAnchor{anchor})
		}
		incomplete = incomplete || page.IncompleteCoverage || len(page.CoverageWarnings) > 0
		warnings = append(warnings, page.CoverageWarnings...)
		for _, obs := range page.Observations {
			checked++
			meta := obs.ScanMeta
			if meta == nil || !meta.MetadataVerified {
				incomplete = true
				warnings = append(warnings, "Silo item metadata is incomplete")
				continue
			}
			if !slices.Contains(libraries, meta.LibraryID) {
				writeError(w, 502, "Silo reader returned an item outside the selected library scope")
				return
			}
			if s.isCatalogAnimeSeries(obs.MediaType, meta.SeriesProviderIDs, obs.SeasonNumber, obs.EpisodeNumber) {
				obs.MediaType = "anime"
			}
			enabled := []string{}
			for _, t := range trackers {
				if s.isTrackerEligibleForMedia(t, obs.MediaType) {
					enabled = append(enabled, t.Tracker)
				}
			}
			var selected []string
			for _, tracker := range enabled {
				for _, allowed := range routes[model.LibraryRouteKey("silo", conn.ID, meta.LibraryID)] {
					if strings.EqualFold(strings.TrimSpace(allowed), strings.TrimSpace(tracker)) {
						selected = append(selected, tracker)
						break
					}
				}
			}
			if reason := syncExclusionReason(rules, meta.Collections, meta.Tags, meta.Genres); reason != "" {
				baseKey := canonicalScanIdempotencyKey(u.ID, conn.ID, "silo", obs.SourceKey, "", obs.WatchedAt)
				s.recordExcludedTimelineEvents(ctx, u.ID, selected, obs.MediaType, obs.MediaItemID, obs.SeriesTitle, obs.Year, obs.SeasonNumber, obs.EpisodeNumber, sourceVideoFormat(meta.SourceMediaType), reason, baseKey, &obs)
				skipped++
				continue
			}
			if len(selected) == 0 {
				skipped++
				continue
			}
			for _, tracker := range selected {
				videoFormat := sourceVideoFormat(meta.SourceMediaType)
				obsForQueue := obs
				if mode == "poll" {
					obsForQueue.Historical = false
				}
				item := &model.OutboxItem{ID: uuid.NewString(), UserID: u.ID, Tracker: tracker, MediaType: obs.MediaType, VideoFormat: videoFormat, MediaItemID: obs.MediaItemID, SeriesTitle: obs.SeriesTitle, Year: obs.Year, SeasonNumber: obs.SeasonNumber, EpisodeNumber: obs.EpisodeNumber, Status: "pending", MaxRetries: 5,
					IdempotencyKey: canonicalScanIdempotencyKey(u.ID, conn.ID, "silo", obs.SourceKey, tracker, obs.WatchedAt)}
				seen, err := s.db.SiloOccurrenceQueued(ctx, item, obsForQueue)
				if err != nil {
					writeError(w, 500, "Could not check saved Silo occurrences")
					return
				}
				if seen {
					continue
				}
				if mode != "poll" && collector.collect(ctx, item, &obsForQueue) {
					continue
				}
				if err := s.db.SavePlaybackObservation(ctx, item.ID, &obsForQueue); err != nil {
					writeError(w, 500, "Could not retain Silo observation")
					return
				}
				added, e := s.outboxRepo.EnqueueWithResult(ctx, item)
				if e != nil {
					writeError(w, 500, "Could not queue Silo observation: "+e.Error())
					return
				}
				if added {
					queued++
				}
			}
			// Local library_entries rows are updated only after >= 1 tracker confirms the sync.
		}
		lastCursor = cursor
		if !page.HasMore {
			exhausted = true
			break
		}
		if page.NextCursor == "" || seen[page.NextCursor] {
			writeError(w, 502, "Silo pagination did not advance")
			return
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
	count, err := collector.flush(ctx, s)
	if err != nil {
		writeError(w, 500, "Could not retain Silo history batch: "+err.Error())
		return
	}
	queued += count
	status := "completed"
	if mode == "poll" {
		status = "ok"
	}
	advanced := false
	if !exhausted || incomplete {
		status = "partial"
	}
	if !incomplete {
		if !exhausted {
			if err := s.saveScanContinuation(ctx, key, scope, since, until, cursor, lastCursor, anchors); err != nil {
				writeError(w, 500, "Could not save Silo continuation")
				return
			}
		} else {
			// Save the checkpoint only after all batches are durable. Keeping the
			// continuation after a failed clear is safe: its base no longer matches.
			if err := watermarks.save(ctx, s.db, until); err != nil {
				writeError(w, 500, "Could not confirm Silo checkpoint")
				return
			}
			advanced = true
			if err := s.clearScanContinuation(ctx, key); err != nil {
				writeError(w, 500, "Could not clear Silo continuation")
				return
			}
		}
	} else {
		if err := s.clearScanContinuation(ctx, key); err != nil {
			writeError(w, 500, "Could not invalidate incomplete Silo continuation")
			return
		}
	}
	level := "INFO"
	if trigger == TriggerScheduled {
		level = "DEBUG"
	}
	s.Log(level, "SCAN", fmt.Sprintf("Silo %s scan for %q: checked %d completed items, queued %d tracker tasks, skipped %d, status=%s", mode, u.Username, checked, queued, skipped, status))
	response := map[string]any{"status": status, "source": "silo", "history_items": checked, "checked_count": checked, "queued_tasks": queued, "tasks_queued": queued, "reviews_created": 0, "skipped_count": skipped, "has_more": !exhausted, "incomplete_coverage": incomplete || !exhausted, "poll_checkpoint_advanced": advanced, "coverage_warnings": warnings}
	if mode == "poll" {
		response["scan_mode"] = "recent_history"
	}
	if !exhausted && !incomplete {
		response["next_cursor"] = cursor
	}
	writeJSON(w, 200, response)
}

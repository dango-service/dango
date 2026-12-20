package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

var ErrWatchlistBusy = errors.New("watchlist scan is already running or its lease changed")

func WatchlistScopeKey(s model.WatchlistScope) string {
	b, _ := json.Marshal(s)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

type WatchlistScan struct {
	Scope                                       model.WatchlistScope
	Key, Fingerprint, Cursor, Lease, Generation string
	PolicyRevision                              int
}

// BeginWatchlistScan claims one source. Configuration changes invalidate only
// its continuation, never previous source decisions or imported entries.
func (d *DB) BeginWatchlistScan(ctx context.Context, scope model.WatchlistScope, fingerprint string) (*WatchlistScan, error) {
	if scope.UserID == "" || scope.Provider == "" || scope.ConnectionID == "" || scope.ProfileID == "" || scope.ServerURL == "" || fingerprint == "" {
		return nil, errors.New("watchlist requires a complete source scope and policy fingerprint")
	}
	s := &WatchlistScan{Scope: scope, Key: WatchlistScopeKey(scope), Fingerprint: fingerprint, Lease: uuid.NewString()}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var oldFingerprint string
	var until int64
	err = tx.QueryRowContext(ctx, `SELECT fingerprint,cursor,generation,lease_until FROM watchlist_scans WHERE scope_key=?`, s.Key).Scan(&oldFingerprint, &s.Cursor, &s.Generation, &until)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if until > time.Now().Unix() {
		return nil, ErrWatchlistBusy
	}
	if oldFingerprint != fingerprint || s.Generation == "" {
		s.Cursor, s.Generation = "", uuid.NewString()
		if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_scan_cursors WHERE scope_key=?`, s.Key); err != nil {
			return nil, err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO watchlist_scans(scope_key,user_id,fingerprint,cursor,generation,lease,lease_until) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(scope_key) DO UPDATE SET fingerprint=excluded.fingerprint,cursor=excluded.cursor,generation=excluded.generation,lease=excluded.lease,lease_until=excluded.lease_until`, s.Key, scope.UserID, fingerprint, s.Cursor, s.Generation, s.Lease, time.Now().Add(3*time.Minute).Unix())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s, nil
}

func (d *DB) ReleaseWatchlistScan(ctx context.Context, s *WatchlistScan) error {
	_, err := d.db.ExecContext(ctx, `UPDATE watchlist_scans SET lease='',lease_until=0 WHERE scope_key=? AND lease=?`, s.Key, s.Lease)
	return err
}

// CommitWatchlistPage is the persistence boundary: local entry, provenance,
// review/intent/outbox and the next cursor either all commit or all roll back.
func (d *DB) CommitWatchlistPage(ctx context.Context, s *WatchlistScan, entries []model.WatchlistImportEntry, next string, hasMore bool) (model.WatchlistImportResult, error) {
	var result model.WatchlistImportResult
	if len(next) > 128<<10 || hasMore && (next == "" || next == s.Cursor) || !hasMore && next != "" {
		return result, errors.New("watchlist returned an invalid continuation")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	var valid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_scans WHERE scope_key=? AND lease=? AND cursor=? AND generation=? AND lease_until>=?)`, s.Key, s.Lease, s.Cursor, s.Generation, time.Now().Unix()).Scan(&valid); err != nil {
		return result, err
	}
	if !valid {
		return result, ErrWatchlistBusy
	}
	if s.PolicyRevision > 0 {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_policies WHERE user_id=? AND connection_id=? AND scope_key=? AND enabled=1 AND revision=?)`, s.Scope.UserID, s.Scope.ConnectionID, s.Key, s.PolicyRevision).Scan(&valid); err != nil {
			return result, err
		}
		if !valid {
			return result, errors.New("watchlist policy changed during import; refresh and retry")
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM user_connections c JOIN users u ON u.id=c.user_id WHERE c.id=? AND c.user_id=? AND c.server_type=? AND COALESCE(NULLIF(c.remote_user_id,''),NULLIF(c.remote_username,''),CASE WHEN c.server_type='plex' THEN u.plex_user ELSE '' END)=? AND c.server_url=? AND c.is_active=1 AND u.enabled=1)`, s.Scope.ConnectionID, s.Scope.UserID, s.Scope.Provider, s.Scope.ProfileID, s.Scope.ServerURL).Scan(&valid); err != nil {
		return result, err
	}
	if !valid {
		return result, errors.New("watchlist source binding changed during the scan")
	}
	if len(entries) > 0 {
		ids := make([]string, 0, len(entries))
		for _, entry := range entries {
			ids = append(ids, entry.SourceEntryID)
		}
		sort.Strings(ids)
		raw, _ := json.Marshal(ids)
		if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_scan_cursors(scope_key,generation,cursor_hash) VALUES(?,?,?)`, s.Key, s.Generation, fmt.Sprintf("page:%x", sha256.Sum256(raw))); err != nil {
			return result, fmt.Errorf("watchlist repeated a page or failed to persist its identity: %w", err)
		}
	}
	if hasMore {
		_, err = tx.ExecContext(ctx, `INSERT INTO watchlist_scan_cursors(scope_key,generation,cursor_hash) VALUES(?,?,?)`, s.Key, s.Generation, fmt.Sprintf("%x", sha256.Sum256([]byte(next))))
		if err != nil {
			return result, fmt.Errorf("watchlist cursor cycle or persistence failure: %w", err)
		}
	}
	for _, entry := range entries {
		r, err := applyWatchlistEntryTx(ctx, tx, s.Scope, s.Key, entry)
		if err != nil {
			return model.WatchlistImportResult{}, err
		}
		result.Checked++
		result.Created += r.Created
		result.Queued += r.Queued
		result.Reviews += r.Reviews
		result.Skipped += r.Skipped
	}
	generation := s.Generation
	if !hasMore {
		generation = uuid.NewString()
		if _, err = tx.ExecContext(ctx, `DELETE FROM watchlist_scan_cursors WHERE scope_key=?`, s.Key); err != nil {
			return model.WatchlistImportResult{}, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE watchlist_scans SET cursor=?,generation=?,lease_until=? WHERE scope_key=? AND lease=?`, next, generation, time.Now().Add(3*time.Minute).Unix(), s.Key, s.Lease); err != nil {
		return model.WatchlistImportResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WatchlistImportResult{}, err
	}
	s.Cursor, s.Generation = next, generation
	result.HasMore = hasMore
	return result, nil
}

// NormalizeWatchlistIdentities rejects contradictory evidence rather than
// silently overwriting it. Part-level anime identities never alias a whole show.
func NormalizeWatchlistIdentities(ids []model.CatalogIdentity) ([]model.CatalogIdentity, error) {
	m := map[string]string{}
	for _, id := range ids {
		p, v := strings.ToLower(strings.TrimSpace(id.Provider)), strings.TrimSpace(id.ID)
		if p == "myanimelist" {
			p = "mal"
		}
		if p == "" || v == "" {
			continue
		}
		switch p {
		case "tvdb", "tmdb", "anilist", "mal", "simkl", "anidb", "trakt":
			n, err := strconv.ParseUint(v, 10, 63)
			if err != nil || n == 0 {
				return nil, fmt.Errorf("invalid %s identity", p)
			}
			v = strconv.FormatUint(n, 10)
		case "imdb":
			v = strings.ToLower(v)
			if !strings.HasPrefix(v, "tt") {
				return nil, errors.New("invalid IMDb identity")
			}
			n, err := strconv.ParseUint(strings.TrimPrefix(v, "tt"), 10, 64)
			if err != nil || n == 0 {
				return nil, errors.New("invalid IMDb identity")
			}
		}
		if old := m[p]; old != "" && old != v {
			return nil, fmt.Errorf("conflicting %s identities", p)
		}
		m[p] = v
	}
	providers := make([]string, 0, len(m))
	for p := range m {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	result := make([]model.CatalogIdentity, 0, len(m))
	for _, p := range providers {
		result = append(result, model.CatalogIdentity{Provider: p, ID: m[p]})
	}
	return result, nil
}

func applyWatchlistEntryTx(ctx context.Context, tx *sql.Tx, scope model.WatchlistScope, key string, e model.WatchlistImportEntry) (model.WatchlistImportResult, error) {
	var r model.WatchlistImportResult
	if e.SourceEntryID == "" || e.Title == "" {
		return r, errors.New("watchlist entry lacks its source identity or title")
	}
	if e.MediaType != "anime" && e.MediaType != "show" && e.MediaType != "movie" {
		return r, errors.New("unsupported local watchlist media type")
	}
	origin := uuid.NewString()
	var decision, work, review string
	err := tx.QueryRowContext(ctx, `SELECT id,decision,work_id,review_id FROM watchlist_origins WHERE scope_key=? AND source_entry_id=?`, key, e.SourceEntryID).Scan(&origin, &decision, &work, &review)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return r, err
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return r, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO watchlist_origins(id,user_id,scope_key,provider,connection_id,profile_id,source_entry_id,source_item_id,payload,import_entry) VALUES(?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(scope_key,source_entry_id) DO UPDATE SET source_item_id=excluded.source_item_id,payload=excluded.payload,import_entry=excluded.import_entry,updated_at=CURRENT_TIMESTAMP`, origin, scope.UserID, key, scope.Provider, scope.ConnectionID, scope.ProfileID, e.SourceEntryID, e.SourceItemID, e.Payload, string(raw))
	if err != nil {
		return r, err
	}
	if decision == "rejected" || decision == "suppressed" || review != "" && decision == "review" {
		r.Skipped++
		return r, nil
	}
	if e.State == "removed" || e.State == "excluded" {
		r.Skipped++
		nextDecision := "skipped"
		if decision == "approved" {
			nextDecision = decision
		}
		_, err = tx.ExecContext(ctx, `UPDATE watchlist_origins SET decision=?,diagnostic=? WHERE id=?`, nextDecision, e.State, origin)
		return r, err
	}
	ids, idErr := NormalizeWatchlistIdentities(e.IDs)
	reason := e.ReviewReason
	if idErr != nil {
		reason = idErr.Error()
	}
	if len(ids) == 0 && reason == "" {
		reason = "No verified typed catalog identity; select an existing Dango entry"
	}
	if e.State == "needs_review" && reason == "" {
		reason = "Source catalog identity requires confirmation"
	}
	for _, id := range ids {
		var rejected bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_rejections WHERE scope_key=? AND media_type=? AND provider=? AND catalog_id=?)`, key, e.MediaType, id.Provider, id.ID).Scan(&rejected); err != nil {
			return r, err
		}
		if rejected {
			r.Skipped++
			_, err = tx.ExecContext(ctx, `UPDATE watchlist_origins SET decision='suppressed',diagnostic='previous source rejection' WHERE id=?`, origin)
			return r, err
		}
	}
	if reason != "" && decision != "approved" {
		if e.HasPlayback {
			r.Skipped++
			_, err = tx.ExecContext(ctx, `UPDATE watchlist_origins SET decision='skipped',diagnostic='source has playback; no planning import' WHERE id=?`, origin)
			return r, err
		}
		return watchlistReviewTx(ctx, tx, scope, origin, e, reason)
	}
	if decision != "approved" {
		resolved, conflict, err := resolveWatchlistWorkTx(ctx, tx, scope.UserID, e, ids, work)
		if err != nil {
			return r, err
		}
		if conflict != "" {
			return watchlistReviewTx(ctx, tx, scope, origin, e, conflict)
		}
		work = resolved
	}
	if work == "" {
		work = uuid.NewString()
		if _, err = tx.ExecContext(ctx, `INSERT INTO watchlist_works(id,user_id,media_type) VALUES(?,?,?)`, work, scope.UserID, e.MediaType); err != nil {
			return r, err
		}
	}
	var localID string
	var suppressed, hasPlayback bool
	if err = tx.QueryRowContext(ctx, `SELECT library_entry_id,suppressed,has_playback FROM watchlist_works WHERE id=? AND user_id=?`, work, scope.UserID).Scan(&localID, &suppressed, &hasPlayback); err != nil {
		return r, err
	}
	if suppressed {
		r.Skipped++
		_, err = tx.ExecContext(ctx, `UPDATE watchlist_origins SET work_id=?,decision='suppressed',diagnostic='local entry was removed' WHERE id=?`, work, origin)
		return r, err
	}
	if e.HasPlayback || hasPlayback {
		// Positive source evidence is durable; a later missing/false flag does
		// not prove that playback never happened. Keep aliases, but do not plan.
		if _, err = tx.ExecContext(ctx, `UPDATE watchlist_works SET has_playback=1 WHERE id=?`, work); err != nil {
			return r, err
		}
		for _, id := range ids {
			if _, err = tx.ExecContext(ctx, `INSERT INTO watchlist_identities(user_id,media_type,provider,catalog_id,work_id) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, scope.UserID, e.MediaType, id.Provider, id.ID, work); err != nil {
				return r, err
			}
		}
		r.Skipped++
		nextDecision := "skipped"
		if decision == "approved" {
			nextDecision = decision
		}
		_, err = tx.ExecContext(ctx, `UPDATE watchlist_origins SET work_id=?,decision=?,diagnostic='source has playback; no planning import' WHERE id=?`, work, nextDecision, origin)
		return r, err
	}
	if localID == "" {
		localID = uuid.NewString()
		values := map[string]string{}
		for _, id := range ids {
			values[id.Provider] = id.ID
		}
		var payloadMeta struct {
			PosterURL string `json:"PosterURL"`
		}
		_ = json.Unmarshal([]byte(e.Payload), &payloadMeta)
		_, err = tx.ExecContext(ctx, `INSERT INTO library_entries(id,user_id,media_type,title,year,poster_url,status,progress,tvdb_id,tmdb_id,imdb_id,anilist_id,mal_id) VALUES(?,?,?,?,NULLIF(?,0),?,'PLANNING',0,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''))`, localID, scope.UserID, e.MediaType, e.Title, e.Year, strings.TrimSpace(payloadMeta.PosterURL), values["tvdb"], values["tmdb"], values["imdb"], values["anilist"], values["mal"])
		if err != nil {
			return r, err
		}
		r.Created++
		if _, err = tx.ExecContext(ctx, `UPDATE watchlist_works SET library_entry_id=? WHERE id=?`, localID, work); err != nil {
			return r, err
		}
	}
	if decision != "approved" {
		for _, id := range ids {
			if _, err = tx.ExecContext(ctx, `INSERT INTO watchlist_identities(user_id,media_type,provider,catalog_id,work_id) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, scope.UserID, e.MediaType, id.Provider, id.ID, work); err != nil {
				return r, err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE watchlist_origins SET work_id=?,decision=?,diagnostic=? WHERE id=?`, work, chooseWatchlistDecision(decision), strings.Join(e.Diagnostics, "; "), origin); err != nil {
		return r, err
	}
	queued, err := queueWatchlistTargetsTx(ctx, tx, scope.UserID, work, localID, e, scope.Provider)
	if err != nil {
		return r, err
	}
	r.Queued = queued
	return r, nil
}

func chooseWatchlistDecision(decision string) string {
	if decision == "approved" {
		return decision
	}
	return "imported"
}

func watchlistReviewTx(ctx context.Context, tx *sql.Tx, s model.WatchlistScope, origin string, e model.WatchlistImportEntry, reason string) (model.WatchlistImportResult, error) {
	var r model.WatchlistImportResult
	id := uuid.NewString()
	metadata, _ := json.Marshal(map[string]string{"kind": "watchlist_import", "origin_id": origin, "media_type": e.MediaType, "reason": reason})
	_, err := tx.ExecContext(ctx, `INSERT INTO user_reviews(id,user_id,series_title,source_provider,source_id,source_scope,season,episode,target_provider,target_id,proposed_src_range,proposed_target_range,target_range) VALUES(?,?,?,?,?,?,0,0,'dango','','','','')`, id, s.UserID, e.Title, s.Provider, e.SourceEntryID, string(metadata))
	if err != nil {
		return r, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE watchlist_origins SET decision='review',review_id=?,diagnostic=? WHERE id=?`, id, reason, origin); err != nil {
		return r, err
	}
	r.Reviews = 1
	return r, nil
}

// Return a work only when all existing typed aliases agree. Legacy library
// rows are matched by catalog IDs, never by title alone.
func resolveWatchlistWorkTx(ctx context.Context, tx *sql.Tx, user string, e model.WatchlistImportEntry, ids []model.CatalogIdentity, previous string) (string, string, error) {
	works, locals := map[string]bool{}, map[string]bool{}
	if previous != "" {
		works[previous] = true
	}
	columns := map[string]string{"tvdb": "tvdb_id", "tmdb": "tmdb_id", "imdb": "imdb_id", "anilist": "anilist_id", "mal": "mal_id"}
	for _, id := range ids {
		var work string
		err := tx.QueryRowContext(ctx, `SELECT work_id FROM watchlist_identities WHERE user_id=? AND media_type=? AND provider=? AND catalog_id=?`, user, e.MediaType, id.Provider, id.ID).Scan(&work)
		if err == nil {
			works[work] = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}
		if col := columns[id.Provider]; col != "" {
			rows, err := tx.QueryContext(ctx, `SELECT id FROM library_entries WHERE user_id=? AND media_type=? AND `+col+`=?`, user, e.MediaType, id.ID)
			if err != nil {
				return "", "", err
			}
			for rows.Next() {
				var local string
				if err := rows.Scan(&local); err != nil {
					rows.Close()
					return "", "", err
				}
				locals[local] = true
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return "", "", err
			}
		}
	}
	if len(works) > 1 || len(locals) > 1 {
		return "", "Catalog IDs resolve to different Dango entries; select the intended entry", nil
	}
	work, local := "", ""
	for v := range works {
		work = v
	}
	for v := range locals {
		local = v
	}
	if work != "" {
		var assigned string
		var suppressed bool
		if err := tx.QueryRowContext(ctx, `SELECT library_entry_id,suppressed FROM watchlist_works WHERE id=?`, work).Scan(&assigned, &suppressed); err != nil {
			return "", "", err
		}
		if local != "" && assigned != "" && assigned != local {
			return "", "Source identity changed to another local entry", nil
		}
		if suppressed {
			return work, "", nil
		}
		local = assigned
	}
	if local != "" {
		var correctType bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM library_entries WHERE id=? AND user_id=? AND media_type=?)`, local, user, e.MediaType).Scan(&correctType); err != nil {
			return "", "", err
		}
		if !correctType {
			return "", "Existing local media type changed; confirm the intended entry", nil
		}
		for _, id := range ids {
			if col := columns[id.Provider]; col != "" {
				var existing string
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE(CAST(`+col+` AS TEXT),'') FROM library_entries WHERE id=?`, local).Scan(&existing); err != nil {
					return "", "", err
				}
				if existing != "" && existing != "0" && existing != id.ID {
					return "", "Source catalog ID contradicts the existing local entry", nil
				}
			}
		}
		if work == "" {
			err := tx.QueryRowContext(ctx, `SELECT id FROM watchlist_works WHERE user_id=? AND library_entry_id=? LIMIT 1`, user, local).Scan(&work)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", "", err
			}
			if work == "" {
				work = uuid.NewString()
				if _, err = tx.ExecContext(ctx, `INSERT INTO watchlist_works(id,user_id,media_type,library_entry_id) VALUES(?,?,?,?)`, work, user, e.MediaType, local); err != nil {
					return "", "", err
				}
			}
		}
	} else {
		var collision bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM library_entries WHERE user_id=? AND media_type=? AND title=? AND year=?)`, user, e.MediaType, e.Title, e.Year).Scan(&collision); err != nil {
			return "", "", err
		}
		if collision {
			return "", "A same-title local entry has different or missing IDs; select the intended entry", nil
		}
	}
	return work, "", nil
}

func queueWatchlistTargetsTx(ctx context.Context, tx *sql.Tx, user, work, local string, e model.WatchlistImportEntry, source string) (int, error) {
	var eligible bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM library_entries WHERE id=? AND user_id=? AND status='PLANNING' AND progress=0 AND score IS NULL AND started_at IS NULL AND finished_at IS NULL AND repeats=0 AND rewatching=0 AND last_watched_at IS NULL)`, local, user).Scan(&eligible); err != nil {
		return 0, err
	}
	if !eligible {
		return 0, nil
	}
	queued := 0
	for _, target := range e.Targets {
		if (e.MediaType != "anime" && !((target.Tracker == "trakt" || target.Tracker == "simkl") && (e.MediaType == "show" || e.MediaType == "movie"))) || target.Tracker == "" || target.TargetID == "" || target.TargetID == "unmapped" {
			return 0, errors.New("unsupported or unresolved watchlist planning destination")
		}
		intentType := e.MediaType
		if target.CatalogType != "" {
			if target.Tracker != "trakt" || target.CatalogType != "movie" {
				return 0, errors.New("invalid native watchlist catalog type")
			}
			intentType = target.CatalogType
		}
		verified := false
		for _, id := range e.IDs {
			if target.TargetID == id.Provider+":"+id.ID {
				verified = true
			}
		}
		if !verified {
			return 0, errors.New("watchlist target lacks verified catalog identity")
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_intents WHERE user_id=? AND tracker=? AND media_type=? AND target_id=?)`, user, target.Tracker, intentType, target.TargetID).Scan(&exists); err != nil {
			return 0, err
		}
		if exists {
			continue
		}
		// Adopt prior planning operations before changing the key format. This
		// includes undone/rejected history: upgrading must not revive it.
		legacyEvent, err := legacyWatchlistEventTx(ctx, tx, user, target, e)
		if err != nil {
			return 0, err
		}
		if legacyEvent != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_intents(user_id,tracker,media_type,target_id,work_id,event_id) VALUES(?,?,?,?,?,?)`, user, target.Tracker, intentType, target.TargetID, work, legacyEvent); err != nil {
				return 0, err
			}
			continue
		}
		seed, _ := json.Marshal([]string{user, target.Tracker, intentType, target.TargetID})
		key := fmt.Sprintf("%s-watchlist:plan:%x", source, sha256.Sum256(seed))
		event := uuid.NewString()
		sourceID := target.TargetID
		for _, provider := range []string{"mal", "anilist"} {
			for _, id := range e.IDs {
				if id.Provider == provider {
					sourceID = provider + ":" + id.ID
				}
			}
		}
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_undo_suppressions WHERE user_id=? AND tracker=? AND idempotency_key=?)`, user, target.Tracker, key).Scan(&exists); err != nil {
			return 0, err
		}
		if exists {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_outbox(id,idempotency_key,user_id,tracker,media_type,media_item_id,target_media_id,series_title,year,season_number,episode_number) VALUES(?,?,?,?,?,?,?,?,?,0,0)`, event, key, user, target.Tracker, "plan_"+intentType, sourceID, target.TargetID, e.Title, e.Year); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_intents(user_id,tracker,media_type,target_id,work_id,event_id) VALUES(?,?,?,?,?,?)`, user, target.Tracker, intentType, target.TargetID, work, event); err != nil {
			return 0, err
		}
		queued++
	}
	return queued, nil
}

// Called immediately before dispatch. This does not replace the tracker's own
// check of remote list state; both local and remote state must be preserved.
func (d *DB) WatchlistIntentEligible(ctx context.Context, eventID string) (bool, error) {
	var count int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM watchlist_intents WHERE event_id=?`, eventID).Scan(&count)
	if err != nil {
		return false, err
	}
	if count == 0 {
		return true, nil
	}
	var eligible bool
	err = d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_intents i JOIN watchlist_works w ON w.id=i.work_id JOIN library_entries l ON l.id=w.library_entry_id AND l.user_id=i.user_id
 WHERE i.event_id=? AND w.suppressed=0 AND w.has_playback=0 AND EXISTS(SELECT 1 FROM watchlist_origins o WHERE o.work_id=w.id AND o.decision IN ('imported','approved') AND COALESCE(json_extract(o.import_entry,'$.State'),'') NOT IN ('removed','excluded')) AND l.media_type=w.media_type AND l.status='PLANNING' AND l.progress=0 AND l.score IS NULL AND l.started_at IS NULL AND l.finished_at IS NULL AND l.repeats=0 AND l.rewatching=0 AND l.last_watched_at IS NULL)`, eventID).Scan(&eligible)
	return eligible, err
}

func legacyWatchlistEventTx(ctx context.Context, tx *sql.Tx, user string, target model.WatchlistPlanTarget, e model.WatchlistImportEntry) (string, error) {
	placeholders := make([]string, 0, len(e.IDs))
	sourceArgs := []any{}
	for _, id := range e.IDs {
		placeholders = append(placeholders, "?")
		sourceArgs = append(sourceArgs, id.Provider+":"+id.ID)
	}
	condition := `target_media_id=?`
	argsForSource := []any{target.TargetID}
	if len(placeholders) > 0 {
		condition += ` OR (target_media_id IN ('','unmapped') AND media_item_id IN (` + strings.Join(placeholders, ",") + `))`
		argsForSource = append(argsForSource, sourceArgs...)
	}
	args := []any{user, target.Tracker, "plan_" + e.MediaType}
	args = append(args, argsForSource...)
	query := `SELECT id FROM sync_outbox WHERE user_id=? AND CASE WHEN tracker='mal' THEN 'myanimelist' ELSE tracker END=? AND media_type=? AND (` + condition + `) UNION ALL SELECT id FROM sync_timeline WHERE user_id=? AND CASE WHEN tracker='mal' THEN 'myanimelist' ELSE tracker END=? AND media_type=? AND (` + condition + `) LIMIT 1`
	args = append(args, args...)
	var event string
	err := tx.QueryRowContext(ctx, query, args...).Scan(&event)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `SELECT s.event_id FROM sync_undo_suppressions s JOIN sync_undo_snapshots u ON u.event_id=s.event_id WHERE s.user_id=? AND s.tracker=? AND u.target_media_id=? AND (s.idempotency_key LIKE 'plex-watchlist:%' OR s.idempotency_key LIKE 'jellyfin-watchlist:%' OR s.idempotency_key LIKE 'watchlist:%') LIMIT 1`, user, target.Tracker, target.TargetID).Scan(&event)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return event, err
}

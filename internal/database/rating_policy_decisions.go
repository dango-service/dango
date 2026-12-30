package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/dango-service/dango/internal/model"
)

type RatingPolicyDecision struct {
	Score           float64
	Skip, Review    bool
	GroupID, Reason string
}

func ratingFingerprint(g *model.RatingGroup) string {
	var seq int64
	for _, m := range g.Members {
		if g.Policy.ValueSource == "joint" || g.Policy.ValueSource == "selected" && m.LibraryID != g.SelectedLibraryID {
			continue
		}
		if m.Intent > seq {
			seq = m.Intent
		}
	}
	raw, _ := json.Marshal(struct {
		Policy           model.RatingPolicy
		Revision, Intent int64
		Shared           bool
	}{g.Policy, g.Revision, seq, len(g.Members) > 1})
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func (d *DB) ratingEventLibrary(ctx context.Context, item *model.OutboxItem) (string, error) {
	var id string
	err := d.db.QueryRowContext(ctx, `SELECT library_entry_id FROM sync_rating_changes WHERE event_id=?`, item.ID).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if id != "" {
		return id, nil
	}
	for _, identity := range []string{item.MediaItemID, item.TargetMediaID} {
		id, err := d.ratingLibraryIdentity(ctx, item.UserID, item.Tracker, item.MediaType, identity)
		if err != nil {
			return "", err
		}
		if id != "" {
			return id, nil
		}
	}
	return "", nil
}

func (d *DB) ratingLibraryIdentity(ctx context.Context, user, tracker, kind, identity string) (string, error) {
	// Exact catalog identities only. Whole-show IDs cannot identify anime parts.
	provider, value, ok := strings.Cut(identity, ":")
	if !ok {
		return "", nil
	}
	column := ""
	kind = strings.TrimPrefix(kind, "rate_")
	switch provider {
	case "anilist":
		column = "anilist_id"
	case "mal":
		column = "mal_id"
	case "tvdb":
		if kind != "anime" {
			column = "tvdb_id"
		}
	case "tmdb":
		if kind != "anime" {
			column = "tmdb_id"
		}
	case "imdb":
		if kind != "anime" {
			column = "imdb_id"
		}
	}
	if column == "" {
		return "", nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT id,media_type FROM library_entries WHERE user_id=? AND `+column+`=? LIMIT 3`, user, value)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var candidate, mt string
		if err := rows.Scan(&candidate, &mt); err != nil {
			return "", err
		}
		if RatingKind(tracker, mt) == RatingKind(tracker, kind) {
			ids = append(ids, candidate)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(ids) == 1 {
		return ids[0], nil
	}
	return "", nil
}

// PlanRating runs after native identity resolution and a fresh remote read,
// before any external mutation or Undo snapshot is frozen.
func (d *DB) PlanRating(ctx context.Context, item *model.OutboxItem, requested float64, remote *float64, normalizers ...func(float64) float64) (RatingPolicyDecision, error) {
	result := RatingPolicyDecision{Score: requested}
	if item == nil || item.ID == "" || item.UserID == "" {
		return result, nil
	}
	if err := ValidateScore(requested); err != nil {
		return result, err
	}
	if remote != nil {
		if err := ValidateScore(*remote); err != nil {
			return result, err
		}
	}
	var exists bool
	if err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_rating_changes WHERE event_id=?)`, item.ID).Scan(&exists); err != nil {
		return result, err
	}
	if !exists {
		return result, nil
	}
	member, err := d.ratingEventLibrary(ctx, item)
	if err != nil {
		return result, err
	}
	if member != "" {
		binding, err := d.ExplicitRatingBinding(ctx, item.UserID, item.Tracker, item.MediaType, member)
		if err != nil {
			return result, err
		}
		if binding != nil && binding.TargetID != item.TargetMediaID {
			result.Skip = true
			return result, nil
		}
	}
	group, err := d.ensureRatingGroup(ctx, item.UserID, item.Tracker, item.MediaType, item.TargetMediaID, item.SeriesTitle)
	if err != nil {
		return result, err
	}
	result.GroupID = group
	if member != "" {
		if err := d.BindRatingMember(ctx, item.UserID, group, member, false, 1); err != nil {
			return result, err
		}
	}
	if _, err := d.db.ExecContext(ctx, `UPDATE rating_groups SET remote_score=? WHERE id=?`, remote, group); err != nil {
		return result, err
	}
	g, err := d.RatingGroup(ctx, item.UserID, group)
	if err != nil {
		return result, err
	}
	var explicit bool
	if err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rating_explicit_edits e JOIN sync_rating_changes c ON c.correction_group_id=e.edit_key
		WHERE c.event_id=? AND e.user_id=? AND e.library_id=?)`, item.ID, item.UserID, member).Scan(&explicit); err != nil {
		return result, err
	}
	if explicit || strings.HasPrefix(item.IdempotencyKey, "library-rating:") {
		for i := range g.Members {
			if g.Members[i].LibraryID == member {
				value := requested
				g.Members[i].Score = &value
			}
		}
	}
	fingerprint := ratingFingerprint(g)
	var frozen float64
	var revoked bool
	err = d.db.QueryRowContext(ctx, `SELECT score,revoked FROM rating_group_decisions WHERE group_id=? AND fingerprint=?`, group, fingerprint).Scan(&frozen, &revoked)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	if revoked {
		result.Skip = true
		return result, nil
	}
	if g.Policy.ValueSource == "none" || g.Policy.Overwrite == "preserve" {
		result.Skip = true
		return result, nil
	}
	mode := g.Policy.ValueSource
	if mode == "ask" && len(g.Members) < 2 {
		mode = "latest"
	}
	reason := ""
	var latest model.RatingGroupMember
	for _, m := range g.Members {
		if m.Intent > latest.Intent {
			latest = m
		}
	}
	if mode == "latest" && len(g.Members) > 1 && latest.Intent == 0 {
		reason = "no_manual_order"
	}
	if mode == "latest" && latest.Intent > 0 {
		if member != "" && member != latest.LibraryID && !strings.HasPrefix(item.IdempotencyKey, "group-rating:") {
			result.Skip = true
			return result, nil
		}
		result.Score = 0
		if latest.Score != nil {
			result.Score = *latest.Score
		}
	}
	switch mode {
	case "ask":
		reason = "shared_target"
	case "joint":
		if g.ManualScore == nil {
			reason = "joint_score_missing"
		} else {
			result.Score = *g.ManualScore
		}
	case "selected":
		found := false
		for _, m := range g.Members {
			if m.LibraryID == g.SelectedLibraryID {
				found = true
				result.Score = 0
				if m.Score != nil {
					result.Score = *m.Score
				}
			}
		}
		if !found {
			reason = "selected_part_missing"
		}
	case "average":
		sum, total := 0.0, 0.0
		for _, m := range g.Members {
			if m.Score == nil || *m.Score == 0 {
				continue
			}
			w := 1.0
			if g.Policy.Weighted != nil && *g.Policy.Weighted {
				w = m.Weight
			}
			sum += *m.Score * w
			total += w
		}
		if total == 0 {
			if requested == 0 {
				result.Score = 0
			} else {
				result.Skip = true
				return result, nil
			}
		} else {
			result.Score = math.Round(sum/total*10) / 10
		}
	}
	// Repeated scans use the decision for this actual edit/configuration, rather
	// than deriving another winner from processing order or new watched dates.
	if err == nil {
		result.Score = frozen
		reason = ""
	}
	var approvedState, previousFingerprint, previousGroup string
	var approved, expected sql.NullFloat64
	readErr := d.db.QueryRowContext(ctx, `SELECT state,fingerprint,desired,remote,group_id FROM rating_policy_events WHERE event_id=?`, item.ID).Scan(&approvedState, &previousFingerprint, &approved, &expected, &previousGroup)
	if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
		return result, readErr
	}
	approvalValid := approvedState == "approved" && previousGroup == group && previousFingerprint == fingerprint && equalRatingScores(remote, nullRating(expected))
	if approvalValid {
		result.Score = approved.Float64
		reason = ""
	}
	if len(normalizers) > 0 && normalizers[0] != nil {
		result.Score = normalizers[0](result.Score)
	}
	if err := ValidateScore(result.Score); err != nil {
		return result, err
	}
	if g.Policy.Overwrite == "unrated" && remote != nil && *remote > 0 {
		result.Skip = true
		return result, nil
	}
	if g.Policy.Overwrite == "ask" && remote != nil && *remote > 0 && math.Abs(*remote-result.Score) > 0.000001 && !approvalValid {
		reason = "overwrite_confirmation"
	}
	if approvedState == "rejected" && previousGroup == group && previousFingerprint == fingerprint {
		result.Skip = true
		return result, nil
	}
	if reason != "" {
		var waiting bool
		if err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rating_policy_events e JOIN sync_outbox o ON o.id=e.event_id
			WHERE e.group_id=? AND e.fingerprint=? AND e.state='pending' AND e.event_id<>? AND o.status IN ('review','pending','processing'))`, group, fingerprint, item.ID).Scan(&waiting); err != nil {
			return result, err
		}
		if waiting {
			result.Skip = true
			return result, nil
		}
		_, err = d.db.ExecContext(ctx, `INSERT INTO rating_policy_events(event_id,group_id,fingerprint,requested,desired,remote,state,reason) VALUES(?,?,?,?,?,?,'pending',?)
			ON CONFLICT(event_id) DO UPDATE SET group_id=excluded.group_id,fingerprint=excluded.fingerprint,requested=excluded.requested,desired=excluded.desired,remote=excluded.remote,state='pending',reason=excluded.reason`, item.ID, group, fingerprint, requested, result.Score, remote, reason)
		result.Review = true
		result.Reason = reason
		return result, err
	}
	if _, err = d.db.ExecContext(ctx, `INSERT INTO rating_group_decisions(group_id,fingerprint,score) VALUES(?,?,?) ON CONFLICT(group_id,fingerprint) DO NOTHING`, group, fingerprint, result.Score); err != nil {
		return result, err
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO rating_policy_events(event_id,group_id,fingerprint,requested,desired,remote,state) VALUES(?,?,?,?,?,?,'ready')
		ON CONFLICT(event_id) DO UPDATE SET group_id=excluded.group_id,fingerprint=excluded.fingerprint,desired=excluded.desired,
		remote=CASE WHEN rating_policy_events.state='approved' THEN rating_policy_events.remote ELSE excluded.remote END,
		state=CASE WHEN rating_policy_events.state='approved' AND rating_policy_events.fingerprint=excluded.fingerprint AND rating_policy_events.group_id=excluded.group_id THEN 'approved' ELSE 'ready' END,reason=''`, item.ID, group, fingerprint, requested, result.Score, remote)
	return result, err
}

func nullRating(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	return &n.Float64
}
func equalRatingScores(a, b *float64) bool {
	av, bv := 0.0, 0.0
	if a != nil {
		av = *a
	}
	if b != nil {
		bv = *b
	}
	return math.Abs(av-bv) < 0.000001
}

// A managed event is checked against the same explicit-edit generation again
// immediately before the provider writes. Changes to play counts never enter it.
func (d *DB) IsRatingPolicyEventCurrent(ctx context.Context, event string) (managed, current bool, err error) {
	var group, fingerprint, state, user string
	err = d.db.QueryRowContext(ctx, `SELECT e.group_id,e.fingerprint,e.state,g.user_id FROM rating_policy_events e JOIN rating_groups g ON g.id=e.group_id WHERE e.event_id=?`, event).Scan(&group, &fingerprint, &state, &user)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	g, err := d.RatingGroup(ctx, user, group)
	if err != nil {
		return true, false, err
	}
	var revoked bool
	err = d.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT revoked FROM rating_group_decisions WHERE group_id=? AND fingerprint=?),0)`, group, fingerprint).Scan(&revoked)
	return true, !revoked && state != "rejected" && state != "superseded" && ratingFingerprint(g) == fingerprint, err
}

func (d *DB) RatingConflicts(ctx context.Context, user string) ([]model.RatingConflict, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT e.event_id,e.group_id,g.tracker,g.title,g.target_id,e.desired,e.remote,e.reason FROM rating_policy_events e JOIN rating_groups g ON g.id=e.group_id
		JOIN sync_outbox o ON o.id=e.event_id WHERE g.user_id=? AND e.state='pending' AND o.status IN ('review','pending','processing') ORDER BY o.created_at DESC`, user)
	if err != nil {
		return nil, err
	}
	out := []model.RatingConflict{}
	for rows.Next() {
		var c model.RatingConflict
		var remote sql.NullFloat64
		if err := rows.Scan(&c.EventID, &c.GroupID, &c.Tracker, &c.Title, &c.TargetID, &c.Requested, &remote, &c.Reason); err != nil {
			rows.Close()
			return nil, err
		}
		c.Remote = nullRating(remote)
		out = append(out, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	valid := out[:0]
	for _, c := range out {
		_, current, err := d.IsRatingPolicyEventCurrent(ctx, c.EventID)
		if err != nil {
			return nil, err
		}
		if current {
			valid = append(valid, c)
		}
	}
	return valid, nil
}

func (d *DB) ResolveRatingConflict(ctx context.Context, user, event string, score float64, accept bool, remember ...bool) error {
	if err := ValidateScore(score); err != nil {
		return err
	}
	_, current, err := d.IsRatingPolicyEventCurrent(ctx, event)
	if err != nil {
		return err
	}
	if !current {
		return errors.New("rating decision is obsolete; refresh the pending choices")
	}
	var remembered *model.RatingGroup
	if len(remember) > 0 && remember[0] {
		c, err := d.RatingPolicyEvent(ctx, event)
		if err != nil {
			return err
		}
		if c == nil {
			return errors.New("rating choice was not found")
		}
		remembered, err = d.RatingGroup(ctx, user, c.GroupID)
		if err != nil {
			return err
		}
		remembered.Revision++
		if accept {
			remembered.ManualScore = &score
			remembered.Policy.ValueSource = "joint"
			remembered.Override.ValueSource = "joint"
		} else {
			if c.Remote != nil {
				rem := *c.Remote
				remembered.ManualScore = &rem
			}
			remembered.Policy.ValueSource = "joint"
			remembered.Override.ValueSource = "joint"
			remembered.Policy.Overwrite = "preserve"
			remembered.Override.Overwrite = "preserve"
		}
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var group, fingerprint, state string
	if err := tx.QueryRowContext(ctx, `SELECT e.group_id,e.fingerprint,e.state FROM rating_policy_events e JOIN rating_groups g ON g.id=e.group_id JOIN sync_outbox o ON o.id=e.event_id WHERE e.event_id=? AND g.user_id=? AND o.user_id=?`, event, user, user).Scan(&group, &fingerprint, &state); err != nil {
		return err
	}
	if state != "pending" {
		return errors.New("rating choice is no longer pending")
	}
	if remembered != nil {
		fingerprint = ratingFingerprint(remembered)
		raw, err := json.Marshal(remembered.Override)
		if err != nil {
			return err
		}
		var manualScore any = score
		if remembered.ManualScore != nil {
			manualScore = *remembered.ManualScore
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rating_groups SET manual_score=?,revision=? WHERE id=? AND user_id=?`, manualScore, remembered.Revision, group, user); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO rating_policy_settings(user_id,scope,scope_key,policy) VALUES(?,'group',?,?) ON CONFLICT(user_id,scope,scope_key) DO UPDATE SET policy=excluded.policy`, user, group, string(raw)); err != nil {
			return err
		}
	}
	status, queueStatus := "approved", "pending"
	if !accept {
		status = "rejected"
		queueStatus = "superseded"
	}
	if _, err := tx.ExecContext(ctx, `UPDATE rating_policy_events SET state=?,desired=?,fingerprint=? WHERE event_id=?`, status, score, fingerprint, event); err != nil {
		return err
	}
	if !accept {
		if _, err := tx.ExecContext(ctx, `INSERT INTO rating_group_decisions(group_id,fingerprint,score,revoked) VALUES(?,?,?,1) ON CONFLICT(group_id,fingerprint) DO UPDATE SET revoked=1`, group, fingerprint, score); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sync_outbox SET status=?,target_media_id=(SELECT target_id FROM rating_groups WHERE id=?),retry_count=0,next_retry_at=NULL,last_error=NULL WHERE id=? AND user_id=? AND status='review'`, queueStatus, group, event, user); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_timeline WHERE id=? AND user_id=?`, event, user); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) RatingPolicyEvent(ctx context.Context, event string) (*model.RatingConflict, error) {
	var c model.RatingConflict
	var r sql.NullFloat64
	err := d.db.QueryRowContext(ctx, `SELECT e.event_id,e.group_id,g.tracker,g.title,g.target_id,e.desired,e.remote,e.reason FROM rating_policy_events e JOIN rating_groups g ON g.id=e.group_id WHERE e.event_id=?`, event).Scan(&c.EventID, &c.GroupID, &c.Tracker, &c.Title, &c.TargetID, &c.Requested, &r, &c.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	c.Remote = nullRating(r)
	return &c, err
}

func (d *DB) ObserveRatingGroup(ctx context.Context, item *model.OutboxItem, score *float64) error {
	if item == nil || item.TargetMediaID == "" || item.TargetMediaID == "unmapped" || score == nil {
		return nil
	}
	if err := ValidateScore(*score); err != nil {
		return err
	}
	copy := *item
	copy.MediaType = "rate_" + strings.TrimPrefix(item.MediaType, "rate_")
	member, err := d.ratingEventLibrary(ctx, &copy)
	if err != nil {
		return err
	}
	group, err := d.ensureRatingGroup(ctx, item.UserID, item.Tracker, item.MediaType, item.TargetMediaID, item.SeriesTitle)
	if err != nil {
		return err
	}
	if member != "" {
		if err := d.BindRatingMember(ctx, item.UserID, group, member, false, 1); err != nil {
			return err
		}
	}
	_, err = d.db.ExecContext(ctx, `UPDATE rating_groups SET remote_score=? WHERE id=?`, score, group)
	if err != nil {
		return err
	}
	return d.ImportRatingGroup(ctx, item.UserID, group)
}

func (d *DB) ImportRatingGroup(ctx context.Context, user, group string) error {
	g, err := d.RatingGroup(ctx, user, group)
	if err != nil {
		return err
	}
	if g.RemoteScore == nil {
		return errors.New("no verified remote rating has been read for this group")
	}
	if err := ValidateScore(*g.RemoteScore); err != nil {
		return err
	}
	if g.Policy.Import == "none" || g.Policy.Import == "group" {
		return nil
	}
	if g.Policy.Import == "selected" && g.SelectedLibraryID == "" {
		return errors.New("select a rating part before importing to the selected part")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var groupPending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM sync_rating_changes c JOIN sync_outbox o ON o.id=c.event_id JOIN rating_group_members m ON m.library_id=c.library_entry_id
		WHERE m.group_id=? AND o.user_id=? AND o.status IN ('pending','processing','review')
		UNION ALL SELECT 1 FROM rating_policy_events e LEFT JOIN sync_outbox o ON o.id=e.event_id LEFT JOIN sync_timeline t ON t.id=e.event_id
		WHERE e.group_id=? AND e.fingerprint=? AND e.state IN ('pending','ready','approved') AND o.id IS NULL AND t.id IS NULL
	)`, group, user, group, ratingFingerprint(g)).Scan(&groupPending); err != nil {
		return err
	}
	if groupPending {
		return tx.Commit()
	}
	for _, m := range g.Members {
		if g.Policy.Import == "selected" && m.LibraryID != g.SelectedLibraryID {
			continue
		}
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_rating_changes c JOIN sync_outbox o ON o.id=c.event_id
			WHERE c.library_entry_id=? AND o.user_id=? AND o.status IN ('pending','processing','review'))`, m.LibraryID, user).Scan(&pending); err != nil {
			return err
		}
		if pending {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE library_entries SET score=? WHERE user_id=? AND id=?`, nullableScore(g.RemoteScore), user, m.LibraryID); err != nil {
			return err
		}
	}
	if g.Policy.ValueSource != "joint" {
		if _, err := tx.ExecContext(ctx, `UPDATE rating_group_decisions SET score=? WHERE group_id=? AND fingerprint=? AND revoked=0`, *g.RemoteScore, group, ratingFingerprint(g)); err != nil {
			return err
		}
	}
	// Importing is intentionally not a new explicit edit or a new winner.
	return tx.Commit()
}

func (d *DB) RatingGroupPolicyDescription(ctx context.Context, user, group string) (string, error) {
	g, err := d.RatingGroup(ctx, user, group)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s: %s (%d parts)", g.Tracker, g.TargetID, len(g.Members)), nil
}

package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/dango-service/dango/internal/model"
	"github.com/google/uuid"
)

func RatingTracker(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "mal" {
		return "myanimelist"
	}
	return s
}
func RatingKind(tracker, kind string) string {
	kind = strings.TrimPrefix(strings.ToLower(kind), "rate_")
	if model.IsReadingMediaType(kind) {
		return "manga"
	}
	if kind == "series" || RatingTracker(tracker) == "trakt" && kind == "anime" {
		return "show"
	}
	return kind
}
func DefaultRatingPolicy() model.RatingPolicy {
	f := false
	return model.RatingPolicy{ValueSource: "ask", Overwrite: "always", Import: "group", Weighted: &f}
}
func ValidateRatingPolicy(p model.RatingPolicy) error {
	for _, v := range []struct{ value, allowed string }{{p.ValueSource, "ask,latest,joint,selected,average,none"}, {p.Overwrite, "always,unrated,ask,preserve"}, {p.Import, "group,all,selected,none"}} {
		if v.value != "" && !strings.Contains(","+v.allowed+",", ","+v.value+",") {
			return fmt.Errorf("invalid rating policy value %q", v.value)
		}
	}
	return nil
}
func mergeRatingPolicy(base, override model.RatingPolicy) model.RatingPolicy {
	if override.ValueSource != "" {
		base.ValueSource = override.ValueSource
	}
	if override.Overwrite != "" {
		base.Overwrite = override.Overwrite
	}
	if override.Import != "" {
		base.Import = override.Import
	}
	if override.Weighted != nil {
		base.Weighted = override.Weighted
	}
	return base
}
func (d *DB) RatingPolicySettings(ctx context.Context, user string) ([]model.RatingPolicySetting, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT scope,scope_key,policy FROM rating_policy_settings WHERE user_id=? ORDER BY scope,scope_key`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.RatingPolicySetting{}
	for rows.Next() {
		var p model.RatingPolicySetting
		var raw string
		if err := rows.Scan(&p.Scope, &p.Key, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &p.Policy); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
func (d *DB) SaveRatingPolicySetting(ctx context.Context, user string, s model.RatingPolicySetting) error {
	if err := ValidateRatingPolicy(s.Policy); err != nil {
		return err
	}
	switch s.Scope {
	case "global":
		if s.Key != "" {
			return errors.New("global policy has no key")
		}
	case "tracker":
		s.Key = RatingTracker(s.Key)
		if s.Key == "" {
			return errors.New("tracker is required")
		}
	case "group":
		if _, err := d.RatingGroup(ctx, user, s.Key); err != nil {
			return err
		}
	default:
		return errors.New("invalid rating policy scope")
	}
	raw, err := json.Marshal(s.Policy)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO rating_policy_settings(user_id,scope,scope_key,policy) VALUES(?,?,?,?)
		ON CONFLICT(user_id,scope,scope_key) DO UPDATE SET policy=excluded.policy`, user, s.Scope, s.Key, string(raw))
	return err
}
func (d *DB) EffectiveRatingPolicy(ctx context.Context, user, tracker, group string) (model.RatingPolicy, error) {
	settings, err := d.RatingPolicySettings(ctx, user)
	if err != nil {
		return model.RatingPolicy{}, err
	}
	p := DefaultRatingPolicy()
	for _, scope := range []string{"global", "tracker", "group"} {
		for _, s := range settings {
			if s.Scope == scope && (scope == "global" || scope == "tracker" && s.Key == RatingTracker(tracker) || scope == "group" && s.Key == group) {
				p = mergeRatingPolicy(p, s.Policy)
			}
		}
	}
	return p, nil
}

func (d *DB) RecordExplicitRatingEdit(ctx context.Context, user, entry, key string, score float64) (int64, error) {
	if err := ValidateScore(score); err != nil {
		return 0, err
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO rating_explicit_edits(user_id,library_id,edit_key,score)
		SELECT ?,id,?,? FROM library_entries WHERE id=? AND user_id=? ON CONFLICT(user_id,edit_key) DO NOTHING`, user, key, score, entry, user)
	if err != nil {
		return 0, err
	}
	var seq int64
	if err := d.db.QueryRowContext(ctx, `SELECT seq FROM rating_explicit_edits WHERE edit_key=? AND user_id=? AND library_id=?`, key, user, entry).Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

func (d *DB) ensureRatingGroup(ctx context.Context, user, tracker, kind, target, title string) (string, error) {
	tracker = RatingTracker(tracker)
	kind = RatingKind(tracker, kind)
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(user+"\x00"+tracker+"\x00"+kind+"\x00"+target)).String()
	_, err := d.db.ExecContext(ctx, `INSERT INTO rating_groups(id,user_id,tracker,media_type,target_id,title) VALUES(?,?,?,?,?,?)
		ON CONFLICT(user_id,tracker,media_type,target_id) DO NOTHING`, id, user, tracker, kind, target, title)
	return id, err
}

func (d *DB) LearnRatingBinding(ctx context.Context, user, tracker, kind, target, title, entry string) error {
	bound, err := d.ExplicitRatingBinding(ctx, user, tracker, kind, entry)
	if err != nil {
		return err
	}
	if bound != nil {
		return nil
	}
	id, err := d.ensureRatingGroup(ctx, user, tracker, kind, target, title)
	if err != nil {
		return err
	}
	return d.BindRatingMember(ctx, user, id, entry, false, 1)
}
func (d *DB) BindRatingMember(ctx context.Context, user, group, entry string, explicit bool, weight float64) error {
	if weight <= 0 || weight > 1000000 || math.IsNaN(weight) || math.IsInf(weight, 0) {
		return errors.New("rating weight must be positive")
	}
	result, err := d.db.ExecContext(ctx, `INSERT INTO rating_group_members(group_id,library_id,weight,explicit)
		SELECT g.id,l.id,?,? FROM rating_groups g JOIN library_entries l ON l.user_id=g.user_id
		WHERE g.id=? AND g.user_id=? AND l.id=?
		ON CONFLICT(group_id,library_id) DO UPDATE SET weight=CASE WHEN excluded.explicit THEN excluded.weight ELSE weight END,
		explicit=MAX(explicit,excluded.explicit)`, weight, explicit, group, user, entry)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return errors.New("rating member does not belong to this user")
	}
	return err
}

func (d *DB) RatingGroup(ctx context.Context, user, id string) (*model.RatingGroup, error) {
	g := &model.RatingGroup{}
	var manual, remote sql.NullFloat64
	err := d.db.QueryRowContext(ctx, `SELECT id,tracker,media_type,target_id,title,manual_score,selected_library_id,revision,remote_score FROM rating_groups WHERE id=? AND user_id=?`, id, user).
		Scan(&g.ID, &g.Tracker, &g.MediaType, &g.TargetID, &g.Title, &manual, &g.SelectedLibraryID, &g.Revision, &remote)
	if err != nil {
		return nil, err
	}
	if manual.Valid {
		g.ManualScore = &manual.Float64
	}
	if remote.Valid {
		g.RemoteScore = &remote.Float64
	}
	rows, err := d.db.QueryContext(ctx, `SELECT l.id,l.title,l.score,m.weight,COALESCE(e.seq,0)
		FROM rating_group_members m JOIN library_entries l ON l.id=m.library_id
		LEFT JOIN rating_explicit_edits e ON e.seq=(SELECT MAX(x.seq) FROM rating_explicit_edits x WHERE x.library_id=l.id AND x.user_id=l.user_id)
		WHERE m.group_id=? AND l.user_id=? ORDER BY l.title,l.id`, id, user)
	if err != nil {
		return nil, err
	}
	g.Members = []model.RatingGroupMember{}
	for rows.Next() {
		var m model.RatingGroupMember
		var score sql.NullFloat64
		if err := rows.Scan(&m.LibraryID, &m.Title, &score, &m.Weight, &m.Intent); err != nil {
			rows.Close()
			return nil, err
		}
		if score.Valid {
			m.Score = &score.Float64
		}
		g.Members = append(g.Members, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	g.Policy, err = d.EffectiveRatingPolicy(ctx, user, g.Tracker, g.ID)
	if err != nil {
		return nil, err
	}
	var raw string
	err = d.db.QueryRowContext(ctx, `SELECT policy FROM rating_policy_settings WHERE user_id=? AND scope='group' AND scope_key=?`, user, id).Scan(&raw)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &g.Override)
	} else if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return g, err
}
func (d *DB) RatingGroups(ctx context.Context, user string) ([]model.RatingGroup, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id FROM rating_groups WHERE user_id=? ORDER BY tracker,title,id`, user)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	out := []model.RatingGroup{}
	for _, id := range ids {
		g, err := d.RatingGroup(ctx, user, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, nil
}

// Saving a group is an explicit settings edit. Learning memberships during a
// scan does not increment this revision or create a user rating edit.
func (d *DB) SaveRatingGroup(ctx context.Context, user string, g model.RatingGroup) (string, error) {
	if g.ManualScore != nil {
		if err := ValidateScore(*g.ManualScore); err != nil {
			return "", err
		}
	}
	if g.TargetID == "" || g.Tracker == "" || g.MediaType == "" || len(g.Members) == 0 {
		return "", errors.New("a rating group needs a target and at least one member")
	}
	if err := ValidateRatingPolicy(g.Override); err != nil {
		return "", err
	}
	seen := map[string]bool{}
	for _, m := range g.Members {
		if seen[m.LibraryID] {
			return "", errors.New("a rating part can appear only once in a group")
		}
		seen[m.LibraryID] = true
		entry, err := d.GetLibraryEntryByID(ctx, user, m.LibraryID)
		if err != nil {
			return "", err
		}
		if entry == nil {
			return "", errors.New("rating member not found")
		}
		if RatingKind(g.Tracker, entry.MediaType) != RatingKind(g.Tracker, g.MediaType) {
			return "", errors.New("rating group and member media types differ")
		}
		if m.Weight <= 0 || m.Weight > 1000000 || math.IsNaN(m.Weight) || math.IsInf(m.Weight, 0) {
			return "", errors.New("invalid rating weight")
		}
	}
	if g.SelectedLibraryID != "" {
		found := false
		for _, m := range g.Members {
			found = found || m.LibraryID == g.SelectedLibraryID
		}
		if !found {
			return "", errors.New("selected rating source must be a group member")
		}
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(user+"\x00"+RatingTracker(g.Tracker)+"\x00"+RatingKind(g.Tracker, g.MediaType)+"\x00"+g.TargetID)).String()
	revision := int64(1)
	if old, err := d.RatingGroup(ctx, user, id); err == nil {
		revision = old.Revision
		canonicalMembers := func(members []model.RatingGroupMember) string {
			copy := append([]model.RatingGroupMember{}, members...)
			sort.Slice(copy, func(i, j int) bool { return copy[i].LibraryID < copy[j].LibraryID })
			for i := range copy {
				copy[i].Title = ""
				copy[i].Score = nil
				copy[i].Intent = 0
			}
			raw, _ := json.Marshal(copy)
			return string(raw)
		}
		before, _ := json.Marshal(old.Override)
		after, _ := json.Marshal(g.Override)
		manualChanged := (old.ManualScore == nil) != (g.ManualScore == nil) || !equalRatingScores(old.ManualScore, g.ManualScore)
		if string(before) != string(after) || manualChanged || old.SelectedLibraryID != g.SelectedLibraryID || canonicalMembers(old.Members) != canonicalMembers(g.Members) {
			revision++
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO rating_groups(id,user_id,tracker,media_type,target_id,title) VALUES(?,?,?,?,?,?) ON CONFLICT(user_id,tracker,media_type,target_id) DO NOTHING`, id, user, RatingTracker(g.Tracker), RatingKind(g.Tracker, g.MediaType), g.TargetID, g.Title); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE rating_groups SET title=?,manual_score=?,selected_library_id=?,revision=? WHERE id=? AND user_id=?`, g.Title, g.ManualScore, g.SelectedLibraryID, revision, id, user); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM rating_group_members WHERE group_id=?`, id); err != nil {
		return "", err
	}
	for _, m := range g.Members {
		// Moving a part invalidates pending decisions on its former native
		// destination as well as on the new group.
		if _, err := tx.ExecContext(ctx, `UPDATE rating_groups SET revision=revision+1 WHERE user_id=? AND tracker=? AND media_type=? AND id<>?
			AND id IN (SELECT group_id FROM rating_group_members WHERE library_id=?)`, user, RatingTracker(g.Tracker), RatingKind(g.Tracker, g.MediaType), id, m.LibraryID); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM rating_group_members WHERE library_id=? AND group_id<>? AND group_id IN
			(SELECT id FROM rating_groups WHERE user_id=? AND tracker=? AND media_type=?)`, m.LibraryID, id, user, RatingTracker(g.Tracker), RatingKind(g.Tracker, g.MediaType)); err != nil {
			return "", err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO rating_group_members(group_id,library_id,weight,explicit) VALUES(?,?,?,1)`, id, m.LibraryID, m.Weight); err != nil {
			return "", err
		}
	}
	raw, err := json.Marshal(g.Override)
	if err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO rating_policy_settings(user_id,scope,scope_key,policy) VALUES(?,'group',?,?) ON CONFLICT(user_id,scope,scope_key) DO UPDATE SET policy=excluded.policy`, user, id, string(raw)); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func (d *DB) KnownRatingBinding(ctx context.Context, user, tracker, kind, entry string) (*model.RatingGroup, error) {
	var id string
	err := d.db.QueryRowContext(ctx, `SELECT g.id FROM rating_groups g JOIN rating_group_members m ON m.group_id=g.id WHERE g.user_id=? AND g.tracker=? AND g.media_type=? AND m.library_id=? ORDER BY m.explicit DESC,g.revision DESC LIMIT 1`, user, RatingTracker(tracker), RatingKind(tracker, kind), entry).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return d.RatingGroup(ctx, user, id)
}

func (d *DB) ExplicitRatingBinding(ctx context.Context, user, tracker, kind, entry string) (*model.RatingGroup, error) {
	var id string
	err := d.db.QueryRowContext(ctx, `SELECT g.id FROM rating_groups g JOIN rating_group_members m ON m.group_id=g.id WHERE g.user_id=? AND g.tracker=? AND g.media_type=? AND m.library_id=? AND m.explicit=1 ORDER BY g.revision DESC LIMIT 1`, user, RatingTracker(tracker), RatingKind(tracker, kind), entry).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return d.RatingGroup(ctx, user, id)
}

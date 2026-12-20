package outbox

import "strings"

const (
	// CanonicalTimestampLayout formats UTC instants with fixed 9-digit fractional
	// seconds so RFC 3339, SQLite julianday/strftime, and lexicographical order agree.
	CanonicalTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

func sqlParseableTimestamp(col string) string {
	return `(CASE ` +
		`WHEN ` + col + ` IS NULL OR TRIM(` + col + `) = '' THEN NULL ` +
		`WHEN julianday(` + col + `) IS NOT NULL THEN ` + col + ` ` +
		`WHEN instr(substr(` + col + `, 20), ' +') > 0 THEN ` +
		`substr(` + col + `, 1, 18 + instr(substr(` + col + `, 20), ' +')) ` +
		`|| substr(` + col + `, 20 + instr(substr(` + col + `, 20), ' +'), 3) ` +
		`|| ':' || substr(` + col + `, 23 + instr(substr(` + col + `, 20), ' +'), 2) ` +
		`WHEN instr(substr(` + col + `, 20), ' -') > 0 THEN ` +
		`substr(` + col + `, 1, 18 + instr(substr(` + col + `, 20), ' -')) ` +
		`|| substr(` + col + `, 20 + instr(substr(` + col + `, 20), ' -'), 3) ` +
		`|| ':' || substr(` + col + `, 23 + instr(substr(` + col + `, 20), ' -'), 2) ` +
		`ELSE NULL END)`
}

func sqlTimestampJulian(col string) string {
	return `julianday(` + sqlParseableTimestamp(col) + `)`
}

func sqlTimestampNanoUTC(col string) string {
	parsed := sqlParseableTimestamp(col)
	rest := `substr(` + parsed + `, 21)`
	frac := `(CASE WHEN substr(` + parsed + `, 20, 1) <> '.' THEN '000000000' ` +
		`WHEN instr(` + rest + `, 'Z') > 0 THEN substr(substr(` + rest + `, 1, instr(` + rest + `, 'Z') - 1) || '000000000', 1, 9) ` +
		`WHEN instr(` + rest + `, '+') > 0 THEN substr(substr(` + rest + `, 1, instr(` + rest + `, '+') - 1) || '000000000', 1, 9) ` +
		`WHEN instr(` + rest + `, '-') > 0 THEN substr(substr(` + rest + `, 1, instr(` + rest + `, '-') - 1) || '000000000', 1, 9) ` +
		`ELSE substr(` + rest + ` || '000000000', 1, 9) END)`
	return `(CASE WHEN ` + parsed + ` IS NULL THEN NULL ELSE strftime('%Y-%m-%dT%H:%M:%S', ` + parsed + `) || '.' || ` + frac + ` || 'Z' END)`
}

func defaultCanonicalTrackerExpr(col string) string {
	return `(CASE LOWER(TRIM(` + col + `)) WHEN 'mal' THEN 'myanimelist' ELSE LOWER(TRIM(` + col + `)) END)`
}

func canonicalTrackerExpr(col string, aliases map[string]string) string {
	if len(aliases) == 0 {
		return defaultCanonicalTrackerExpr(col)
	}
	var b strings.Builder
	b.WriteString(`(CASE LOWER(TRIM(`)
	b.WriteString(col)
	b.WriteString(`))`)
	hasMAL := false
	for alias, canonical := range aliases {
		a := strings.ToLower(strings.TrimSpace(alias))
		c := strings.ToLower(strings.TrimSpace(canonical))
		if a == "" || c == "" || a == c {
			continue
		}
		if a == "mal" {
			hasMAL = true
		}
		b.WriteString(` WHEN '`)
		b.WriteString(strings.ReplaceAll(a, "'", "''"))
		b.WriteString(`' THEN '`)
		b.WriteString(strings.ReplaceAll(c, "'", "''"))
		b.WriteString(`'`)
	}
	if !hasMAL {
		b.WriteString(` WHEN 'mal' THEN 'myanimelist'`)
	}
	b.WriteString(` ELSE LOWER(TRIM(`)
	b.WriteString(col)
	b.WriteString(`)) END)`)
	return b.String()
}

func buildDispatchQueueCTE(aliases map[string]string) string {
	watchedJulian := sqlTimestampJulian("observation.watched_at")
	createdJulian := sqlTimestampJulian("o.created_at")
	watchedNano := sqlTimestampNanoUTC("observation.watched_at")
	createdNano := sqlTimestampNanoUTC("o.created_at")
	return `WITH observed_queue AS (
	SELECT o.*, o.rowid AS outbox_rowid,
	 CASE WHEN observation.historical = 1 AND ` + watchedJulian + ` IS NULL THEN 1 ELSE 0 END AS is_undated_historical,
	 CASE WHEN ` + watchedJulian + ` IS NOT NULL THEN 1 ELSE 0 END AS has_observed_date,
	 CASE WHEN observation.historical = 1 AND ` + watchedJulian + ` IS NULL THEN 0
	  ELSE COALESCE(` + watchedJulian + `, ` + createdJulian + `, 0) END AS occurrence_order,
	 CASE WHEN observation.historical = 1 AND ` + watchedJulian + ` IS NULL THEN ''
	  ELSE COALESCE(` + watchedNano + `, ` + createdNano + `, o.created_at, '') END AS occurrence_text,
	 ` + canonicalTrackerExpr("o.tracker", aliases) + ` AS canonical_tracker,
	 CASE WHEN o.media_type LIKE 'rate_%' THEN 1 ELSE 0 END AS dispatch_priority,
	 CASE
	  WHEN o.media_type LIKE 'rate_%' THEN substr(o.media_type,6)
	  WHEN o.media_type LIKE 'edit_%' THEN substr(o.media_type,6)
	  WHEN o.media_type LIKE 'plan_%' THEN substr(o.media_type,6)
	  ELSE o.media_type END AS base_media_type
	FROM sync_outbox o LEFT JOIN sync_playback_observations observation ON observation.event_id = o.id
	WHERE o.status IN ('pending','processing')
), dispatch_queue AS (
	SELECT observed_queue.*,
	 CASE WHEN base_media_type IN ('show','series') THEN 'show'
	  WHEN base_media_type IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter') THEN 'reading'
	  ELSE base_media_type END AS dispatch_kind,
	 ROW_NUMBER() OVER (ORDER BY
	  occurrence_order,
	  CASE WHEN is_undated_historical = 1 THEN season_number ELSE 0 END,
	  CASE WHEN is_undated_historical = 1 THEN episode_number ELSE 0 END,
	  occurrence_text,
	  CASE WHEN is_undated_historical = 0 THEN outbox_rowid ELSE 0 END,
	  season_number,
	  episode_number,
	  id) AS dispatch_order
	FROM observed_queue
) `
}

// Source occurrence keys identify individual plays, not a series. Their watched
// dates order genuine plays (including rewatches) across scans and webhooks.
// An undated historical snapshot has no occurrence chronology, so its episodes
// are ordered by their season/episode coordinates before dated playback.
var dispatchQueueCTE = buildDispatchQueueCTE(nil)

// A native target may be resolved while dispatching. The original source ID
// therefore also serializes that work, without guessing identities from titles.
const sameDispatchDestinationSQL = `prior.user_id = current.user_id AND prior.canonical_tracker = current.canonical_tracker
	AND prior.dispatch_kind = current.dispatch_kind AND prior.id <> current.id
	AND ((prior.media_item_id <> '' AND prior.media_item_id = current.media_item_id)
	 OR (prior.target_media_id NOT IN ('','unmapped') AND prior.target_media_id = current.target_media_id))`

// A score depends on playback establishing the destination first. Other work
// follows observed chronology, never a global monotonic episode-number rule.
const earlierDispatchSQL = `(prior.dispatch_priority < current.dispatch_priority
	OR (prior.dispatch_priority = current.dispatch_priority AND prior.dispatch_order < current.dispatch_order))`

func settledDispatchSQL(alias string) string {
	return `((` + alias + `.media_type NOT IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')
	 AND (` + alias + `.media_type <> 'anime' OR ` + alias + `.target_media_id = '' OR ` + alias + `.target_media_id = 'unmapped'))
	 OR ` + sqlTimestampNanoUTC(alias+`.updated_at`) + ` <= ?)`
}

package database

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
)

type aliasPlaybackCursor struct {
	user, tracker, target, event, source string
	watched                              sql.NullString
}

// reconcilePlaybackCursorAliases runs inside the alias migration transaction.
// Dates decide chronology; all fields of a cursor must belong to one event.
// Ambiguous collisions retain both rows and their plans for later resolution.
func reconcilePlaybackCursorAliases(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT user_id, tracker, target_id, event_id, source_key, watched_at
		FROM sync_playback_cursors WHERE LOWER(TRIM(tracker)) = 'mal'
		ORDER BY user_id, target_id, tracker`)
	if err != nil {
		return fmt.Errorf("dango: read legacy playback cursors: %w", err)
	}
	var legacy []aliasPlaybackCursor
	for rows.Next() {
		var cursor aliasPlaybackCursor
		if err := rows.Scan(&cursor.user, &cursor.tracker, &cursor.target, &cursor.event, &cursor.source, &cursor.watched); err != nil {
			rows.Close()
			return fmt.Errorf("dango: scan legacy playback cursor: %w", err)
		}
		legacy = append(legacy, cursor)
	}
	readErr := rows.Err()
	closeErr := rows.Close()
	if readErr != nil {
		return fmt.Errorf("dango: iterate legacy playback cursors: %w", readErr)
	}
	if closeErr != nil {
		return fmt.Errorf("dango: close legacy playback cursors: %w", closeErr)
	}
	for _, cursor := range legacy {
		var canonical aliasPlaybackCursor
		err := tx.QueryRow(`SELECT event_id, source_key, watched_at FROM sync_playback_cursors
			WHERE user_id = ? AND tracker = 'myanimelist' AND target_id = ?`, cursor.user, cursor.target).
			Scan(&canonical.event, &canonical.source, &canonical.watched)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := tx.Exec(`UPDATE sync_playback_cursors SET tracker = 'myanimelist'
				WHERE user_id = ? AND tracker = ? AND target_id = ?`, cursor.user, cursor.tracker, cursor.target); err != nil {
				return fmt.Errorf("dango: rename legacy playback cursor: %w", err)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("dango: read canonical playback cursor: %w", err)
		}
		legacyDate, legacyKnown := parseFlexibleTimestamp(cursor.watched.String)
		canonicalDate, canonicalKnown := parseFlexibleTimestamp(canonical.watched.String)
		sameEvent := cursor.event == canonical.event && cursor.source == canonical.source
		missingDates := strings.TrimSpace(cursor.watched.String) == "" && strings.TrimSpace(canonical.watched.String) == ""
		useLegacy := false
		switch {
		case legacyKnown && canonicalKnown && !legacyDate.Equal(canonicalDate):
			useLegacy = legacyDate.After(canonicalDate)
		case sameEvent && legacyKnown && canonicalKnown:
			// Same event, source key and instant: only the service spelling differs.
		case sameEvent && legacyKnown && !canonicalKnown:
			useLegacy = true // Enrich the same occurrence with its known date.
		case sameEvent && canonicalKnown && !legacyKnown:
		case sameEvent && missingDates:
		default:
			log.Printf("[WARN] [CORE] Playback cursor alias conflict for user=%q target=%q: retained canonical event=%q and alias event=%q because chronology is ambiguous", cursor.user, cursor.target, canonical.event, cursor.event)
			continue
		}
		if useLegacy {
			if _, err := tx.Exec(`UPDATE sync_playback_cursors SET event_id = ?, source_key = ?, watched_at = ?
				WHERE user_id = ? AND tracker = 'myanimelist' AND target_id = ?`, cursor.event, cursor.source, cursor.watched,
				cursor.user, cursor.target); err != nil {
				return fmt.Errorf("dango: reconcile latest playback cursor: %w", err)
			}
		}
		if _, err := tx.Exec(`DELETE FROM sync_playback_cursors WHERE user_id = ? AND tracker = ? AND target_id = ?`,
			cursor.user, cursor.tracker, cursor.target); err != nil {
			return fmt.Errorf("dango: remove reconciled playback cursor alias: %w", err)
		}
	}
	return nil
}

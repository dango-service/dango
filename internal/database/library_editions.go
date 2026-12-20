package database

import (
	"database/sql"
	"errors"
	"strings"
)

// SQLite table constraints can only be removed by rebuilding the table. Preserve
// all columns, custom indexes, triggers and referenced row IDs in one transaction.
func migrateLibraryEditionIdentity(db *sql.DB) error {
	const old = "UNIQUE(user_id, media_type, title, year)"
	const index = `CREATE UNIQUE INDEX IF NOT EXISTS idx_library_video_title_year ON library_entries(user_id,media_type,title,year)
    WHERE media_type NOT IN ('manga','manhwa','manhua','novel','oneshot','reading','chapter')`
	var definition string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='library_entries'").Scan(&definition); err != nil {
		return err
	}
	if !strings.Contains(definition, old) {
		_, err := db.Exec(index)
		return err
	}
	if _, err := db.Exec("PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	defer db.Exec("PRAGMA foreign_keys=ON")
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT sql FROM sqlite_master WHERE tbl_name='library_entries' AND type IN ('index','trigger') AND sql IS NOT NULL")
	if err != nil {
		return err
	}
	var objects []string
	for rows.Next() {
		var ddl string
		if err := rows.Scan(&ddl); err != nil {
			rows.Close()
			return err
		}
		objects = append(objects, ddl)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	i := strings.Index(definition, old)
	def := strings.TrimSuffix(strings.TrimSpace(definition[:i]), ",") + definition[i+len(old):]
	statements := []string{strings.Replace(def, "library_entries", "library_editions_new", 1),
		"INSERT INTO library_editions_new SELECT * FROM library_entries",
		"DROP TABLE library_entries",
		"ALTER TABLE library_editions_new RENAME TO library_entries"}
	statements = append(statements, objects...)
	for _, stmt := range append(statements, index) {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	var broken bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&broken); err != nil {
		return err
	}
	if broken {
		return errors.New("library edition migration found a broken foreign key")
	}
	return tx.Commit()
}

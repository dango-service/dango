package database_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestUpgradeSeparatesReadingEditionsAndPreservesLibraryReferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "library.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	old := strings.Replace(database.SchemaSQL, "FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE\n);\nCREATE INDEX IF NOT EXISTS idx_library_user_type", "FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE,\n UNIQUE(user_id, media_type, title, year)\n);\nCREATE INDEX IF NOT EXISTS idx_library_user_type", 1)
	if old == database.SchemaSQL {
		t.Fatal("old schema fixture missing")
	}
	if _, err := raw.Exec(old); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO users(id,username,display_name,password_hash) VALUES('u','reader','Reader','test');
        INSERT INTO library_entries(id,user_id,media_type,title,year,mal_id) VALUES('first','u','novel','Shared',2020,100);
        CREATE TABLE edition_reference(id TEXT REFERENCES library_entries(id) ON DELETE CASCADE);
        INSERT INTO edition_reference VALUES('first')`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	year, mal := 2020, 200
	next := &model.LibraryEntry{UserID: "u", MediaType: "novel", Title: "Shared", Year: &year, MALID: &mal}
	if err := db.UpsertLibraryEntry(ctx, next); err != nil || next.ID == "first" {
		t.Fatalf("edition collision: %s %v", next.ID, err)
	}
	results := make(chan error, 8)
	for i := 0; i < cap(results); i++ {
		go func() {
			copy := &model.LibraryEntry{UserID: "u", MediaType: "novel", Title: "Translated title", Year: &year, MALID: &mal}
			err := db.UpsertLibraryEntry(ctx, copy)
			if err == nil && copy.ID != next.ID {
				err = fmt.Errorf("concurrent update created edition %s", copy.ID)
			}
			results <- err
		}()
	}
	for i := 0; i < cap(results); i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	var count, enabled int
	if err := db.SQLDB().QueryRow("SELECT COUNT(*) FROM edition_reference").Scan(&count); err != nil || count != 1 {
		t.Fatalf("orphaned dependent row: %d %v", count, err)
	}
	if err := db.SQLDB().QueryRow("PRAGMA foreign_keys").Scan(&enabled); err != nil || enabled != 1 {
		t.Fatalf("foreign keys disabled: %v", err)
	}
}

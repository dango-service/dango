package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
)

// VacuumInto writes a consistent snapshot of the live SQLite WAL database to destPath.
func (d *DB) VacuumInto(ctx context.Context, destPath string) error {
	if d == nil || d.db == nil {
		return fmt.Errorf("database is not open")
	}
	return vacuumSQLiteInto(ctx, d.db, destPath)
}

// VacuumFileInto opens an existing SQLite database file and writes a consistent snapshot to destPath.
func VacuumFileInto(ctx context.Context, srcPath, destPath string) error {
	srcDB, err := sql.Open("sqlite", srcPath)
	if err != nil {
		return fmt.Errorf("open sqlite %s: %w", filepath.Base(srcPath), err)
	}
	defer srcDB.Close()
	srcDB.SetMaxOpenConns(1)
	if _, err := srcDB.ExecContext(ctx, "PRAGMA busy_timeout = 5000;"); err != nil {
		return fmt.Errorf("configure sqlite %s: %w", filepath.Base(srcPath), err)
	}
	return vacuumSQLiteInto(ctx, srcDB, destPath)
}

func vacuumSQLiteInto(ctx context.Context, db *sql.DB, destPath string) error {
	if err := os.Remove(destPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove existing snapshot target: %w", err)
	}
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", destPath); err != nil {
		return fmt.Errorf("vacuum into %s: %w", filepath.Base(destPath), err)
	}
	return nil
}

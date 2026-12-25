package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

func TestDatabaseBackupCreateListRestoreDelete(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "dango.db")
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	admin := &model.User{ID: "u-admin", Username: "admin", Role: "admin", Enabled: true}
	member := &model.User{ID: "u-member", Username: "member", Role: "member", Enabled: true}
	if err := db.CreateUser(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if err := db.CreateUser(ctx, member); err != nil {
		t.Fatalf("create member: %v", err)
	}
	if err := db.SetSetting(ctx, "test_backup_marker", "before"); err != nil {
		t.Fatalf("set marker: %v", err)
	}

	s := &Server{db: db, cfg: &config.Config{DataDir: tmp, DBPath: dbPath, DevMode: false}}

	// Non-admin & API tokens must be rejected
	memberReq := httptest.NewRequest(http.MethodPost, "/api/v1/system/backups", bytes.NewReader([]byte(`{"include_caches":false}`)))
	memberReq = memberReq.WithContext(withAuthKind(withUser(memberReq.Context(), member), authKindSession))
	memberRec := httptest.NewRecorder()
	s.handleBackupCreate(memberRec, memberReq)
	if memberRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member, got %d", memberRec.Code)
	}

	tokReq := httptest.NewRequest(http.MethodGet, "/api/v1/system/backups", nil)
	tokReq = tokReq.WithContext(withAuthKind(withUser(tokReq.Context(), admin), authKindAPIToken))
	tokRec := httptest.NewRecorder()
	s.handleBackupsList(tokRec, tokReq)
	if tokRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for API token, got %d", tokRec.Code)
	}

	// Create core backup
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/system/backups", bytes.NewReader([]byte(`{"include_caches":false}`)))
	createReq = createReq.WithContext(withAuthKind(withUser(createReq.Context(), admin), authKindSession))
	createRec := httptest.NewRecorder()
	s.handleBackupCreate(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create backup failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Backup backupSummary `json:"backup"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if createResp.Backup.Name == "" || len(createResp.Backup.Files) != 1 || createResp.Backup.Files[0] != "dango.db" {
		t.Fatalf("unexpected backup summary: %+v", createResp.Backup)
	}

	// List backups
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/system/backups", nil)
	listReq = listReq.WithContext(withAuthKind(withUser(listReq.Context(), admin), authKindSession))
	listRec := httptest.NewRecorder()
	s.handleBackupsList(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list failed: %d", listRec.Code)
	}

	// Modify DB then restore backup and verify pre-restore safety backup was created
	if err := db.SetSetting(ctx, "test_backup_marker", "after"); err != nil {
		t.Fatalf("update marker: %v", err)
	}
	restoreBody, _ := json.Marshal(map[string]string{"name": createResp.Backup.Name})
	restoreReq := httptest.NewRequest(http.MethodPost, "/api/v1/system/backups/restore", bytes.NewReader(restoreBody))
	restoreReq = restoreReq.WithContext(withAuthKind(withUser(restoreReq.Context(), admin), authKindSession))
	restoreRec := httptest.NewRecorder()
	s.handleBackupRestore(restoreRec, restoreReq)
	if restoreRec.Code != http.StatusOK {
		t.Fatalf("restore failed: %d %s", restoreRec.Code, restoreRec.Body.String())
	}
	var restoreResp struct {
		RestartRequired  bool   `json:"restart_required"`
		PreRestoreBackup string `json:"pre_restore_backup"`
	}
	if err := json.Unmarshal(restoreRec.Body.Bytes(), &restoreResp); err != nil {
		t.Fatalf("decode restore response: %v", err)
	}
	if !restoreResp.RestartRequired || restoreResp.PreRestoreBackup == "" {
		t.Fatalf("expected restart_required and pre_restore_backup, got %+v", restoreResp)
	}

	// Re-open restored DB file and confirm marker rolled back to "before"
	restoredDB, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer restoredDB.Close()
	got, err := restoredDB.GetSetting(ctx, "test_backup_marker")
	if err != nil || got != "before" {
		t.Fatalf("expected restored marker 'before', got %q (err=%v)", got, err)
	}

	// Invalid path traversal name must be rejected
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/system/backups/bad", nil)
	delReq.SetPathValue("name", "../dango.db")
	delReq = delReq.WithContext(withAuthKind(withUser(delReq.Context(), admin), authKindSession))
	delRec := httptest.NewRecorder()
	s.handleBackupDelete(delRec, delReq)
	if delRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal, got %d", delRec.Code)
	}

	// Delete created backup
	delReq = httptest.NewRequest(http.MethodDelete, "/api/v1/system/backups/"+createResp.Backup.Name, nil)
	delReq.SetPathValue("name", createResp.Backup.Name)
	delReq = delReq.WithContext(withAuthKind(withUser(delReq.Context(), admin), authKindSession))
	delRec = httptest.NewRecorder()
	s.handleBackupDelete(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete failed: %d", delRec.Code)
	}
	if _, err := os.Stat(filepath.Join(tmp, "backups", createResp.Backup.Name)); !os.IsNotExist(err) {
		t.Fatalf("expected backup archive to be removed")
	}

	// Second restore while restart is pending must return 409 Conflict
	secondRestoreReq := httptest.NewRequest(http.MethodPost, "/api/v1/system/backups/restore", bytes.NewReader(restoreBody))
	secondRestoreReq = secondRestoreReq.WithContext(withAuthKind(withUser(secondRestoreReq.Context(), admin), authKindSession))
	secondRestoreRec := httptest.NewRecorder()
	s.handleBackupRestore(secondRestoreRec, secondRestoreReq)
	if secondRestoreRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on second restore before restart, got %d", secondRestoreRec.Code)
	}

	// ServeHTTP must reject non-health requests with 503 while restore is pending restart
	apiReq := httptest.NewRequest(http.MethodGet, "/api/v1/system/backups", nil)
	apiRec := httptest.NewRecorder()
	s.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 while restore pending restart, got %d", apiRec.Code)
	}
}

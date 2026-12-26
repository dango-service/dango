package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/database"
)

const (
	backupArchiveMaxBytes = 256 << 20 // 256 MiB
	backupEntryMaxBytes   = 256 << 20 // 256 MiB
	backupManifestName    = "manifest.json"
)

var (
	backupFileNamePattern = regexp.MustCompile(`^(?:dango-backup|pre-restore)-[A-Za-z0-9_.-]+\.zip$`)
	sqliteHeaderMagic     = []byte("SQLite format 3\x00")
)

type backupManifest struct {
	Version       string            `json:"version"`
	CreatedAt     string            `json:"created_at"`
	IncludeCaches bool              `json:"include_caches"`
	Files         map[string]string `json:"files"` // filename -> sha256 hex
	Sizes         map[string]int64  `json:"sizes"` // filename -> bytes
}

type backupSummary struct {
	Name          string   `json:"name"`
	CreatedAt     string   `json:"created_at"`
	SizeBytes     int64    `json:"size_bytes"`
	IncludeCaches bool     `json:"include_caches"`
	Files         []string `json:"files"`
}

func (s *Server) backupsDir() string {
	dataDir := "./data"
	if s.cfg != nil && strings.TrimSpace(s.cfg.DataDir) != "" {
		dataDir = s.cfg.DataDir
	}
	return filepath.Join(dataDir, "backups")
}

func (s *Server) coreDBPath() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.DBPath) != "" {
		return s.cfg.DBPath
	}
	return "./dango.db"
}

func (s *Server) cacheDBPath(filename string) string {
	dataDir := "./data"
	if s.cfg != nil && strings.TrimSpace(s.cfg.DataDir) != "" {
		dataDir = s.cfg.DataDir
	}
	return filepath.Join(dataDir, filename)
}

func (s *Server) requireBackupAdmin(w http.ResponseWriter, r *http.Request) bool {
	u := UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return false
	}
	if !(s.cfg != nil && s.cfg.DevMode) && AuthKindFromContext(r.Context()) == authKindAPIToken {
		writeError(w, http.StatusForbidden, "API tokens cannot manage database backups")
		return false
	}
	if u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return false
	}
	return true
}

func isValidBackupName(name string) bool {
	return name != "" && name == filepath.Base(name) && !strings.Contains(name, "..") && backupFileNamePattern.MatchString(name)
}

func (s *Server) createBackupArchive(ctx context.Context, prefix string, includeCaches bool) (*backupSummary, error) {
	dir := s.backupsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create backups dir: %w", err)
	}

	tmpDir, err := os.MkdirTemp(dir, ".tmp-backup-*")
	if err != nil {
		return nil, fmt.Errorf("create temp backup dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	manifest := backupManifest{
		Version:       "1",
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		IncludeCaches: includeCaches,
		Files:         make(map[string]string),
		Sizes:         make(map[string]int64),
	}

	coreSnap := filepath.Join(tmpDir, "dango.db")
	if err := s.db.VacuumInto(ctx, coreSnap); err != nil {
		return nil, fmt.Errorf("snapshot dango.db: %w", err)
	}
	if err := recordBackupFile(&manifest, "dango.db", coreSnap); err != nil {
		return nil, err
	}

	if includeCaches {
		for _, name := range []string{"mappings.db", "catalog_cache.db"} {
			src := s.cacheDBPath(name)
			if _, err := os.Stat(src); err != nil {
				continue
			}
			snap := filepath.Join(tmpDir, name)
			if err := database.VacuumFileInto(ctx, src, snap); err != nil {
				return nil, fmt.Errorf("snapshot %s: %w", name, err)
			}
			if err := recordBackupFile(&manifest, name, snap); err != nil {
				return nil, err
			}
		}
	}

	stamp := time.Now().UTC().Format("2006-01-02_150405")
	archiveName := fmt.Sprintf("%s-%s.zip", prefix, stamp)
	archivePath := filepath.Join(dir, archiveName)
	for i := 1; ; i++ {
		if _, err := os.Stat(archivePath); os.IsNotExist(err) {
			break
		}
		archiveName = fmt.Sprintf("%s-%s_%d.zip", prefix, stamp, i)
		archivePath = filepath.Join(dir, archiveName)
	}

	tmpZip := archivePath + ".tmp"
	zf, err := os.OpenFile(tmpZip, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create archive: %w", err)
	}
	zw := zip.NewWriter(zf)

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		zw.Close()
		zf.Close()
		os.Remove(tmpZip)
		return nil, err
	}
	if mw, err := zw.Create(backupManifestName); err != nil {
		zw.Close()
		zf.Close()
		os.Remove(tmpZip)
		return nil, err
	} else if _, err := mw.Write(manifestBytes); err != nil {
		zw.Close()
		zf.Close()
		os.Remove(tmpZip)
		return nil, err
	}

	fileNames := make([]string, 0, len(manifest.Files))
	for name := range manifest.Files {
		fileNames = append(fileNames, name)
	}
	sort.Strings(fileNames)

	for _, name := range fileNames {
		fp := filepath.Join(tmpDir, name)
		in, err := os.Open(fp)
		if err != nil {
			zw.Close()
			zf.Close()
			os.Remove(tmpZip)
			return nil, err
		}
		out, err := zw.Create(name)
		if err != nil {
			in.Close()
			zw.Close()
			zf.Close()
			os.Remove(tmpZip)
			return nil, err
		}
		_, copyErr := io.Copy(out, in)
		in.Close()
		if copyErr != nil {
			zw.Close()
			zf.Close()
			os.Remove(tmpZip)
			return nil, copyErr
		}
	}

	if err := zw.Close(); err != nil {
		zf.Close()
		os.Remove(tmpZip)
		return nil, err
	}
	if err := zf.Close(); err != nil {
		os.Remove(tmpZip)
		return nil, err
	}
	if err := os.Rename(tmpZip, archivePath); err != nil {
		os.Remove(tmpZip)
		return nil, err
	}
	info, err := os.Stat(archivePath)
	if err != nil {
		return nil, err
	}
	return &backupSummary{
		Name:          archiveName,
		CreatedAt:     manifest.CreatedAt,
		SizeBytes:     info.Size(),
		IncludeCaches: manifest.IncludeCaches,
		Files:         fileNames,
	}, nil
}

func recordBackupFile(manifest *backupManifest, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	manifest.Files[name] = hex.EncodeToString(h.Sum(nil))
	manifest.Sizes[name] = n
	return nil
}

func readBackupSummary(path string, info os.FileInfo) backupSummary {
	summary := backupSummary{
		Name:      info.Name(),
		CreatedAt: info.ModTime().UTC().Format(time.RFC3339),
		SizeBytes: info.Size(),
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return summary
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == backupManifestName {
			rc, err := f.Open()
			if err != nil {
				continue
			}
			var m backupManifest
			if err := json.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&m); err == nil {
				if m.CreatedAt != "" {
					summary.CreatedAt = m.CreatedAt
				}
				summary.IncludeCaches = m.IncludeCaches
				for name := range m.Files {
					summary.Files = append(summary.Files, name)
				}
				sort.Strings(summary.Files)
			}
			rc.Close()
			break
		}
	}
	return summary
}

func (s *Server) handleBackupsList(w http.ResponseWriter, r *http.Request) {
	if !s.requireBackupAdmin(w, r) {
		return
	}
	dir := s.backupsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{"backups": []backupSummary{}})
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to list backups")
		return
	}
	backups := make([]backupSummary, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !isValidBackupName(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, readBackupSummary(filepath.Join(dir, entry.Name()), info))
	}
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].CreatedAt > backups[j].CreatedAt
	})
	writeJSON(w, http.StatusOK, map[string]any{"backups": backups})
}

func (s *Server) handleBackupCreate(w http.ResponseWriter, r *http.Request) {
	if !s.requireBackupAdmin(w, r) {
		return
	}
	s.backupMu.Lock()
	defer s.backupMu.Unlock()
	var req struct {
		IncludeCaches bool `json:"include_caches"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	}
	summary, err := s.createBackupArchive(r.Context(), "dango-backup", req.IncludeCaches)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create backup: "+err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"backup": summary})
}

func (s *Server) handleBackupDownload(w http.ResponseWriter, r *http.Request) {
	if !s.requireBackupAdmin(w, r) {
		return
	}
	name := r.PathValue("name")
	if !isValidBackupName(name) {
		writeError(w, http.StatusBadRequest, "Invalid backup filename")
		return
	}
	fp := filepath.Join(s.backupsDir(), name)
	if _, err := os.Stat(fp); err != nil {
		writeError(w, http.StatusNotFound, "Backup not found")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	http.ServeFile(w, r, fp)
}

func (s *Server) handleBackupDelete(w http.ResponseWriter, r *http.Request) {
	if !s.requireBackupAdmin(w, r) {
		return
	}
	name := r.PathValue("name")
	if !isValidBackupName(name) {
		writeError(w, http.StatusBadRequest, "Invalid backup filename")
		return
	}
	fp := filepath.Join(s.backupsDir(), name)
	if err := os.Remove(fp); err != nil {
		if os.IsNotExist(err) {
			writeError(w, http.StatusNotFound, "Backup not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to delete backup")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	if !s.requireBackupAdmin(w, r) {
		return
	}
	s.backupMu.Lock()
	defer s.backupMu.Unlock()
	if s.restorePending.Load() {
		writeError(w, http.StatusConflict, "A database restore is already pending restart")
		return
	}
	var archivePath string
	var cleanupUpload func()

	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, backupArchiveMaxBytes)
		if err := r.ParseMultipartForm(16 << 20); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid upload or archive exceeds 256 MiB")
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusBadRequest, "Missing backup archive file")
			return
		}
		defer file.Close()
		tmp, err := os.CreateTemp("", "dango-restore-*.zip")
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to buffer uploaded backup")
			return
		}
		if _, err := io.Copy(tmp, io.LimitReader(file, backupArchiveMaxBytes)); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			writeError(w, http.StatusBadRequest, "Failed to read uploaded backup")
			return
		}
		tmp.Close()
		archivePath = tmp.Name()
		cleanupUpload = func() { os.Remove(archivePath) }
	} else {
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || !isValidBackupName(req.Name) {
			writeError(w, http.StatusBadRequest, "Invalid backup filename")
			return
		}
		archivePath = filepath.Join(s.backupsDir(), req.Name)
		if _, err := os.Stat(archivePath); err != nil {
			writeError(w, http.StatusNotFound, "Backup not found")
			return
		}
	}
	if cleanupUpload != nil {
		defer cleanupUpload()
	}

	stageDir, restoredFiles, err := validateAndStageBackup(archivePath)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer os.RemoveAll(stageDir)

	safetyBackup, err := s.createBackupArchive(r.Context(), "pre-restore", true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create automatic pre-restore backup: "+err.Error())
		return
	}

	targets := map[string]string{
		"dango.db":         s.coreDBPath(),
		"mappings.db":      s.cacheDBPath("mappings.db"),
		"catalog_cache.db": s.cacheDBPath("catalog_cache.db"),
	}

	type swapPlan struct {
		name       string
		dst        string
		tmp        string
		origBackup string
		hadOrig    bool
		swapped    bool
	}
	staged := make([]swapPlan, 0, len(restoredFiles))
	cleanupStaged := func() {
		for _, plan := range staged {
			if plan.tmp != "" {
				_ = os.Remove(plan.tmp)
			}
		}
	}
	for _, name := range restoredFiles {
		dst, ok := targets[name]
		if !ok {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			cleanupStaged()
			writeError(w, http.StatusInternalServerError, "Failed to prepare target directory")
			return
		}
		src := filepath.Join(stageDir, name)
		tmpFile, err := os.CreateTemp(filepath.Dir(dst), ".dango-restore-*")
		if err != nil {
			cleanupStaged()
			writeError(w, http.StatusInternalServerError, "Failed to stage restored database: "+name)
			return
		}
		tmpDst := tmpFile.Name()
		_ = tmpFile.Close()
		if err := copyFileAtomic(src, tmpDst); err != nil {
			_ = os.Remove(tmpDst)
			cleanupStaged()
			writeError(w, http.StatusInternalServerError, "Failed to stage restored database: "+name)
			return
		}
		staged = append(staged, swapPlan{name: name, dst: dst, tmp: tmpDst})
	}

	// Pause background processing and close active SQLite handles before replacing files.
	s.isPaused.Store(true)
	if s.outboxEngine != nil {
		s.outboxEngine.Pause()
	}
	for _, plan := range staged {
		if plan.name == "catalog_cache.db" {
			s.catalogCacheMu.Lock()
			if s.catalogCache != nil {
				_ = s.catalogCache.Close()
				s.catalogCache = nil
			}
			s.catalogCacheMu.Unlock()
		}
	}
	for _, plan := range staged {
		if plan.name == "dango.db" && s.db != nil {
			_ = s.db.Close()
			break
		}
	}

	rollbackSwaps := func() {
		for i := len(staged) - 1; i >= 0; i-- {
			plan := &staged[i]
			if !plan.swapped {
				if plan.tmp != "" {
					_ = os.Remove(plan.tmp)
				}
				continue
			}
			if plan.hadOrig && plan.origBackup != "" {
				_ = os.Rename(plan.origBackup, plan.dst)
			} else {
				_ = os.Remove(plan.dst)
			}
		}
	}

	for i := range staged {
		plan := &staged[i]
		if _, err := os.Stat(plan.dst); err == nil {
			backupFile, err := os.CreateTemp(filepath.Dir(plan.dst), ".dango-pre-swap-*")
			if err != nil {
				rollbackSwaps()
				writeError(w, http.StatusInternalServerError, "Failed to backup existing database before swap: "+plan.name)
				return
			}
			origBackup := backupFile.Name()
			_ = backupFile.Close()
			_ = os.Remove(origBackup)
			if err := os.Rename(plan.dst, origBackup); err != nil {
				rollbackSwaps()
				writeError(w, http.StatusInternalServerError, "Failed to move existing database before swap: "+plan.name)
				return
			}
			plan.origBackup = origBackup
			plan.hadOrig = true
		}
		if err := os.Rename(plan.tmp, plan.dst); err != nil {
			if plan.hadOrig && plan.origBackup != "" {
				_ = os.Rename(plan.origBackup, plan.dst)
			}
			rollbackSwaps()
			writeError(w, http.StatusInternalServerError, "Failed to replace database: "+plan.name)
			return
		}
		plan.tmp = ""
		plan.swapped = true
		// Remove stale WAL/SHM sidecars so the restored database opens cleanly on restart.
		_ = os.Remove(plan.dst + "-wal")
		_ = os.Remove(plan.dst + "-shm")
	}

	for _, plan := range staged {
		if plan.origBackup != "" {
			_ = os.Remove(plan.origBackup)
		}
	}
	s.restorePending.Store(true)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"restart_required":   true,
		"restored_files":     restoredFiles,
		"pre_restore_backup": safetyBackup.Name,
	})
}

func validateAndStageBackup(archivePath string) (string, []string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", nil, fmt.Errorf("invalid zip archive")
	}
	defer zr.Close()

	allowed := map[string]bool{
		"dango.db":         true,
		"mappings.db":      true,
		"catalog_cache.db": true,
	}

	entries := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Name != filepath.Base(f.Name) || strings.Contains(f.Name, "..") {
			return "", nil, fmt.Errorf("archive contains unsafe path: %s", f.Name)
		}
		if f.Name != backupManifestName && !allowed[f.Name] {
			return "", nil, fmt.Errorf("archive contains unexpected file: %s", f.Name)
		}
		entries[f.Name] = f
	}

	mf, ok := entries[backupManifestName]
	if !ok {
		return "", nil, fmt.Errorf("backup archive is missing manifest.json")
	}
	mrc, err := mf.Open()
	if err != nil {
		return "", nil, fmt.Errorf("cannot read manifest.json")
	}
	var manifest backupManifest
	err = json.NewDecoder(io.LimitReader(mrc, 1<<20)).Decode(&manifest)
	mrc.Close()
	if err != nil || len(manifest.Files) == 0 {
		return "", nil, fmt.Errorf("invalid manifest.json")
	}
	if _, hasCore := manifest.Files["dango.db"]; !hasCore {
		return "", nil, fmt.Errorf("backup archive must include dango.db")
	}

	stageDir, err := os.MkdirTemp("", "dango-stage-restore-*")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create staging directory")
	}

	restored := make([]string, 0, len(manifest.Files))
	for name, expectedHash := range manifest.Files {
		if !allowed[name] {
			os.RemoveAll(stageDir)
			return "", nil, fmt.Errorf("unsupported database in manifest: %s", name)
		}
		zf, ok := entries[name]
		if !ok {
			os.RemoveAll(stageDir)
			return "", nil, fmt.Errorf("missing file listed in manifest: %s", name)
		}
		rc, err := zf.Open()
		if err != nil {
			os.RemoveAll(stageDir)
			return "", nil, fmt.Errorf("cannot read %s from archive", name)
		}
		dst := filepath.Join(stageDir, name)
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			rc.Close()
			os.RemoveAll(stageDir)
			return "", nil, fmt.Errorf("cannot stage %s", name)
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(out, h), io.LimitReader(rc, backupEntryMaxBytes+1))
		rc.Close()
		out.Close()
		if copyErr != nil || n > backupEntryMaxBytes {
			os.RemoveAll(stageDir)
			return "", nil, fmt.Errorf("failed to extract %s", name)
		}
		if hex.EncodeToString(h.Sum(nil)) != strings.ToLower(expectedHash) {
			os.RemoveAll(stageDir)
			return "", nil, fmt.Errorf("checksum mismatch for %s", name)
		}
		header := make([]byte, len(sqliteHeaderMagic))
		hf, err := os.Open(dst)
		if err != nil {
			os.RemoveAll(stageDir)
			return "", nil, fmt.Errorf("cannot inspect %s", name)
		}
		_, err = io.ReadFull(hf, header)
		hf.Close()
		if err != nil || !bytes.Equal(header, sqliteHeaderMagic) {
			os.RemoveAll(stageDir)
			return "", nil, fmt.Errorf("file is not a valid SQLite database: %s", name)
		}
		restored = append(restored, name)
	}
	sort.Strings(restored)
	return stageDir, restored, nil
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

package catalogcache

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/providers/contracts"
	_ "modernc.org/sqlite"
)

const (
	FinishedCatalogTTL = 30 * 24 * time.Hour
	ActiveCatalogTTL   = 6 * time.Hour
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS catalog_entries (
	cache_key TEXT PRIMARY KEY,
	provider TEXT NOT NULL,
	media_id TEXT NOT NULL,
	media_family TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	english_title TEXT NOT NULL DEFAULT '',
	romaji_title TEXT NOT NULL DEFAULT '',
	native_title TEXT NOT NULL DEFAULT '',
	synonyms_json TEXT NOT NULL DEFAULT '[]',
	year INTEGER NOT NULL DEFAULT 0,
	video_format TEXT NOT NULL DEFAULT '',
	release_status TEXT NOT NULL DEFAULT '',
	total_episodes INTEGER NOT NULL DEFAULT 0,
	total_chapters INTEGER NOT NULL DEFAULT 0,
	total_volumes INTEGER NOT NULL DEFAULT 0,
	is_adult INTEGER NOT NULL DEFAULT -1,
	anilist_id INTEGER NOT NULL DEFAULT 0,
	mal_id INTEGER NOT NULL DEFAULT 0,
	related_ids_json TEXT NOT NULL DEFAULT '{}',
	cover_urls_json TEXT NOT NULL DEFAULT '[]',
	checked_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_catalog_entries_identity ON catalog_entries(provider, media_id, media_family);

CREATE TABLE IF NOT EXISTS poster_images (
	cache_key TEXT PRIMARY KEY,
	content_type TEXT NOT NULL,
	image_data BLOB NOT NULL,
	last_used_at INTEGER NOT NULL
);
`

// Entry represents a persistent cached catalog record stored outside mappings.db and dango.db.
type Entry struct {
	CacheKey   string
	Record     contracts.CatalogRecord
	RelatedIDs map[string]string
	CheckedAt  time.Time
}

// Store persists resolved catalog metadata (counts, adult flags, cross-IDs) and
// poster images in a standalone SQLite database (catalog_cache.db) so rebuilding
// mappings.db never discards cached metadata or covers.
type Store struct {
	db   *sql.DB
	path string
}

func sqliteDSN(dbPath string, pragmas ...string) string {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == ":memory:" || strings.HasPrefix(trimmed, "file:") {
		return trimmed
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		absPath = trimmed
	}
	slash := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	if len(pragmas) > 0 {
		q := url.Values{}
		for _, p := range pragmas {
			q.Add("_pragma", p)
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// Open opens or initializes catalog_cache.db at the given path.
func Open(dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("catalogcache: dbPath is required")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("catalogcache: create directory: %w", err)
	}
	// Apply pragmas in the DSN so every connection opened under SetMaxIdleConns(0)
	// keeps WAL, busy_timeout, cache_size, and synchronous=NORMAL.
	dsn := sqliteDSN(
		dbPath,
		"journal_mode(WAL)",
		"synchronous(NORMAL)",
		"busy_timeout(5000)",
		"temp_store(MEMORY)",
		"cache_size(-4000)",
	)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("catalogcache: open sqlite: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	// Keep 0 idle connections when used in ephemeral test dirs so Windows cleans
	// up temp directories reliably even if a test does not invoke Close explicitly.
	sqlDB.SetMaxIdleConns(0)
	sqlDB.SetConnMaxLifetime(0)

	if _, err := sqlDB.Exec(schemaSQL); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("catalogcache: schema: %w", err)
	}
	return &Store{db: sqlDB, path: dbPath}, nil
}

// Close closes the catalog_cache.db handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// IsFinishedStatus returns true when a catalog entry is permanently finished and
// safe for long-lived metadata caching.
func IsFinishedStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "finished", "finished_airing", "ended", "canceled", "cancelled":
		return true
	default:
		return false
	}
}

func entryTTL(status string) time.Duration {
	if IsFinishedStatus(status) {
		return FinishedCatalogTTL
	}
	return ActiveCatalogTTL
}

// GetFresh retrieves a cached catalog entry only if its TTL has not expired.
func (s *Store) GetFresh(ctx context.Context, cacheKey string, now time.Time) (*Entry, bool, error) {
	e, err := s.Get(ctx, cacheKey)
	if err != nil || e == nil {
		return e, false, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if now.Sub(e.CheckedAt) > entryTTL(e.Record.ReleaseStatus) {
		return e, false, nil
	}
	return e, true, nil
}

// Get retrieves a cached catalog entry regardless of TTL (stale counts can still
// preserve stable attributes like is_adult or related IDs).
func (s *Store) Get(ctx context.Context, cacheKey string) (*Entry, error) {
	if s == nil || s.db == nil || strings.TrimSpace(cacheKey) == "" {
		return nil, nil
	}
	var (
		rec                                                contracts.CatalogRecord
		mediaFamily, synsRaw, relatedRaw, coversRaw        string
		isAdultInt                                         int
		checkedAt                                          time.Time
	)
	err := s.db.QueryRowContext(ctx, `SELECT provider, media_id, media_family, title, english_title, romaji_title, native_title,
		synonyms_json, year, video_format, release_status, total_episodes, total_chapters, total_volumes,
		is_adult, anilist_id, mal_id, related_ids_json, cover_urls_json, checked_at
		FROM catalog_entries WHERE cache_key = ?`, cacheKey).Scan(
		&rec.Provider, &rec.ID, &mediaFamily, &rec.Title, &rec.EnglishTitle, &rec.RomajiTitle, &rec.NativeTitle,
		&synsRaw, &rec.Year, &rec.VideoFormat, &rec.ReleaseStatus, &rec.TotalEpisodes, &rec.TotalChapters, &rec.TotalVolumes,
		&isAdultInt, &rec.AniListID, &rec.MALID, &relatedRaw, &coversRaw, &checkedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("catalogcache: get %q: %w", cacheKey, err)
	}
	rec.MediaType = mediaFamily
	if isAdultInt == 0 {
		v := false
		rec.IsAdult = &v
	} else if isAdultInt == 1 {
		v := true
		rec.IsAdult = &v
	}
	_ = json.Unmarshal([]byte(synsRaw), &rec.Synonyms)
	_ = json.Unmarshal([]byte(coversRaw), &rec.CoverURLs)
	related := map[string]string{}
	_ = json.Unmarshal([]byte(relatedRaw), &related)
	return &Entry{
		CacheKey:   cacheKey,
		Record:     rec,
		RelatedIDs: related,
		CheckedAt:  checkedAt.UTC(),
	}, nil
}

// Upsert stores or refreshes a catalog metadata entry in catalog_cache.db.
func (s *Store) Upsert(ctx context.Context, e Entry) error {
	if s == nil || s.db == nil || strings.TrimSpace(e.CacheKey) == "" {
		return nil
	}
	checkedAt := e.CheckedAt
	if checkedAt.IsZero() {
		checkedAt = time.Now().UTC()
	}
	synsBytes, _ := json.Marshal(e.Record.Synonyms)
	if len(e.Record.Synonyms) == 0 {
		synsBytes = []byte("[]")
	}
	coversBytes, _ := json.Marshal(e.Record.CoverURLs)
	if len(e.Record.CoverURLs) == 0 {
		coversBytes = []byte("[]")
	}
	relBytes, _ := json.Marshal(e.RelatedIDs)
	if len(e.RelatedIDs) == 0 {
		relBytes = []byte("{}")
	}
	isAdultInt := -1
	if e.Record.IsAdult != nil {
		if *e.Record.IsAdult {
			isAdultInt = 1
		} else {
			isAdultInt = 0
		}
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO catalog_entries(
		cache_key, provider, media_id, media_family, title, english_title, romaji_title, native_title,
		synonyms_json, year, video_format, release_status, total_episodes, total_chapters, total_volumes,
		is_adult, anilist_id, mal_id, related_ids_json, cover_urls_json, checked_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(cache_key) DO UPDATE SET
		provider = CASE WHEN excluded.provider <> '' THEN excluded.provider ELSE catalog_entries.provider END,
		media_id = CASE WHEN excluded.media_id <> '' THEN excluded.media_id ELSE catalog_entries.media_id END,
		media_family = CASE WHEN excluded.media_family <> '' THEN excluded.media_family ELSE catalog_entries.media_family END,
		title = CASE WHEN excluded.title <> '' THEN excluded.title ELSE catalog_entries.title END,
		english_title = CASE WHEN excluded.english_title <> '' THEN excluded.english_title ELSE catalog_entries.english_title END,
		romaji_title = CASE WHEN excluded.romaji_title <> '' THEN excluded.romaji_title ELSE catalog_entries.romaji_title END,
		native_title = CASE WHEN excluded.native_title <> '' THEN excluded.native_title ELSE catalog_entries.native_title END,
		synonyms_json = CASE WHEN excluded.synonyms_json <> '[]' THEN excluded.synonyms_json ELSE catalog_entries.synonyms_json END,
		year = CASE WHEN excluded.year > 0 THEN excluded.year ELSE catalog_entries.year END,
		video_format = CASE WHEN excluded.video_format <> '' THEN excluded.video_format ELSE catalog_entries.video_format END,
		release_status = CASE WHEN excluded.release_status <> '' THEN excluded.release_status ELSE catalog_entries.release_status END,
		total_episodes = CASE WHEN excluded.total_episodes > 0 THEN excluded.total_episodes ELSE catalog_entries.total_episodes END,
		total_chapters = CASE WHEN excluded.total_chapters > 0 THEN excluded.total_chapters ELSE catalog_entries.total_chapters END,
		total_volumes = CASE WHEN excluded.total_volumes > 0 THEN excluded.total_volumes ELSE catalog_entries.total_volumes END,
		is_adult = CASE WHEN excluded.is_adult >= 0 THEN excluded.is_adult ELSE catalog_entries.is_adult END,
		anilist_id = CASE WHEN excluded.anilist_id > 0 THEN excluded.anilist_id ELSE catalog_entries.anilist_id END,
		mal_id = CASE WHEN excluded.mal_id > 0 THEN excluded.mal_id ELSE catalog_entries.mal_id END,
		related_ids_json = CASE WHEN excluded.related_ids_json <> '{}' THEN excluded.related_ids_json ELSE catalog_entries.related_ids_json END,
		cover_urls_json = CASE WHEN excluded.cover_urls_json <> '[]' THEN excluded.cover_urls_json ELSE catalog_entries.cover_urls_json END,
		checked_at = excluded.checked_at`,
		e.CacheKey, e.Record.Provider, e.Record.ID, e.Record.MediaType,
		e.Record.Title, e.Record.EnglishTitle, e.Record.RomajiTitle, e.Record.NativeTitle,
		string(synsBytes), e.Record.Year, e.Record.VideoFormat, e.Record.ReleaseStatus,
		e.Record.TotalEpisodes, e.Record.TotalChapters, e.Record.TotalVolumes,
		isAdultInt, e.Record.AniListID, e.Record.MALID, string(relBytes), string(coversBytes), checkedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("catalogcache: upsert %q: %w", e.CacheKey, err)
	}
	return nil
}

// GetPosterImage retrieves a cached poster binary from catalog_cache.db.
func (s *Store) GetPosterImage(ctx context.Context, key string) ([]byte, string, error) {
	if s == nil || s.db == nil {
		return nil, "", nil
	}
	var data []byte
	var contentType string
	var usedAt int64
	err := s.db.QueryRowContext(ctx, `SELECT image_data, content_type, last_used_at FROM poster_images WHERE cache_key = ?`, key).Scan(&data, &contentType, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("catalogcache: get poster image: %w", err)
	}
	if time.Now().Unix()-usedAt > int64(time.Hour.Seconds()) {
		_, _ = s.db.ExecContext(ctx, `UPDATE poster_images SET last_used_at = ? WHERE cache_key = ?`, time.Now().Unix(), key)
	}
	return data, contentType, nil
}

// PutPosterImage persists a poster image into catalog_cache.db.
func (s *Store) PutPosterImage(ctx context.Context, key, contentType string, data []byte) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO poster_images(cache_key, content_type, image_data, last_used_at) VALUES(?,?,?,?)
		ON CONFLICT(cache_key) DO UPDATE SET content_type=excluded.content_type, image_data=excluded.image_data, last_used_at=excluded.last_used_at`,
		key, contentType, data, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("catalogcache: put poster image: %w", err)
	}
	return nil
}

// PrunePosterImages deletes poster images older than before from catalog_cache.db.
func (s *Store) PrunePosterImages(ctx context.Context, before time.Time) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM poster_images WHERE last_used_at < ?`, before.Unix())
	if err != nil {
		return 0, fmt.Errorf("catalogcache: prune poster images: %w", err)
	}
	return res.RowsAffected()
}

// DeletePosterImages clears all poster images from catalog_cache.db.
func (s *Store) DeletePosterImages(ctx context.Context) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM poster_images`)
	if err != nil {
		return 0, fmt.Errorf("catalogcache: delete poster images: %w", err)
	}
	return res.RowsAffected()
}

// MigrateLegacyPosters copies any existing poster_images from dango.db into
// catalog_cache.db once if missing, leaving dango.db untouched on read.
func (s *Store) MigrateLegacyPosters(ctx context.Context, legacyDB *sql.DB) (int, error) {
	if s == nil || s.db == nil || legacyDB == nil {
		return 0, nil
	}
	rows, err := legacyDB.QueryContext(ctx, `SELECT cache_key, content_type, image_data, last_used_at FROM poster_images`)
	if err != nil {
		return 0, nil
	}
	defer rows.Close()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO poster_images(cache_key, content_type, image_data, last_used_at) VALUES(?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	copied := 0
	for rows.Next() {
		var key, ct string
		var data []byte
		var usedAt int64
		if err := rows.Scan(&key, &ct, &data, &usedAt); err != nil {
			return copied, err
		}
		if res, err := stmt.ExecContext(ctx, key, ct, data, usedAt); err == nil {
			if aff, _ := res.RowsAffected(); aff > 0 {
				copied++
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return copied, err
	}
	return copied, nil
}

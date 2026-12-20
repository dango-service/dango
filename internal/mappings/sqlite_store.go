package mappings

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

const (
	mappingsSQLiteSchemaVersion = "v2"
	mappingsLRUCapacity         = 512
	unqualifiedSeasonSentinel   = -999
)

const mappingsSchemaSQL = `
CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS mapping_entries (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	title TEXT NOT NULL DEFAULT '',
	entry_type TEXT NOT NULL DEFAULT '',
	family TEXT NOT NULL DEFAULT '',
	anilist_id INTEGER NOT NULL DEFAULT 0,
	mal_id INTEGER NOT NULL DEFAULT 0,
	anidb_id TEXT NOT NULL DEFAULT '',
	imdb_id TEXT NOT NULL DEFAULT '',
	tvdb_id TEXT NOT NULL DEFAULT '',
	tmdb_id TEXT NOT NULL DEFAULT '',
	season INTEGER NOT NULL DEFAULT -1,
	volumes_json TEXT NOT NULL DEFAULT '',
	synonyms_json TEXT NOT NULL DEFAULT '',
	targets_json TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS ext_index (
	provider TEXT NOT NULL,
	ext_id TEXT NOT NULL,
	season INTEGER NOT NULL,
	entry_id INTEGER NOT NULL,
	PRIMARY KEY (provider, ext_id, season)
);
CREATE TABLE IF NOT EXISTS has_seasons (
	provider TEXT NOT NULL,
	ext_id TEXT NOT NULL,
	PRIMARY KEY (provider, ext_id)
);
CREATE TABLE IF NOT EXISTS mal_index (
	mal_id INTEGER NOT NULL,
	family TEXT NOT NULL,
	entry_id INTEGER NOT NULL,
	PRIMARY KEY (mal_id, family)
);
CREATE TABLE IF NOT EXISTS anilist_index (
	anilist_id INTEGER NOT NULL,
	family TEXT NOT NULL,
	entry_id INTEGER NOT NULL,
	PRIMARY KEY (anilist_id, family)
);
CREATE TABLE IF NOT EXISTS title_index (
	clean_title TEXT NOT NULL,
	family TEXT NOT NULL,
	entry_id INTEGER NOT NULL,
	PRIMARY KEY (clean_title, family)
);
`

type entryCache struct {
	mu      sync.Mutex
	entries map[int64]*Entry
	order   []int64
}

func newEntryCache() *entryCache {
	return &entryCache{
		entries: make(map[int64]*Entry, mappingsLRUCapacity),
		order:   make([]int64, 0, mappingsLRUCapacity),
	}
}

func (c *entryCache) get(id int64) *Entry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[id]
}

func (c *entryCache) put(id int64, entry *Entry) {
	if c == nil || entry == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[id]; exists {
		c.entries[id] = entry
		return
	}
	if len(c.order) >= mappingsLRUCapacity {
		evict := c.order[0]
		copy(c.order, c.order[1:])
		c.order = c.order[:len(c.order)-1]
		delete(c.entries, evict)
	}
	c.entries[id] = entry
	c.order = append(c.order, id)
}

func (c *entryCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = make(map[int64]*Entry, mappingsLRUCapacity)
	c.order = c.order[:0]
	c.mu.Unlock()
}

type datasetCandidate struct {
	path        string
	defaultType string
}

func computeCandidatesFingerprint(candidates []datasetCandidate) (string, int, error) {
	h := sha256.New()
	present := 0
	for _, c := range candidates {
		f, err := os.Open(c.path)
		if err != nil {
			continue
		}
		present++
		_, _ = fmt.Fprintf(h, "%s|%s|", filepath.Base(c.path), c.defaultType)
		if _, err := io.Copy(h, io.LimitReader(f, MaxDatasetBytes+1)); err != nil {
			_ = f.Close()
			return "", 0, err
		}
		_ = f.Close()
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), present, nil
}

func (s *Service) sqlitePath() string {
	return filepath.Join(s.dataDir, "mappings", "mappings.db")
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

func openMappingsDB(path string, readOnly bool) (*sql.DB, error) {
	pragmas := []string{"busy_timeout(5000)", "temp_store(MEMORY)", "cache_size(-4000)"}
	if readOnly {
		pragmas = append([]string{"query_only(1)"}, pragmas...)
	}
	db, err := sql.Open("sqlite", sqliteDSN(path, pragmas...))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// Always keep zero idle connections so Windows test TempDir cleanup never
	// fails on open SQLite handles when callers do not invoke Close().
	db.SetMaxIdleConns(0)
	db.SetConnMaxLifetime(0)
	return db, nil
}

func readSQLiteMeta(dbPath, expectedHash string) (int64, bool) {
	if _, err := os.Stat(dbPath); err != nil {
		return 0, false
	}
	db, err := openMappingsDB(dbPath, true)
	if err != nil {
		return 0, false
	}
	defer db.Close()

	var ver, sha, countStr string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&ver); err != nil || ver != mappingsSQLiteSchemaVersion {
		return 0, false
	}
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='source_sha256'`).Scan(&sha); err != nil || sha != expectedHash {
		return 0, false
	}
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='entry_count'`).Scan(&countStr); err != nil {
		return 0, false
	}
	var count int64
	if _, err := fmt.Sscan(countStr, &count); err != nil || count <= 0 {
		return 0, false
	}
	return count, true
}

type sqliteMappingBuilder struct {
	tx           *sql.Tx
	insertEntry  *sql.Stmt
	upsertExt    *sql.Stmt
	insertExt    *sql.Stmt
	insertSeason *sql.Stmt
	upsertMAL    *sql.Stmt
	insertMAL    *sql.Stmt
	upsertAni    *sql.Stmt
	insertAni    *sql.Stmt
	insertTitle  *sql.Stmt

	rootExt    map[string]bool
	seenExtKey map[string]int
	seenMAL    map[int]bool
	seenAni    map[int]bool
	seenTitle  map[string]bool
	count      int64
}

func newSQLiteMappingBuilder(tx *sql.Tx) (*sqliteMappingBuilder, error) {
	b := &sqliteMappingBuilder{
		tx:         tx,
		rootExt:    make(map[string]bool),
		seenExtKey: make(map[string]int),
		seenMAL:    make(map[int]bool),
		seenAni:    make(map[int]bool),
		seenTitle:  make(map[string]bool),
	}
	var err error
	if b.insertEntry, err = tx.Prepare(`INSERT INTO mapping_entries(title,entry_type,family,anilist_id,mal_id,anidb_id,imdb_id,tvdb_id,tmdb_id,season,volumes_json,synonyms_json,targets_json) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`); err != nil {
		return nil, err
	}
	if b.upsertExt, err = tx.Prepare(`INSERT INTO ext_index(provider,ext_id,season,entry_id) VALUES(?,?,?,?) ON CONFLICT(provider,ext_id,season) DO UPDATE SET entry_id=excluded.entry_id`); err != nil {
		return nil, err
	}
	if b.insertExt, err = tx.Prepare(`INSERT OR IGNORE INTO ext_index(provider,ext_id,season,entry_id) VALUES(?,?,?,?)`); err != nil {
		return nil, err
	}
	if b.insertSeason, err = tx.Prepare(`INSERT OR IGNORE INTO has_seasons(provider,ext_id) VALUES(?,?)`); err != nil {
		return nil, err
	}
	if b.upsertMAL, err = tx.Prepare(`INSERT INTO mal_index(mal_id,family,entry_id) VALUES(?,?,?) ON CONFLICT(mal_id,family) DO UPDATE SET entry_id=excluded.entry_id`); err != nil {
		return nil, err
	}
	if b.insertMAL, err = tx.Prepare(`INSERT OR IGNORE INTO mal_index(mal_id,family,entry_id) VALUES(?,?,?)`); err != nil {
		return nil, err
	}
	if b.upsertAni, err = tx.Prepare(`INSERT INTO anilist_index(anilist_id,family,entry_id) VALUES(?,?,?) ON CONFLICT(anilist_id,family) DO UPDATE SET entry_id=excluded.entry_id`); err != nil {
		return nil, err
	}
	if b.insertAni, err = tx.Prepare(`INSERT OR IGNORE INTO anilist_index(anilist_id,family,entry_id) VALUES(?,?,?)`); err != nil {
		return nil, err
	}
	if b.insertTitle, err = tx.Prepare(`INSERT OR IGNORE INTO title_index(clean_title,family,entry_id) VALUES(?,?,?)`); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *sqliteMappingBuilder) close() {
	for _, st := range []*sql.Stmt{b.insertEntry, b.upsertExt, b.insertExt, b.insertSeason, b.upsertMAL, b.insertMAL, b.upsertAni, b.insertAni, b.insertTitle} {
		if st != nil {
			_ = st.Close()
		}
	}
}

func (b *sqliteMappingBuilder) addSimpleEntry(entry *Entry) error {
	family := MediaFamily(entry.Type)
	id, err := b.insertEntryRow(entry, family)
	if err != nil {
		return err
	}
	if entry.TVDBID != "" {
		if err := b.indexExtSimple("tvdb", entry.TVDBID, id); err != nil {
			return err
		}
	}
	if entry.TMDBID != "" {
		if err := b.indexExtSimple("tmdb", entry.TMDBID, id); err != nil {
			return err
		}
	}
	if entry.AniDBID != "" {
		if _, err := b.upsertExt.Exec("anidb", entry.AniDBID, unqualifiedSeasonSentinel, id); err != nil {
			return err
		}
	}
	if entry.IMDbID != "" {
		if _, err := b.upsertExt.Exec("imdb", entry.IMDbID, unqualifiedSeasonSentinel, id); err != nil {
			return err
		}
	}
	if entry.MALID > 0 {
		if _, err := b.upsertMAL.Exec(entry.MALID, "", id); err != nil {
			return err
		}
		b.seenMAL[entry.MALID] = true
		if family != "" {
			if _, err := b.upsertMAL.Exec(entry.MALID, family, id); err != nil {
				return err
			}
		}
	}
	if entry.AniListID > 0 {
		if _, err := b.upsertAni.Exec(entry.AniListID, "", id); err != nil {
			return err
		}
		b.seenAni[entry.AniListID] = true
		if family != "" {
			if _, err := b.upsertAni.Exec(entry.AniListID, family, id); err != nil {
				return err
			}
		}
	}
	return b.indexTitles(entry, family, id)
}

func (b *sqliteMappingBuilder) addClusterEntry(entry *Entry, rootProvider, rootID string, rootSeason int, childDescs []string) error {
	family := MediaFamily(entry.Type)
	id, err := b.insertEntryRow(entry, family)
	if err != nil {
		return err
	}
	if err := b.indexDescriptor(rootProvider, rootID, rootSeason, true, id); err != nil {
		return err
	}
	for _, childDesc := range childDescs {
		prov, cid, season := parseSourceDescriptor(childDesc)
		if err := b.indexDescriptor(prov, cid, season, false, id); err != nil {
			return err
		}
	}
	if entry.MALID > 0 {
		if !b.seenMAL[entry.MALID] {
			if _, err := b.insertMAL.Exec(entry.MALID, "", id); err != nil {
				return err
			}
			b.seenMAL[entry.MALID] = true
		}
		if family != "" {
			if _, err := b.upsertMAL.Exec(entry.MALID, family, id); err != nil {
				return err
			}
		}
	}
	if entry.AniListID > 0 {
		if !b.seenAni[entry.AniListID] {
			if _, err := b.insertAni.Exec(entry.AniListID, "", id); err != nil {
				return err
			}
			b.seenAni[entry.AniListID] = true
		}
		if family != "" {
			if _, err := b.upsertAni.Exec(entry.AniListID, family, id); err != nil {
				return err
			}
		}
	}
	return b.indexTitles(entry, family, id)
}

func (b *sqliteMappingBuilder) insertEntryRow(entry *Entry, family string) (int64, error) {
	var volJSON, synJSON, tgtJSON string
	if len(entry.Volumes) > 0 {
		if raw, err := json.Marshal(entry.Volumes); err == nil {
			volJSON = string(raw)
		}
	}
	if len(entry.Synonyms) > 0 {
		if raw, err := json.Marshal(entry.Synonyms); err == nil {
			synJSON = string(raw)
		}
	}
	if len(entry.Targets) > 0 {
		if raw, err := json.Marshal(entry.Targets); err == nil {
			tgtJSON = string(raw)
		}
	}
	res, err := b.insertEntry.Exec(
		entry.Title, entry.Type, family,
		entry.AniListID, entry.MALID, entry.AniDBID, entry.IMDbID, entry.TVDBID, entry.TMDBID,
		entry.Season, volJSON, synJSON, tgtJSON,
	)
	if err != nil {
		return 0, err
	}
	b.count++
	return res.LastInsertId()
}

func (b *sqliteMappingBuilder) indexExtSimple(provider, extID string, entryID int64) error {
	cleanID := strings.TrimSpace(extID)
	if cleanID == "" {
		return nil
	}
	baseKey := provider + "|" + cleanID
	if b.seenExtKey[baseKey] == 0 {
		if _, err := b.insertExt.Exec(provider, cleanID, unqualifiedSeasonSentinel, entryID); err != nil {
			return err
		}
		b.seenExtKey[baseKey] = 1
	}
	return nil
}

func (b *sqliteMappingBuilder) indexDescriptor(provider, rawID string, season int, isRoot bool, entryID int64) error {
	cleanID := strings.TrimSpace(rawID)
	if cleanID == "" {
		return nil
	}
	switch provider {
	case "tvdb_show", "tvdb_movie", "tvdb":
		return b.indexSeasoned("tvdb", cleanID, season, isRoot, entryID, true)
	case "tmdb_show", "tmdb_movie", "tmdb":
		return b.indexSeasoned("tmdb", cleanID, season, isRoot, entryID, true)
	case "anidb":
		return b.indexAniDB(cleanID, season, isRoot, entryID)
	case "imdb", "imdb_movie", "imdb_show":
		rootKey := "imdb|" + cleanID
		if isRoot {
			b.rootExt[rootKey] = true
			_, err := b.upsertExt.Exec("imdb", cleanID, unqualifiedSeasonSentinel, entryID)
			return err
		}
		if !b.rootExt[rootKey] {
			_, err := b.insertExt.Exec("imdb", cleanID, unqualifiedSeasonSentinel, entryID)
			return err
		}
	}
	return nil
}

func (b *sqliteMappingBuilder) indexSeasoned(provider, cleanID string, season int, isRoot bool, entryID int64, trackSeasons bool) error {
	if season >= 0 {
		if trackSeasons {
			if _, err := b.insertSeason.Exec(provider, cleanID); err != nil {
				return err
			}
		}
		sKey := fmt.Sprintf("%s|%s|s%d", provider, cleanID, season)
		if isRoot {
			b.rootExt[sKey] = true
			if _, err := b.upsertExt.Exec(provider, cleanID, season, entryID); err != nil {
				return err
			}
		} else if !b.rootExt[sKey] && b.seenExtKey[sKey] == 0 {
			if _, err := b.insertExt.Exec(provider, cleanID, season, entryID); err != nil {
				return err
			}
			b.seenExtKey[sKey] = 1
		}
	}
	baseKey := provider + "|" + cleanID
	if isRoot && (season == 1 || season < 0) {
		b.rootExt[baseKey] = true
		b.seenExtKey[baseKey] = 1
		_, err := b.upsertExt.Exec(provider, cleanID, unqualifiedSeasonSentinel, entryID)
		return err
	}
	if b.seenExtKey[baseKey] == 0 || (season == 1 && !b.rootExt[baseKey]) {
		b.seenExtKey[baseKey] = 1
		_, err := b.upsertExt.Exec(provider, cleanID, unqualifiedSeasonSentinel, entryID)
		return err
	}
	return nil
}

func (b *sqliteMappingBuilder) indexAniDB(cleanID string, season int, isRoot bool, entryID int64) error {
	if season >= 0 {
		sKey := fmt.Sprintf("anidb|%s|s%d", cleanID, season)
		if isRoot {
			b.rootExt[sKey] = true
			if _, err := b.upsertExt.Exec("anidb", cleanID, season, entryID); err != nil {
				return err
			}
		} else if !b.rootExt[sKey] && b.seenExtKey[sKey] == 0 {
			if _, err := b.insertExt.Exec("anidb", cleanID, season, entryID); err != nil {
				return err
			}
			b.seenExtKey[sKey] = 1
		}
	}
	baseKey := "anidb|" + cleanID
	if isRoot && season == 1 {
		b.rootExt[baseKey] = true
		b.seenExtKey[baseKey] = 1
		_, err := b.upsertExt.Exec("anidb", cleanID, unqualifiedSeasonSentinel, entryID)
		return err
	}
	if b.seenExtKey[baseKey] == 0 || (season == 1 && !b.rootExt[baseKey]) {
		b.seenExtKey[baseKey] = 1
		_, err := b.upsertExt.Exec("anidb", cleanID, unqualifiedSeasonSentinel, entryID)
		return err
	}
	return nil
}

func (b *sqliteMappingBuilder) indexTitles(entry *Entry, family string, entryID int64) error {
	addTitle := func(raw string) error {
		clean := strings.ToLower(strings.TrimSpace(raw))
		if clean == "" {
			return nil
		}
		gKey := "|" + clean
		if !b.seenTitle[gKey] {
			if _, err := b.insertTitle.Exec(clean, "", entryID); err != nil {
				return err
			}
			b.seenTitle[gKey] = true
		}
		if family != "" {
			fKey := family + "|" + clean
			if !b.seenTitle[fKey] {
				if _, err := b.insertTitle.Exec(clean, family, entryID); err != nil {
					return err
				}
				b.seenTitle[fKey] = true
			}
		}
		return nil
	}
	if err := addTitle(entry.Title); err != nil {
		return err
	}
	for _, syn := range entry.Synonyms {
		if err := addTitle(syn); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) buildSQLiteIndex(candidates []datasetCandidate, fingerprint string) (int64, error) {
	dbPath := s.sqlitePath()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return 0, err
	}
	tmpPath := dbPath + ".tmp"
	_ = os.Remove(tmpPath)

	db, err := sql.Open("sqlite", tmpPath)
	if err != nil {
		return 0, err
	}
	cleanup := func() {
		_ = db.Close()
		_ = os.Remove(tmpPath)
	}
	for _, pragma := range []string{"PRAGMA journal_mode = OFF;", "PRAGMA synchronous = OFF;", "PRAGMA temp_store = MEMORY;"} {
		if _, err := db.Exec(pragma); err != nil {
			cleanup()
			return 0, err
		}
	}
	if _, err := db.Exec(mappingsSchemaSQL); err != nil {
		cleanup()
		return 0, err
	}
	tx, err := db.Begin()
	if err != nil {
		cleanup()
		return 0, err
	}
	builder, err := newSQLiteMappingBuilder(tx)
	if err != nil {
		_ = tx.Rollback()
		cleanup()
		return 0, err
	}

	for _, c := range candidates {
		f, err := os.Open(c.path)
		if err != nil {
			continue
		}
		_ = s.streamParseIntoBuilder(io.LimitReader(f, MaxDatasetBytes), c.defaultType, builder)
		_ = f.Close()
	}

	builder.close()
	for _, kv := range [][2]string{
		{"schema_version", mappingsSQLiteSchemaVersion},
		{"source_sha256", fingerprint},
		{"entry_count", fmt.Sprintf("%d", builder.count)},
	} {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(key,value) VALUES(?,?)`, kv[0], kv[1]); err != nil {
			_ = tx.Rollback()
			cleanup()
			return 0, err
		}
	}
	count := builder.count
	if err := tx.Commit(); err != nil {
		cleanup()
		return 0, err
	}
	_ = db.Close()

	// Release any previous handle before replacing mappings.db on Windows.
	s.mu.Lock()
	if s.db != nil {
		_ = s.db.Close()
		s.db = nil
	}
	_ = os.Remove(dbPath)
	renameErr := os.Rename(tmpPath, dbPath)
	s.mu.Unlock()
	if renameErr != nil {
		_ = os.Remove(tmpPath)
		return 0, renameErr
	}
	if count > 10000 {
		runtime.GC()
	}
	return count, nil
}

func (s *Service) lookupEntryByID(db *sql.DB, entryID int64) *Entry {
	if db == nil || entryID <= 0 {
		return nil
	}
	if cached := s.cache.get(entryID); cached != nil {
		return cached
	}
	var (
		e                         Entry
		family                    string
		volJSON, synJSON, tgtJSON string
	)
	err := db.QueryRow(`SELECT title,entry_type,family,anilist_id,mal_id,anidb_id,imdb_id,tvdb_id,tmdb_id,season,volumes_json,synonyms_json,targets_json FROM mapping_entries WHERE id=?`, entryID).
		Scan(&e.Title, &e.Type, &family, &e.AniListID, &e.MALID, &e.AniDBID, &e.IMDbID, &e.TVDBID, &e.TMDBID, &e.Season, &volJSON, &synJSON, &tgtJSON)
	if err != nil {
		return nil
	}
	_ = family
	if volJSON != "" {
		_ = json.Unmarshal([]byte(volJSON), &e.Volumes)
	}
	if synJSON != "" {
		_ = json.Unmarshal([]byte(synJSON), &e.Synonyms)
	}
	if tgtJSON != "" {
		_ = json.Unmarshal([]byte(tgtJSON), &e.Targets)
	}
	s.cache.put(entryID, &e)
	return &e
}

func (s *Service) lookupExtSQL(provider, id string, season ...int) *Entry {
	s.mu.RLock()
	db := s.db
	s.mu.RUnlock()
	if db == nil {
		return nil
	}
	var entryID int64
	if len(season) > 0 {
		if strings.EqualFold(provider, "anidb") {
			sNum := season[0]
			if sNum > 0 {
				sNum = 1
			}
			err := db.QueryRow(`SELECT entry_id FROM ext_index WHERE provider='anidb' AND ext_id=? AND season=?`, id, sNum).Scan(&entryID)
			if err == nil {
				return s.lookupEntryByID(db, entryID)
			}
			if sNum == 0 {
				var dummy int64
				if db.QueryRow(`SELECT 1 FROM ext_index WHERE provider='anidb' AND ext_id=? AND season=1 LIMIT 1`, id).Scan(&dummy) == nil {
					return nil
				}
			}
			err = db.QueryRow(`SELECT entry_id FROM ext_index WHERE provider='anidb' AND ext_id=? AND season=?`, id, unqualifiedSeasonSentinel).Scan(&entryID)
			if err == nil {
				return s.lookupEntryByID(db, entryID)
			}
			return nil
		}
		err := db.QueryRow(`SELECT entry_id FROM ext_index WHERE provider=? AND ext_id=? AND season=?`, strings.ToLower(provider), id, season[0]).Scan(&entryID)
		if err == nil {
			return s.lookupEntryByID(db, entryID)
		}
		var has int
		if db.QueryRow(`SELECT 1 FROM has_seasons WHERE provider=? AND ext_id=?`, strings.ToLower(provider), id).Scan(&has) == nil {
			return nil
		}
	}
	err := db.QueryRow(`SELECT entry_id FROM ext_index WHERE provider=? AND ext_id=? AND season=?`, strings.ToLower(provider), id, unqualifiedSeasonSentinel).Scan(&entryID)
	if err == nil {
		return s.lookupEntryByID(db, entryID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return nil
}

func (s *Service) lookupMALSQL(malID int, family string) *Entry {
	s.mu.RLock()
	db := s.db
	s.mu.RUnlock()
	if db == nil {
		return nil
	}
	var entryID int64
	if err := db.QueryRow(`SELECT entry_id FROM mal_index WHERE mal_id=? AND family=?`, malID, family).Scan(&entryID); err == nil {
		return s.lookupEntryByID(db, entryID)
	}
	return nil
}

func (s *Service) lookupAniListSQL(aniID int, family string) *Entry {
	s.mu.RLock()
	db := s.db
	s.mu.RUnlock()
	if db == nil {
		return nil
	}
	var entryID int64
	if err := db.QueryRow(`SELECT entry_id FROM anilist_index WHERE anilist_id=? AND family=?`, aniID, family).Scan(&entryID); err == nil {
		return s.lookupEntryByID(db, entryID)
	}
	return nil
}

func (s *Service) lookupTitleSQL(cleanTitle, family string) *Entry {
	s.mu.RLock()
	db := s.db
	s.mu.RUnlock()
	if db == nil {
		return nil
	}
	var entryID int64
	if err := db.QueryRow(`SELECT entry_id FROM title_index WHERE clean_title=? AND family=?`, cleanTitle, family).Scan(&entryID); err == nil {
		return s.lookupEntryByID(db, entryID)
	}
	return nil
}

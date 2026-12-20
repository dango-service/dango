package mappings

import (
	"path/filepath"
	"testing"
)

func TestOpenMappingsDBRetainsDSNPragmasAcrossIdleEviction(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mappings.db")
	wdb, err := openMappingsDB(dbPath, false)
	if err != nil {
		t.Fatalf("open rw mappings db: %v", err)
	}
	if _, err := wdb.Exec(`CREATE TABLE t(x INT); INSERT INTO t VALUES(1);`); err != nil {
		_ = wdb.Close()
		t.Fatalf("seed mappings db: %v", err)
	}
	_ = wdb.Close()

	rdb, err := openMappingsDB(dbPath, true)
	if err != nil {
		t.Fatalf("open ro mappings db: %v", err)
	}
	defer rdb.Close()

	var queryOnly, cacheSize, busyTimeout int
	if err := rdb.QueryRow(`PRAGMA query_only;`).Scan(&queryOnly); err != nil {
		t.Fatalf("PRAGMA query_only: %v", err)
	}
	if err := rdb.QueryRow(`PRAGMA cache_size;`).Scan(&cacheSize); err != nil {
		t.Fatalf("PRAGMA cache_size: %v", err)
	}
	if err := rdb.QueryRow(`PRAGMA busy_timeout;`).Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if queryOnly != 1 || cacheSize != -4000 || busyTimeout != 5000 {
		t.Fatalf("unexpected RO pragmas under SetMaxIdleConns(0): query_only=%d cache_size=%d busy_timeout=%d",
			queryOnly, cacheSize, busyTimeout)
	}
}

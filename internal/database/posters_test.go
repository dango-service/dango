package database

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestPosterImagePersistsAcrossRestartAndExpires(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dango.db")
	ctx := context.Background()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	image := []byte{0xff, 0xd8, 0xff, 0xd9}
	if err := db.PutPosterImage(ctx, "cover", "image/jpeg", image); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, contentType, err := db.GetPosterImage(ctx, "cover")
	if err != nil || contentType != "image/jpeg" || !bytes.Equal(got, image) {
		t.Fatalf("poster lost across restart: mime=%q bytes=%v error=%v", contentType, got, err)
	}
	removed, err := db.PrunePosterImages(ctx, time.Now().Add(-time.Hour))
	if err != nil || removed != 0 {
		t.Fatalf("fresh poster was removed: count=%d error=%v", removed, err)
	}
	if _, err := db.SQLDB().ExecContext(ctx, `UPDATE poster_images SET last_used_at = ? WHERE cache_key = ?`, time.Now().Add(-48*time.Hour).Unix(), "cover"); err != nil {
		t.Fatal(err)
	}
	removed, err = db.PrunePosterImages(ctx, time.Now().Add(-24*time.Hour))
	if err != nil || removed != 1 {
		t.Fatalf("expired poster was retained: count=%d error=%v", removed, err)
	}
}

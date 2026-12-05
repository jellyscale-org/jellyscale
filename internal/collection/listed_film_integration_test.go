//go:build integration

package collection

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// shortFilm is a second of H.264 that ffmpeg makes.
func shortFilm(t *testing.T) []byte {
	t.Helper()
	file := filepath.Join(t.TempDir(), "film.mkv")
	out, err := testenv.Command(t, "ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=10:duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", file).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// listedFilm is one title with a copy at each key, all holding body, as a scan
// leaves them: present and unchecked. The reader is one worker's, which a test
// drives a step at a time.
func listedFilm(t *testing.T, pool *pgxpool.Pool, body []byte, keys ...string) (reader *Reader, copyIDs []string) {
	t.Helper()
	folder := t.TempDir()
	files := store.NewPosix(folder)
	item := uuid.NewString()
	run(t, pool, "INSERT INTO items (id, kind) VALUES ($1, 'film')", item)
	for _, key := range keys {
		if err := os.WriteFile(filepath.Join(folder, key), body, 0o644); err != nil {
			t.Fatal(err)
		}
		object, err := files.Stat(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		identity, err := contentIdentity(context.Background(), files, video{Key: object.Key, Size: object.Size, Token: object.ETag})
		if err != nil {
			t.Fatal(err)
		}
		copyID := uuid.NewString()
		run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state)
			VALUES ($1, $2, 'films', $3, $4, $4, $5, $6, '', 'present')`, copyID, item, key, object.ETag, object.Size, identity)
		copyIDs = append(copyIDs, copyID)
	}
	return &Reader{Pool: pool, Worker: "w", Locations: []Location{{Name: "films", Files: files}},
		Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}, copyIDs
}

// takeEverythingDue has the reader take what is due, as its polling would, until
// nothing is, and returns how many pieces of work it did.
func takeEverythingDue(t *testing.T, reader *Reader) (done int) {
	t.Helper()
	general, _ := reader.takes()
	for range 20 {
		worked, err := reader.next(context.Background(), general)
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			return done
		}
		done++
	}
	t.Fatal("the reader never ran out of work")
	return done
}

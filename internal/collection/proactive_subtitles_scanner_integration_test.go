//go:build integration

package collection_test

import (
	"context"
	"testing"

	"jellyscale/internal/collection"
)

// A real Scanner + Reader film replacement updates media_sources.object_etag
// during the scan before Reader runs finishCheck; because side_files stores
// prepared_etag alongside prepared_token, the beside text subtitle is still
// invalidated and re-prepared for the replacement film version.
func TestRealScannerAndReaderReenqueuesBesideOnFilmReplacement(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	key := "Signal (2024).mkv"
	srtKey := "Signal (2024).eng.srt"
	deploy.put("films", key, smallFilm(t, ".mkv", "red"))
	deploy.put("films", srtKey, []byte("1\n00:00:00,000 --> 00:00:01,000\nSynthetic cue\n"))
	worker := deploy.startOn()
	deploy.awaitRead("films", key)
	_, firstETag := deploy.tokens(key)

	deploy.awaitNumber("side file checked", 1,
		`SELECT count(*) FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
		 WHERE m.store_key = $1 AND s.key = $2 AND s.checked_token IS NOT NULL AND cardinality(s.numbers) > 0`,
		key, srtKey)
	deploy.awaitNumber("side file prepared for first film", 1,
		`SELECT count(*) FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
		 WHERE m.store_key = $1 AND s.key = $2 AND s.prepared_token = s.checked_token AND s.prepared_etag = $3`,
		key, srtKey, firstETag)
	deploy.exec(`DELETE FROM subtitle_jobs WHERE source_id IN (SELECT id::text FROM media_sources WHERE store_key = $1)`, key)

	// Replace the film via a real scan + reader cycle.
	deploy.put("films", key, smallFilm(t, ".mkv", "blue"))
	deploy.scan(worker)
	deploy.awaitCheckedAnew("films", key, firstETag)
	_, secondETag := deploy.tokens(key)
	if secondETag == firstETag {
		t.Fatalf("expected new ETag after film replacement, still %s", secondETag)
	}

	deploy.awaitNumber("side file re-prepared for replacement film", 1,
		`SELECT count(*) FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
		 WHERE m.store_key = $1 AND s.key = $2 AND s.prepared_token = s.checked_token AND s.prepared_etag = $3`,
		key, srtKey, secondETag)
}

// An already-inspected film receiving a new and then modified beside-text .srt
// file through a full scheduled scan enqueues and prepares proactive jobs in
// both cases via beside_scan.go.
func TestScheduledScanEnqueuesNewAndModifiedBesideSRT(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	key := "Drift (2024).mkv"
	srtKey := "Drift (2024).eng.srt"
	deploy.put("films", key, smallFilm(t, ".mkv", "green"))
	worker := deploy.startOn()
	deploy.awaitRead("films", key)
	_, etag := deploy.tokens(key)
	pool := deploy.pool("", "")

	// New .srt discovered by scheduled/full scan.
	deploy.put("films", srtKey, []byte("1\n00:00:00,000 --> 00:00:01,000\nFirst version\n"))
	deploy.scan(worker)
	deploy.awaitNumber("new beside srt prepared via scan", 1,
		`SELECT count(*) FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
		 WHERE m.store_key = $1 AND s.key = $2 AND s.prepared_token = s.checked_token AND s.prepared_etag = $3`,
		key, srtKey, etag)
	var firstTok string
	if err := pool.QueryRow(context.Background(), `SELECT checked_token FROM side_files WHERE key = $1`, srtKey).Scan(&firstTok); err != nil {
		t.Fatal(err)
	}

	// Modified .srt discovered by scheduled/full scan.
	deploy.put("films", srtKey, []byte("1\n00:00:00,000 --> 00:00:01,500\nSecond version updated\n"))
	deploy.scan(worker)
	deploy.awaitNumber("modified beside srt checked via scan", 1,
		`SELECT count(*) FROM side_files WHERE key = $1 AND checked_token <> $2`,
		srtKey, firstTok)
	deploy.awaitNumber("modified beside srt re-prepared via scan", 1,
		`SELECT count(*) FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
		 WHERE m.store_key = $1 AND s.key = $2 AND s.prepared_token = s.checked_token AND s.prepared_token <> $3 AND s.prepared_etag = $4`,
		key, srtKey, firstTok, etag)
}

// An already-inspected film receiving a new and then modified beside-text .srt
// file through targeted filesystem discovery enqueues and prepares proactive
// jobs in both cases via targeted.go.
func TestTargetedDiscoveryEnqueuesNewAndModifiedBesideSRT(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	key := "FolderA/Harbor (2024).mkv"
	srtKey := "FolderA/Harbor (2024).eng.srt"
	deploy.put("films", key, smallFilm(t, ".mkv", "yellow"))
	deploy.startOn()
	deploy.awaitRead("films", key)
	_, etag := deploy.tokens(key)
	pool := deploy.pool("", "")
	ctx := context.Background()

	addHint := func() {
		t.Helper()
		if err := collection.AddHint(ctx, pool, collection.Hint{
			Location: "films",
			Folder:   "FolderA",
			Kind:     collection.HintFolder,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// New .srt discovered via targeted folder hint (no full scan).
	deploy.put("films", srtKey, []byte("1\n00:00:00,000 --> 00:00:01,000\nTargeted v1\n"))
	addHint()
	deploy.awaitNumber("new beside srt prepared via targeted hint", 1,
		`SELECT count(*) FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
		 WHERE m.store_key = $1 AND s.key = $2 AND s.prepared_token = s.checked_token AND s.prepared_etag = $3`,
		key, srtKey, etag)
	var firstTok string
	if err := pool.QueryRow(ctx, `SELECT checked_token FROM side_files WHERE key = $1`, srtKey).Scan(&firstTok); err != nil {
		t.Fatal(err)
	}

	// Modified .srt discovered via targeted folder hint (no full scan).
	deploy.put("films", srtKey, []byte("1\n00:00:00,000 --> 00:00:02,000\nTargeted v2 modified\n"))
	addHint()
	deploy.awaitNumber("modified beside srt checked via targeted hint", 1,
		`SELECT count(*) FROM side_files WHERE key = $1 AND checked_token <> $2`,
		srtKey, firstTok)
	deploy.awaitNumber("modified beside srt re-prepared via targeted hint", 1,
		`SELECT count(*) FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
		 WHERE m.store_key = $1 AND s.key = $2 AND s.prepared_token = s.checked_token AND s.prepared_token <> $3 AND s.prepared_etag = $4`,
		key, srtKey, firstTok, etag)
}

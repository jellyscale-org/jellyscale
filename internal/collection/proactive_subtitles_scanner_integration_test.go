//go:build integration

package collection_test

import "testing"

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

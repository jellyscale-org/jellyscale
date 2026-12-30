//go:build integration

package collection_test

import (
	"context"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
)

func TestInspectionPersistsTimingFactsAndHandlesUnchangedChangedAndLegacyRows(t *testing.T) {
	setting, runs := countingFFprobe(t)
	deploy := newRig(t)
	deploy.disk("films")

	const key = "Timing (2001).mkv"
	firstBody := madeFilm(t, ".mkv", slices.Concat(
		[]string{"-f", "lavfi", "-i", "color=c=blue:size=320x180:rate=24:duration=2"},
		tone("2"),
		[]string{"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"},
	)...)
	deploy.put("films", key, firstBody)
	process := deploy.startOn(setting)

	first := deploy.awaitRead("films", key)
	firstFacts := first.tracks(t)
	if firstFacts.StartTicks == nil {
		t.Fatalf("expected persisted reading startTicks, got %s", first.TracksJSON)
	}
	if firstFacts.Picture == nil || firstFacts.Picture.RFrameRate != "24/1" || firstFacts.Picture.StartTicks == nil {
		t.Fatalf("expected persisted picture rFrameRate and startTicks, got %+v", firstFacts.Picture)
	}
	audio := firstFacts.ofType("audio")
	if len(audio) != 1 || audio[0].StartTicks == nil || audio[0].SampleRate != 48000 {
		t.Fatalf("expected persisted audio startTicks and sampleRate, got %+v", audio)
	}

	// Verify library.Sources.Source exposes the persisted timing facts for workers.
	ctx := context.Background()
	pool := deploy.pool(deploy.db.User, deploy.db.Password)
	defer pool.Close()
	sources := &library.Sources{Pool: pool, Made: "made"}
	itemID, sourceID := firstItemAndSourceID(t, deploy, key)
	src, found, err := sources.Source(ctx, itemID, sourceID)
	if err != nil || !found {
		t.Fatalf("Sources.Source: found=%v err=%v", found, err)
	}
	if src.StartTicks == nil || *src.StartTicks != *firstFacts.StartTicks {
		t.Fatalf("src.StartTicks = %v, want %v", src.StartTicks, firstFacts.StartTicks)
	}
	if src.Streams[0].Type != "Video" || src.Streams[0].RealFrameRate != "24/1" || src.Streams[0].StartTicks == nil {
		t.Fatalf("src video stream = %+v", src.Streams[0])
	}
	if src.Streams[1].Type != "Audio" || src.Streams[1].StartTicks == nil || src.Streams[1].SampleRate != 48000 {
		t.Fatalf("src audio stream = %+v", src.Streams[1])
	}

	// Unchanged rescan must NOT re-inspect the file or alter its reading/track identities.
	beforeRuns := runs()
	deploy.scan(process)
	after, ok := deploy.storedNow("films", key)
	if !ok {
		t.Fatal("reading disappeared after unchanged rescan")
	}
	if runs() != beforeRuns {
		t.Errorf("unchanged rescan ran ffprobe %d extra times", runs()-beforeRuns)
	}
	if after.ID != first.ID || after.TrackList != first.TrackList || after.TracksJSON != first.TracksJSON {
		t.Errorf("unchanged rescan mutated reading:\nbefore id=%s trackList=%s tracks=%s\nafter  id=%s trackList=%s tracks=%s",
			first.ID, first.TrackList, first.TracksJSON, after.ID, after.TrackList, after.TracksJSON)
	}

	// Replacing the file refreshes persisted timing facts cleanly.
	secondBody := madeFilm(t, ".mkv", slices.Concat(
		[]string{"-f", "lavfi", "-i", "color=c=green:size=320x180:rate=30:duration=2"},
		tone("2"),
		[]string{"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"},
	)...)
	deploy.put("films", key, secondBody)
	deploy.scan(process)
	var updated stored
	eventually(t, "refreshed reading after file change", func() (bool, string) {
		cur, found := deploy.storedNow("films", key)
		if !found || cur.State != "read" || !cur.Checked {
			return false, cur.State
		}
		if cur.ID == first.ID {
			return false, "still pointing at old reading"
		}
		updated = cur
		return true, ""
	})
	updatedFacts := updated.tracks(t)
	if updatedFacts.Picture == nil || updatedFacts.Picture.RFrameRate != "30/1" || updatedFacts.Picture.StartTicks == nil {
		t.Fatalf("changed file did not refresh picture timing facts: %+v", updatedFacts.Picture)
	}
	if updatedFacts.StartTicks == nil {
		t.Fatalf("changed file did not persist reading startTicks: %s", updated.TracksJSON)
	}

	// Pre-upgrade rows missing additive timing fields decode cleanly in both
	// collection.Versions and library.Sources.Source.
	deploy.exec(`UPDATE readings SET tracks = jsonb_set(
		tracks - 'startTicks',
		'{picture}',
		(tracks->'picture') - 'rFrameRate' - 'startTicks'
	) WHERE id = $1::uuid`, updated.ID)
	deploy.exec(`UPDATE readings SET tracks = jsonb_set(tracks, '{tracks}', COALESCE((
		SELECT jsonb_agg(elem - 'startTicks' ORDER BY ord)
		FROM jsonb_array_elements(tracks->'tracks') WITH ORDINALITY AS t(elem, ord)
	), '[]'::jsonb)) WHERE id = $1::uuid`, updated.ID)

	legacySrc, found, err := sources.Source(ctx, itemID, sourceID)
	if err != nil || !found {
		t.Fatalf("legacy Sources.Source: found=%v err=%v", found, err)
	}
	if legacySrc.StartTicks != nil || legacySrc.Streams[0].RealFrameRate != "" || legacySrc.Streams[0].StartTicks != nil || legacySrc.Streams[1].StartTicks != nil {
		t.Fatalf("legacy source unexpectedly retained stripped timing fields: startTicks=%v video=%+v audio=%+v",
			legacySrc.StartTicks, legacySrc.Streams[0], legacySrc.Streams[1])
	}
	versions, err := collection.Versions(ctx, pool, itemID)
	if err != nil || len(versions) != 1 || versions[0].State != "read" {
		t.Fatalf("legacy collection.Versions: len=%d err=%v", len(versions), err)
	}
	var rawReading media.Reading
	if err := pool.QueryRow(ctx, `SELECT tracks FROM readings WHERE id = $1::uuid`, updated.ID).Scan(&rawReading); err != nil {
		t.Fatal(err)
	}
	if rawReading.StartTicks != nil || rawReading.Picture == nil || rawReading.Picture.RFrameRate != "" {
		t.Fatalf("unexpected decoded legacy reading: %+v", rawReading)
	}
}

func firstItemAndSourceID(t *testing.T, deploy *rig, key string) (itemID, sourceID string) {
	t.Helper()
	rows := rowsOf[struct {
		ItemID   string `db:"item_id"`
		SourceID string `db:"source_id"`
	}](deploy.t, deploy.db.Name, `SELECT item_id::text AS item_id, id::text AS source_id FROM media_sources WHERE store_key = '`+key+`' AND state = 'present' LIMIT 1`)
	if len(rows) != 1 {
		t.Fatalf("expected 1 media_source for %s, got %d", key, len(rows))
	}
	return rows[0].ItemID, rows[0].SourceID
}

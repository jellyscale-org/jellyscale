//go:build integration

package collection

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

type dvBackfillSeed struct {
	itemID      string
	sourceID    string
	readingID   string
	trackListID string
	key         string
	etag        string
	size        int64
}

func insertDVP7Source(t *testing.T, ctx context.Context, r *Reader, location, key, path string, dv *media.DolbyVision) dvBackfillSeed {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := r.films(location).Stat(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	reading := media.Reading{
		Picture: &media.Picture{
			Index:       0,
			Codec:       "hevc",
			Width:       128,
			Height:      72,
			BitDepth:    10,
			Transfer:    "smpte2084",
			DolbyVision: dv,
		},
		Tracks: []media.Track{
			{Index: 1, Kind: "audio", Codec: "aac", Language: "eng", Channels: 2},
		},
		Attachments: []media.Attachment{},
	}
	raw, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	itemID := uuid.NewString()
	sourceID := uuid.NewString()
	readingID := uuid.NewString()
	trackListID := uuid.NewString()
	run(t, r.Pool, `INSERT INTO items (id, kind, name, sort_name, sort_group, year)
		VALUES ($1::uuid, 'film', $2, $2, 0, 2001)`, itemID, key)
	run(t, r.Pool, `INSERT INTO readings (id, kind, media_source_id, token, track_list_id, state, reader, claimed_reader, container, tracks)
		VALUES ($1::uuid, 'video', $2::uuid, $3, $4::uuid, 'read', $5, $5, 'mp4', $6::jsonb)`,
		readingID, sourceID, obj.ETag, trackListID, readerVersion, string(raw))
	run(t, r.Pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, state, reading_id, checked_token, seen_token, content_identity, changes)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, 'present', $7::uuid, $5, $5, '', 1)`,
		sourceID, itemID, location, key, obj.ETag, info.Size(), readingID)
	return dvBackfillSeed{
		itemID:      itemID,
		sourceID:    sourceID,
		readingID:   readingID,
		trackListID: trackListID,
		key:         key,
		etag:        obj.ETag,
		size:        info.Size(),
	}
}

func readStoredDVP7(t *testing.T, ctx context.Context, r *Reader, readingID string) (layer string, hasKey bool, tracksJSON string, trackListID string, rdr int64) {
	t.Helper()
	var raw []byte
	if err := r.Pool.QueryRow(ctx, `SELECT tracks, track_list_id::text, reader FROM readings WHERE id = $1::uuid`, readingID).
		Scan(&raw, &trackListID, &rdr); err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Picture struct {
			DolbyVision map[string]any `json:"dolbyVision"`
		} `json:"picture"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if v, ok := parsed.Picture.DolbyVision["enhancementLayer"]; ok {
		hasKey = true
		layer, _ = v.(string)
	}
	return layer, hasKey, string(raw), trackListID, rdr
}

func countingFFprobeInDir(t *testing.T) func() int {
	t.Helper()
	testenv.FFmpeg(t)
	realFFprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatalf("expected ffprobe in PATH: %v", err)
	}
	bin := t.TempDir()
	logFile := filepath.Join(bin, "calls.log")
	wrapper := filepath.Join(bin, "ffprobe")
	script := "#!/bin/sh\necho x >> '" + logFile + "'\nexec '" + realFFprobe + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		data, err := os.ReadFile(logFile)
		if err != nil {
			return 0
		}
		n := 0
		for _, b := range data {
			if b == '\n' {
				n++
			}
		}
		return n
	}
}

func TestDVP7BackfillIdleQueryUsesPartialIndex(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()

	// Seed 1,000 realistic read readings (950 HDR10 + 50 already-classified Profile 7,
	// zero unclassified Profile 7).
	run(t, pool, `INSERT INTO readings (id, kind, media_source_id, token, track_list_id, state, reader, claimed_reader, container, tracks)
		SELECT gen_random_uuid(), 'video', gen_random_uuid(), 'tok-' || g, gen_random_uuid(), 'read', $1, $1, 'mkv',
			CASE WHEN g <= 50 THEN
				'{"picture":{"index":0,"codec":"hevc","transfer":"smpte2084","dolbyVision":{"profile":7,"level":6,"compatibility":6,"enhancementLayer":"mel"}},"tracks":[],"attachments":[]}'::jsonb
			ELSE
				'{"picture":{"index":0,"codec":"hevc","transfer":"smpte2084"},"tracks":[],"attachments":[]}'::jsonb
			END
		FROM generate_series(1, 1000) AS g`, readerVersion)
	// Seed 1,000 concluded peak_scans rows across multiple heap pages so
	// Postgres chooses peak_scans_due_idx rather than a 1-page Seq Scan.
	run(t, pool, `INSERT INTO peak_scans (id, reason)
		SELECT id, 'no-peak' FROM readings LIMIT 1000`)
	run(t, pool, `ANALYZE readings`)
	run(t, pool, `ANALYZE peak_scans`)
	run(t, pool, `ANALYZE media_sources`)

	var walk func(planJSON string, node map[string]any, noSeqOn ...string)
	walk = func(planJSON string, node map[string]any, noSeqOn ...string) {
		rel, _ := node["Relation Name"].(string)
		typ, _ := node["Node Type"].(string)
		if typ == "Seq Scan" {
			for _, banned := range noSeqOn {
				if rel == banned {
					t.Fatalf("query plan used Seq Scan on %s:\n%s", rel, planJSON)
				}
			}
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				if m, ok := child.(map[string]any); ok {
					walk(planJSON, m, noSeqOn...)
				}
			}
		}
	}

	var pickPlan string
	if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+dvBackfillPickSQL,
		[]string{"films"}, []string{"films"}, []string{}).Scan(&pickPlan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pickPlan, "readings_dv_p7_backfill_idx") {
		t.Fatalf("dvBackfillPickSQL did not use readings_dv_p7_backfill_idx:\n%s", pickPlan)
	}
	var pickNodes []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(pickPlan), &pickNodes); err != nil {
		t.Fatal(err)
	}
	for _, root := range pickNodes {
		walk(pickPlan, root.Plan, "readings")
	}

	var busyPlan string
	if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+dvBackfillBusySQL,
		[]string{"films"}, subtitlePriorityBackfill, scanAttempts).Scan(&busyPlan); err != nil {
		t.Fatal(err)
	}
	var busyNodes []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(busyPlan), &busyNodes); err != nil {
		t.Fatal(err)
	}
	for _, root := range busyNodes {
		walk(busyPlan, root.Plan, "readings", "peak_scans")
	}
}

func TestDVP7BackfillTargetsOnlyUnclassifiedProfile7AndPreservesIdentities(t *testing.T) {
	calls := countingFFprobeInDir(t)
	pool := tracedPool(t, nil)
	ctx := context.Background()
	dir := t.TempDir()
	posix := store.NewPosix(dir)
	reader := &Reader{
		Pool:      pool,
		Worker:    "backfill-test",
		Locations: []Location{{Name: "films", Kind: "disk", Path: dir, Files: posix}},
	}

	makeFile := func(name string, p7 bool, rpu *testenv.DVRPU) string {
		path := filepath.Join(dir, name)
		var err error
		if p7 {
			err = testenv.MakeDVProfile7Film(path, rpu)
		} else {
			err = testenv.MakeHDRFilm(path, testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1})
		}
		if err != nil {
			t.Fatal(err)
		}
		return path
	}

	melSeed := insertDVP7Source(t, ctx, reader, "films", "melton.mp4",
		makeFile("melton.mp4", true, &testenv.DVRPU{CoefLog2Denom: 14}),
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	felSeed := insertDVP7Source(t, ctx, reader, "films", "felton.mp4",
		makeFile("felton.mp4", true, &testenv.DVRPU{CoefLog2Denom: 14, ELSpatial: true, NLQOffset: 512, SlopeFrac: 1024, ThresholdFrac: 64}),
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	unknownSeed := insertDVP7Source(t, ctx, reader, "films", "novak.mp4",
		makeFile("novak.mp4", true, nil),
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	p8Seed := insertDVP7Source(t, ctx, reader, "films", "orson.mp4",
		makeFile("orson.mp4", false, nil),
		&media.DolbyVision{Profile: 8, Level: 6, Compatibility: 1})
	preClassifiedSeed := insertDVP7Source(t, ctx, reader, "films", "preston.mp4",
		makeFile("preston.mp4", true, &testenv.DVRPU{CoefLog2Denom: 14}),
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6, EnhancementLayer: media.DolbyVisionUnknown})
	sdrSeed := insertDVP7Source(t, ctx, reader, "films", "quincy.mp4",
		makeFile("quincy.mp4", false, nil), nil)

	// Attach watch history and capture version/track identities before backfill.
	profileID := uuid.NewString()
	accountID := uuid.NewString()
	run(t, pool, `INSERT INTO accounts (id, issuer, subject) VALUES ($1::uuid, 'https://id.example.org', 'dv-bf')`, accountID)
	run(t, pool, `INSERT INTO profiles (id, account_id, name) VALUES ($1::uuid, $2::uuid, 'Viewer')`, profileID, accountID)
	run(t, pool, `INSERT INTO place_watched_marks (profile_id, title_id, watched, marked_at)
		VALUES ($1::uuid, $2::uuid, true, '2026-01-01T00:00:00Z')`, profileID, melSeed.itemID)

	beforeVersions, err := Versions(ctx, pool, melSeed.itemID)
	if err != nil || len(beforeVersions) != 1 || len(beforeVersions[0].Tracks) != 1 {
		t.Fatalf("beforeVersions = %+v, err=%v", beforeVersions, err)
	}
	beforeP8, _, beforeP8JSON, _, _ := readStoredDVP7(t, ctx, reader, p8Seed.readingID)
	beforePre, _, beforePreJSON, _, _ := readStoredDVP7(t, ctx, reader, preClassifiedSeed.readingID)
	_, _, beforeSDRJSON, _, _ := readStoredDVP7(t, ctx, reader, sdrSeed.readingID)
	if beforeP8 != "" || beforePre != media.DolbyVisionUnknown {
		t.Fatalf("unexpected initial states: p8=%q pre=%q", beforeP8, beforePre)
	}

	var state dvBackfillState
	beforeCalls := calls()
	workedCount := 0
	for range 10 {
		worked, err := reader.backfillDolbyVisionP7Once(ctx, &state)
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			break
		}
		workedCount++
	}
	if workedCount != 3 {
		t.Fatalf("backfill processed %d readings, want exactly 3", workedCount)
	}

	for _, tc := range []struct {
		name string
		seed dvBackfillSeed
		want string
	}{
		{"mel", melSeed, media.DolbyVisionMEL},
		{"fel", felSeed, media.DolbyVisionFEL},
		{"missing rpu unknown", unknownSeed, media.DolbyVisionUnknown},
	} {
		layer, hasKey, _, trackListID, rdr := readStoredDVP7(t, ctx, reader, tc.seed.readingID)
		if !hasKey || layer != tc.want {
			t.Errorf("%s: enhancementLayer = (%q, present=%v), want (%q, true)", tc.name, layer, hasKey, tc.want)
		}
		if trackListID != tc.seed.trackListID || rdr != int64(readerVersion) {
			t.Errorf("%s: mutated identity trackListID=%s (want %s) reader=%d (want %d)",
				tc.name, trackListID, tc.seed.trackListID, rdr, readerVersion)
		}
	}

	// Non-Profile-7 and already-classified readings remain byte-for-byte untouched.
	_, hasP8Key, afterP8JSON, _, _ := readStoredDVP7(t, ctx, reader, p8Seed.readingID)
	_, _, afterPreJSON, _, _ := readStoredDVP7(t, ctx, reader, preClassifiedSeed.readingID)
	_, _, afterSDRJSON, _, _ := readStoredDVP7(t, ctx, reader, sdrSeed.readingID)
	if hasP8Key || afterP8JSON != beforeP8JSON {
		t.Errorf("Profile 8 reading mutated: before=%s after=%s", beforeP8JSON, afterP8JSON)
	}
	if afterPreJSON != beforePreJSON {
		t.Errorf("pre-classified unknown reading mutated: before=%s after=%s", beforePreJSON, afterPreJSON)
	}
	if afterSDRJSON != beforeSDRJSON {
		t.Errorf("SDR reading mutated: before=%s after=%s", beforeSDRJSON, afterSDRJSON)
	}

	// Identities and watch history remain identical.
	afterVersions, err := Versions(ctx, pool, melSeed.itemID)
	if err != nil || len(afterVersions) != 1 || afterVersions[0].ID != beforeVersions[0].ID ||
		len(afterVersions[0].Tracks) != 1 || afterVersions[0].Tracks[0].ID != beforeVersions[0].Tracks[0].ID {
		t.Fatalf("identities changed: before=%+v after=%+v err=%v", beforeVersions, afterVersions, err)
	}
	var watched bool
	if err := pool.QueryRow(ctx, `SELECT watched FROM place_watched_marks WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		profileID, melSeed.itemID).Scan(&watched); err != nil || !watched {
		t.Fatalf("place_watched_marks = (%v, %v), want (true, nil)", watched, err)
	}
	var sourceCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_sources WHERE item_id = $1::uuid`, melSeed.itemID).Scan(&sourceCount); err != nil || sourceCount != 1 {
		t.Fatalf("media_sources count = (%d, %v), want (1, nil)", sourceCount, err)
	}

	// Subsequent passes do zero work and spawn zero ffprobe calls.
	afterFirstPassCalls := calls()
	if afterFirstPassCalls <= beforeCalls {
		t.Fatalf("expected real ffprobe calls during backfill, got before=%d after=%d", beforeCalls, afterFirstPassCalls)
	}
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		t.Fatalf("second pass = (%v, %v), want (false, nil)", worked, err)
	}
	if calls() != afterFirstPassCalls {
		t.Fatalf("second pass invoked ffprobe %d extra times", calls()-afterFirstPassCalls)
	}
}

func TestDVP7BackfillYieldsToPlaybackAndConcurrentReplicas(t *testing.T) {
	calls := countingFFprobeInDir(t)
	pool := tracedPool(t, nil)
	ctx := context.Background()
	dir := t.TempDir()
	posix := store.NewPosix(dir)
	reader := &Reader{
		Pool:      pool,
		Worker:    "backfill-yield",
		Locations: []Location{{Name: "films", Kind: "disk", Path: dir, Files: posix}},
	}
	path := filepath.Join(dir, "harbor.mp4")
	if err := testenv.MakeDVProfile7Film(path, &testenv.DVRPU{CoefLog2Denom: 14}); err != nil {
		t.Fatal(err)
	}
	seed := insertDVP7Source(t, ctx, reader, "films", "harbor.mp4", path,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	var state dvBackfillState
	startCalls := calls()

	// 1. Disagreement across workers yields.
	reader.Disagree = func(context.Context, pgx.Tx) (bool, error) { return true, nil }
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		t.Fatalf("disagree = (%v, %v), want (false, nil)", worked, err)
	}
	reader.Disagree = nil

	// 2. Active unpaused playback yields.
	playbackID := uuid.NewString()
	run(t, pool, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, reported_at, paused)
		VALUES ($1::uuid, decode('0123456789abcdef', 'hex'), $2::uuid, $3::uuid, $4::uuid, $5::uuid, '{}'::jsonb, 0, now(), false)`,
		playbackID, uuid.NewString(), uuid.NewString(), seed.itemID, seed.readingID)
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		t.Fatalf("active playback = (%v, %v), want (false, nil)", worked, err)
	}
	run(t, pool, `UPDATE playbacks SET ended_at = now() WHERE id = $1::uuid`, playbackID)

	// 3. Queued live transcode job yields.
	run(t, pool, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, prepare)
		VALUES ('live-dv-hold', '{}'::jsonb, 'owner-1', 0, 0, 'queued', false)`)
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		t.Fatalf("queued transcode = (%v, %v), want (false, nil)", worked, err)
	}
	run(t, pool, `DELETE FROM transcode_jobs WHERE spec_hash = 'live-dv-hold'`)

	// 4. Queued viewer subtitle job yields.
	run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
		VALUES ('viewer-dv-hold', 'track', 'i', 's', 2, 0, 'films')`)
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		t.Fatalf("viewer subtitle = (%v, %v), want (false, nil)", worked, err)
	}
	run(t, pool, `DELETE FROM subtitle_jobs WHERE key = 'viewer-dv-hold'`)

	// 5. Eligible waiting first-read reading yields; ineligible/deferred waiting readings do NOT.
	waitingID := uuid.NewString()
	waitingSrcID := uuid.NewString()
	run(t, pool, `INSERT INTO readings (id, kind, media_source_id, token, state)
		VALUES ($1::uuid, 'video', $2::uuid, 'wait-tok', 'waiting')`, waitingID, waitingSrcID)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, state, reading_id, checked_token, seen_token, content_identity, changes)
		VALUES ($1::uuid, $2::uuid, 'films', 'waiting.mp4', 'wait-tok', 1024, 'present', $3::uuid, 'wait-tok', 'wait-tok', '', 1)`,
		waitingSrcID, seed.itemID, waitingID)
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		t.Fatalf("eligible waiting reading = (%v, %v), want (false, nil)", worked, err)
	}
	// Defer the waiting reading's retry_at into the future so it is no longer eligible.
	run(t, pool, `UPDATE readings SET retry_at = now() + interval '1 hour' WHERE id = $1::uuid`, waitingID)

	// 6. Eligible Play-asked peak scan yields; exhausted or deferred peak scans do NOT.
	run(t, pool, `UPDATE readings SET peak_bps = 1000, video_peak_bps = 800, init_bytes = 100, peak_exact = false WHERE id = $1::uuid`, seed.readingID)
	run(t, pool, `INSERT INTO peak_scans (id) VALUES ($1::uuid)`, seed.readingID)
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		t.Fatalf("eligible play-asked peak_scan = (%v, %v), want (false, nil)", worked, err)
	}
	// Exhaust attempts and add a deferred peak scan plus a deferred unchecked copy.
	run(t, pool, `UPDATE peak_scans SET attempts = $2 WHERE id = $1::uuid`, seed.readingID, scanAttempts)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, state, seen_token, retry_at)
		VALUES ($1::uuid, $2::uuid, 'films', 'deferred-unchecked.mp4', 'def-tok', 1024, 'present', 'def-tok', now() + interval '1 hour')`,
		uuid.NewString(), seed.itemID)
	// Also add an orphan waiting reading (no claimable copy).
	run(t, pool, `INSERT INTO readings (id, kind, media_source_id, token, state)
		VALUES ($1::uuid, 'video', $2::uuid, 'orphan-tok', 'waiting')`, uuid.NewString(), uuid.NewString())

	// 7. Concurrent replica holding db.TryLock blocks a second replica.
	lock, locked, err := db.TryLock(ctx, pool, dvBackfillLockKey)
	if err != nil || !locked {
		t.Fatalf("acquiring test lock: locked=%v err=%v", locked, err)
	}
	replica2 := &Reader{
		Pool:      pool,
		Worker:    "backfill-replica-2",
		Locations: reader.Locations,
	}
	if worked, err := replica2.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		lock.Release()
		t.Fatalf("locked replica = (%v, %v), want (false, nil)", worked, err)
	}
	if calls() != startCalls {
		lock.Release()
		t.Fatalf("expected 0 ffprobe calls while yielding/locked, got %d", calls()-startCalls)
	}
	lock.Release()

	// Deferred/exhausted/orphan rows must NOT starve backfill: once unlocked,
	// backfill proceeds and classifies MEL.
	if worked, err := replica2.backfillDolbyVisionP7Once(ctx, &state); err != nil || !worked {
		t.Fatalf("idle replica with deferred rows = (%v, %v), want (true, nil)", worked, err)
	}
	layer, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, seed.readingID)
	if !hasKey || layer != media.DolbyVisionMEL {
		t.Fatalf("after idle pass: enhancementLayer = (%q, %v), want (mel, true)", layer, hasKey)
	}
}

type failingStore struct {
	err   error
	calls atomic.Int64
}

func (s *failingStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	s.calls.Add(1)
	return nil, store.Object{}, s.err
}
func (s *failingStore) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	s.calls.Add(1)
	return nil, s.err
}
func (s *failingStore) Stat(context.Context, string) (store.Object, error) {
	return store.Object{}, s.err
}
func (s *failingStore) List(context.Context, string) ([]store.Object, []store.Skipped, error) {
	return nil, nil, s.err
}
func (s *failingStore) Put(context.Context, string, io.Reader) error { return s.err }
func (s *failingStore) Delete(context.Context, string) error         { return s.err }
func (s *failingStore) Check(context.Context) string                 { return s.err.Error() }
func (s *failingStore) Holds(context.Context) (bool, error)          { return false, s.err }

// objectStoreAdapter hides *store.Posix so diskLocationNames() treats the
// location as object storage rather than a local disk location.
type objectStoreAdapter struct {
	Files
}

func TestDVP7BackfillFailsOverToHealthyCopyAndSharesBackoffAcrossReplicas(t *testing.T) {
	testenv.FFmpeg(t)
	pool := tracedPool(t, nil)
	ctx := context.Background()
	diskDir := t.TempDir()
	s3Dir := t.TempDir()
	diskPosix := store.NewPosix(diskDir)
	s3Posix := store.NewPosix(s3Dir)

	// Case A: broken disk copy + healthy S3 copy on the same reading.
	// Pass 1 faults the disk copy on media_sources; pass 2 fails over to S3 and classifies MEL.
	filmPath := filepath.Join(s3Dir, "dual.mp4")
	if err := testenv.MakeDVProfile7Film(filmPath, &testenv.DVRPU{CoefLog2Denom: 14}); err != nil {
		t.Fatal(err)
	}
	diskCopyPath := filepath.Join(diskDir, "dual.mp4")
	data, err := os.ReadFile(filmPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(diskCopyPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	reader := &Reader{
		Pool:   pool,
		Worker: "backfill-failover",
		Locations: []Location{
			{Name: "disk", Kind: "disk", Path: diskDir, Files: diskPosix},
			{Name: "s3", Kind: "s3", Files: objectStoreAdapter{Files: s3Posix}},
		},
	}
	dualSeed := insertDVP7Source(t, ctx, reader, "disk", "dual.mp4", diskCopyPath,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	s3Obj, err := s3Posix.Stat(ctx, "dual.mp4")
	if err != nil {
		t.Fatal(err)
	}
	run(t, pool, `UPDATE readings SET content_identity = 'cid-dual', fingerprint = 'fp-dual' WHERE id = $1::uuid`, dualSeed.readingID)
	run(t, pool, `UPDATE media_sources SET content_identity = 'cid-dual' WHERE id = $1::uuid`, dualSeed.sourceID)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, state, reading_id, checked_token, seen_token, content_identity, added_at, changes)
		VALUES ($1::uuid, $2::uuid, 's3', 'dual.mp4', $3, $4, 'present', $5::uuid, $3, $3, 'cid-dual', '2026-06-01T00:00:00Z', 1)`,
		uuid.NewString(), dualSeed.itemID, s3Obj.ETag, dualSeed.size, dualSeed.readingID)
	if err := os.Remove(diskCopyPath); err != nil {
		t.Fatal(err)
	}

	var state dvBackfillState
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || !worked {
		t.Fatalf("pass 1 (broken disk) = (%v, %v), want (true, nil)", worked, err)
	}
	var diskReason *string
	var diskAttempts int
	if err := pool.QueryRow(ctx, `SELECT reason, attempts FROM media_sources WHERE id = $1::uuid`, dualSeed.sourceID).
		Scan(&diskReason, &diskAttempts); err != nil {
		t.Fatal(err)
	}
	if diskReason == nil || *diskReason != "changed" || diskAttempts != 1 {
		t.Fatalf("disk copy fault = (%v, %d), want (changed, 1)", diskReason, diskAttempts)
	}
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || !worked {
		t.Fatalf("pass 2 (failover to s3) = (%v, %v), want (true, nil)", worked, err)
	}
	layer, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, dualSeed.readingID)
	if !hasKey || layer != media.DolbyVisionMEL {
		t.Fatalf("after failover: enhancementLayer = (%q, %v), want (mel, true)", layer, hasKey)
	}

	// Case B: unreachable store backs off durably on media_sources so a second
	// replica does not re-probe immediately.
	down := &failingStore{err: store.ErrUnreachable}
	outageID := uuid.NewString()
	outageSourceID := uuid.NewString()
	outageReadingID := uuid.NewString()
	raw, _ := json.Marshal(media.Reading{
		Picture: &media.Picture{
			Index: 0, Codec: "hevc", Width: 128, Height: 72, BitDepth: 10, Transfer: "smpte2084",
			DolbyVision: &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6},
		},
		Tracks:      []media.Track{},
		Attachments: []media.Attachment{},
	})
	run(t, pool, `INSERT INTO items (id, kind, name, sort_name, sort_group, year) VALUES ($1::uuid, 'film', 'outage', 'outage', 0, 2005)`, outageID)
	run(t, pool, `INSERT INTO readings (id, kind, media_source_id, token, track_list_id, state, reader, claimed_reader, container, tracks)
		VALUES ($1::uuid, 'video', $2::uuid, 'o-tok', gen_random_uuid(), 'read', $3, $3, 'mp4', $4::jsonb)`,
		outageReadingID, outageSourceID, readerVersion, string(raw))
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, state, reading_id, checked_token, seen_token, content_identity, changes)
		VALUES ($1::uuid, $2::uuid, 'outage', 'outage.mp4', 'o-tok', 1024, 'present', $3::uuid, 'o-tok', 'o-tok', '', 1)`,
		outageSourceID, outageID, outageReadingID)

	r1 := &Reader{Pool: pool, Worker: "r1", Locations: []Location{{Name: "outage", Kind: "s3", Files: down}}}
	r2 := &Reader{Pool: pool, Worker: "r2", Locations: []Location{{Name: "outage", Kind: "s3", Files: down}}}
	var s1, s2 dvBackfillState
	if worked, err := r1.backfillDolbyVisionP7Once(ctx, &s1); err != nil || !worked {
		t.Fatalf("replica 1 outage pass = (%v, %v), want (true, nil)", worked, err)
	}
	callsAfterR1 := down.calls.Load()
	if callsAfterR1 == 0 {
		t.Fatalf("expected replica 1 to attempt the outage store")
	}
	if worked, err := r2.backfillDolbyVisionP7Once(ctx, &s2); err != nil || worked {
		t.Fatalf("replica 2 should observe durable media_sources backoff, got (%v, %v)", worked, err)
	}
	if down.calls.Load() != callsAfterR1 {
		t.Fatalf("replica 2 hit unreachable store %d extra times", down.calls.Load()-callsAfterR1)
	}
	if _, hasKey, _, _, _ := readStoredDVP7(t, ctx, r1, outageReadingID); hasKey {
		t.Fatalf("unreachable store reading must not be settled as unknown")
	}
}

func TestDVP7BackfillTimeoutAndResourceLimitNeverPoisonAndGuardsLease(t *testing.T) {
	testenv.FFmpeg(t)
	pool := tracedPool(t, nil)
	ctx := context.Background()
	dir := t.TempDir()
	posix := store.NewPosix(dir)
	reader := &Reader{
		Pool:      pool,
		Worker:    "backfill-guards",
		Locations: []Location{{Name: "films", Kind: "disk", Path: dir, Files: posix}},
	}

	path := filepath.Join(dir, "valid.mp4")
	if err := testenv.MakeDVProfile7Film(path, &testenv.DVRPU{CoefLog2Denom: 14}); err != nil {
		t.Fatal(err)
	}
	seed := insertDVP7Source(t, ctx, reader, "films", "valid.mp4", path,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	job := dvBackfillJob{
		copyJob:      copyJob{sourceID: seed.sourceID, location: "films", key: seed.key, etag: seed.etag, size: seed.size, changes: 1},
		readingID:    seed.readingID,
		pictureIndex: 0,
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()

	// Timeouts, stall/memory limits, and signal kills across >dvBackfillMaxAttempts
	// must NEVER permanently settle a valid reading as "unknown".
	var state dvBackfillState
	cases := []struct {
		err      error
		timedOut bool
	}{
		{errors.New("ffprobe: signal: killed"), true},
		{&library.Limit{What: "time"}, false},
		{&library.Limit{What: "memory"}, false},
		{errors.New("unexpected signal"), false},
		{context.DeadlineExceeded, true},
	}
	for i, tc := range cases {
		if worked, err := reader.handleDVP7BackfillError(ctx, conn.Conn(), &state, job, tc.err, tc.timedOut); err != nil || !worked {
			t.Fatalf("case %d (%v) = (%v, %v), want (true, nil)", i, tc.err, worked, err)
		}
		if _, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, seed.readingID); hasKey {
			t.Fatalf("transient/timeout error case %d (%v) poisoned reading as unknown", i, tc.err)
		}
	}

	// commitDVP7Layer refuses to mutate a reading leased by another worker.
	run(t, pool, `UPDATE readings SET worker = 'other-worker', lease_expires_at = now() + interval '30 seconds' WHERE id = $1::uuid`, seed.readingID)
	updated, err := reader.commitDVP7Layer(ctx, job, media.DolbyVisionMEL)
	if err != nil || updated {
		t.Fatalf("commit on leased reading = (%v, %v), want (false, nil)", updated, err)
	}
	run(t, pool, `UPDATE readings SET worker = NULL, lease_expires_at = NULL WHERE id = $1::uuid`, seed.readingID)

	// Concurrent replacement during probe prevents stale commit.
	run(t, pool, `UPDATE media_sources SET changes = changes + 1 WHERE id = $1::uuid`, seed.sourceID)
	updated, err = reader.commitDVP7Layer(ctx, job, media.DolbyVisionFEL)
	if err != nil || updated {
		t.Fatalf("stale commit = (%v, %v), want (false, nil)", updated, err)
	}
	if _, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, seed.readingID); hasKey {
		t.Fatalf("stale commit mutated replaced reading")
	}

	// Completed file-level non-zero exit settles after dvBackfillMaxAttempts.
	corruptPath := filepath.Join(dir, "corrupt.mp4")
	if err := os.WriteFile(corruptPath, []byte("not a video file at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	corruptSeed := insertDVP7Source(t, ctx, reader, "films", "corrupt.mp4", corruptPath,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	corruptJob := dvBackfillJob{
		copyJob:      copyJob{sourceID: corruptSeed.sourceID, location: "films", key: corruptSeed.key, etag: corruptSeed.etag, size: corruptSeed.size, changes: 1},
		readingID:    corruptSeed.readingID,
		pictureIndex: 0,
	}
	_, exitErr := mediatool.Run(context.Background(), "sh", []string{"-c", "exit 1"}, mediatool.Options{})
	var cstate dvBackfillState
	for attempt := 1; attempt < dvBackfillMaxAttempts; attempt++ {
		if worked, err := reader.handleDVP7BackfillError(ctx, conn.Conn(), &cstate, corruptJob, exitErr, false); err != nil || !worked {
			t.Fatalf("attempt %d = (%v, %v), want (true, nil)", attempt, worked, err)
		}
		if _, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, corruptSeed.readingID); hasKey {
			t.Fatalf("attempt %d settled early as unknown", attempt)
		}
	}
	if worked, err := reader.handleDVP7BackfillError(ctx, conn.Conn(), &cstate, corruptJob, exitErr, false); err != nil || !worked {
		t.Fatalf("final attempt = (%v, %v), want (true, nil)", worked, err)
	}
	layer, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, corruptSeed.readingID)
	if !hasKey || layer != media.DolbyVisionUnknown {
		t.Fatalf("exhausted FileFailure reading = (%q, %v), want (unknown, true)", layer, hasKey)
	}
}

func TestDVP7BackfillSingleConnectionPoolNoDeadlock(t *testing.T) {
	testenv.FFmpeg(t)
	setupPool := tracedPool(t, nil)
	ctx := context.Background()
	cfg := setupPool.Config().Copy()
	cfg.MaxConns = 1
	singlePool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer singlePool.Close()

	dir := t.TempDir()
	posix := store.NewPosix(dir)
	reader := &Reader{
		Pool:      singlePool,
		Worker:    "backfill-single-conn",
		Locations: []Location{{Name: "films", Kind: "disk", Path: dir, Files: posix}},
	}
	path := filepath.Join(dir, "solo.mp4")
	if err := testenv.MakeDVProfile7Film(path, &testenv.DVRPU{CoefLog2Denom: 14}); err != nil {
		t.Fatal(err)
	}
	seed := insertDVP7Source(t, ctx, reader, "films", "solo.mp4", path,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})

	var state dvBackfillState
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || !worked {
		t.Fatalf("MaxConns=1 backfill = (%v, %v), want (true, nil)", worked, err)
	}
	layer, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, seed.readingID)
	if !hasKey || layer != media.DolbyVisionMEL {
		t.Fatalf("MaxConns=1 result = (%q, %v), want (mel, true)", layer, hasKey)
	}
}

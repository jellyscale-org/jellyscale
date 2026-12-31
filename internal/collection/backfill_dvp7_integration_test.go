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
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/media"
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

	// 5. Concurrent replica holding the advisory lock blocks a second replica.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, dvBackfillLockKey).Scan(&locked); err != nil || !locked {
		conn.Release()
		t.Fatalf("acquiring test lock: locked=%v err=%v", locked, err)
	}
	replica2 := &Reader{
		Pool:      pool,
		Worker:    "backfill-replica-2",
		Locations: reader.Locations,
	}
	if worked, err := replica2.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		releaseDVP7BackfillLock(conn)
		t.Fatalf("locked replica = (%v, %v), want (false, nil)", worked, err)
	}
	if calls() != startCalls {
		releaseDVP7BackfillLock(conn)
		t.Fatalf("expected 0 ffprobe calls while yielding/locked, got %d", calls()-startCalls)
	}
	releaseDVP7BackfillLock(conn)

	// Once idle and unlocked, backfill proceeds and classifies MEL.
	if worked, err := replica2.backfillDolbyVisionP7Once(ctx, &state); err != nil || !worked {
		t.Fatalf("idle replica = (%v, %v), want (true, nil)", worked, err)
	}
	layer, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, seed.readingID)
	if !hasKey || layer != media.DolbyVisionMEL {
		t.Fatalf("after idle pass: enhancementLayer = (%q, %v), want (mel, true)", layer, hasKey)
	}
}

type failingStore struct {
	err error
}

func (s failingStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return nil, store.Object{}, s.err
}
func (s failingStore) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	return nil, s.err
}
func (s failingStore) Stat(context.Context, string) (store.Object, error) {
	return store.Object{}, s.err
}
func (s failingStore) List(context.Context, string) ([]store.Object, []store.Skipped, error) {
	return nil, nil, s.err
}
func (s failingStore) Put(context.Context, string, io.Reader) error { return s.err }
func (s failingStore) Delete(context.Context, string) error         { return s.err }
func (s failingStore) Check(context.Context) string                 { return s.err.Error() }

func TestDVP7BackfillHandlesMissingFileConcurrentReplaceAndDiskPreference(t *testing.T) {
	testenv.FFmpeg(t)
	pool := tracedPool(t, nil)
	ctx := context.Background()
	dir := t.TempDir()
	posix := store.NewPosix(dir)
	reader := &Reader{
		Pool:   pool,
		Worker: "backfill-edge",
		Locations: []Location{
			{Name: "films", Kind: "disk", Path: dir, Files: posix},
			{Name: "remote", Kind: "s3", Files: failingStore{err: errors.New("s3 must not be called")}},
		},
	}

	missingPath := filepath.Join(dir, "missing.mp4")
	if err := testenv.MakeDVProfile7Film(missingPath, &testenv.DVRPU{CoefLog2Denom: 14}); err != nil {
		t.Fatal(err)
	}
	missingSeed := insertDVP7Source(t, ctx, reader, "films", "missing.mp4", missingPath,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	if err := os.Remove(missingPath); err != nil {
		t.Fatal(err)
	}

	validPath := filepath.Join(dir, "valid.mp4")
	if err := testenv.MakeDVProfile7Film(validPath, &testenv.DVRPU{CoefLog2Denom: 14}); err != nil {
		t.Fatal(err)
	}
	validSeed := insertDVP7Source(t, ctx, reader, "films", "valid.mp4", validPath,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	// Add an older S3 copy on validSeed's reading; disk must be preferred.
	run(t, pool, `UPDATE readings SET content_identity = 'cid-valid', fingerprint = 'fp-valid' WHERE id = $1::uuid`, validSeed.readingID)
	run(t, pool, `UPDATE media_sources SET content_identity = 'cid-valid', added_at = '2026-06-01T00:00:00Z' WHERE id = $1::uuid`, validSeed.sourceID)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, state, reading_id, checked_token, seen_token, content_identity, added_at, changes)
		VALUES ($1::uuid, $2::uuid, 'remote', 'valid.mp4', $3, $4, 'present', $5::uuid, $3, $3, 'cid-valid', '2025-01-01T00:00:00Z', 1)`,
		uuid.NewString(), validSeed.itemID, validSeed.etag, validSeed.size, validSeed.readingID)

	// Pass 1 picks the newer reading (valid or missing); drain up to 2 passes.
	var state dvBackfillState
	for range 2 {
		if _, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil {
			t.Fatal(err)
		}
	}

	// Missing file stays unset (not permanently settled as unknown) and backed off.
	_, hasMissingKey, _, _, _ := readStoredDVP7(t, ctx, reader, missingSeed.readingID)
	if hasMissingKey {
		t.Fatalf("missing file should not be settled as unknown on store error")
	}
	if _, backedOff := state.retries[missingSeed.readingID]; !backedOff {
		t.Fatalf("expected missing reading to be backed off in state")
	}
	// Valid reading succeeded via disk without calling failing S3 store.
	layer, hasValidKey, _, _, _ := readStoredDVP7(t, ctx, reader, validSeed.readingID)
	if !hasValidKey || layer != media.DolbyVisionMEL {
		t.Fatalf("valid reading = (%q, %v), want (mel, true)", layer, hasValidKey)
	}

	// Concurrent replacement during probe prevents stale commit.
	replacePath := filepath.Join(dir, "replace.mp4")
	if err := testenv.MakeDVProfile7Film(replacePath, &testenv.DVRPU{CoefLog2Denom: 14}); err != nil {
		t.Fatal(err)
	}
	replaceSeed := insertDVP7Source(t, ctx, reader, "films", "replace.mp4", replacePath,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	job := dvBackfillJob{
		copyJob: copyJob{
			sourceID: replaceSeed.sourceID,
			location: "films",
			key:      replaceSeed.key,
			etag:     replaceSeed.etag,
			size:     replaceSeed.size,
			changes:  1,
		},
		readingID:    replaceSeed.readingID,
		pictureIndex: 0,
	}
	run(t, pool, `UPDATE media_sources SET changes = changes + 1 WHERE id = $1::uuid`, replaceSeed.sourceID)
	updated, err := reader.commitDVP7Layer(ctx, job, media.DolbyVisionFEL)
	if err != nil || updated {
		t.Fatalf("stale commit = (%v, %v), want (false, nil)", updated, err)
	}
	_, hasReplaceKey, _, _, _ := readStoredDVP7(t, ctx, reader, replaceSeed.readingID)
	if hasReplaceKey {
		t.Fatalf("stale commit mutated replaced reading")
	}
}

func TestDVP7BackfillSettlesCorruptFileAndExhaustedRetries(t *testing.T) {
	testenv.FFmpeg(t)
	pool := tracedPool(t, nil)
	ctx := context.Background()
	dir := t.TempDir()
	posix := store.NewPosix(dir)
	reader := &Reader{
		Pool:      pool,
		Worker:    "backfill-settle",
		Locations: []Location{{Name: "films", Kind: "disk", Path: dir, Files: posix}},
	}

	// Deterministic invalid file settles to "unknown" immediately and stops.
	corruptPath := filepath.Join(dir, "corrupt.mp4")
	if err := os.WriteFile(corruptPath, []byte("not a video file at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	corruptSeed := insertDVP7Source(t, ctx, reader, "films", "corrupt.mp4", corruptPath,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	var state dvBackfillState
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || !worked {
		t.Fatalf("corrupt pass = (%v, %v), want (true, nil)", worked, err)
	}
	layer, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, corruptSeed.readingID)
	if !hasKey || layer != media.DolbyVisionUnknown {
		t.Fatalf("corrupt reading = (%q, %v), want (unknown, true)", layer, hasKey)
	}
	if worked, err := reader.backfillDolbyVisionP7Once(ctx, &state); err != nil || worked {
		t.Fatalf("second corrupt pass = (%v, %v), want (false, nil)", worked, err)
	}

	// Transient non-store errors retry up to dvBackfillMaxAttempts, then settle to "unknown".
	retryPath := filepath.Join(dir, "retry.mp4")
	if err := testenv.MakeDVProfile7Film(retryPath, &testenv.DVRPU{CoefLog2Denom: 14}); err != nil {
		t.Fatal(err)
	}
	retrySeed := insertDVP7Source(t, ctx, reader, "films", "retry.mp4", retryPath,
		&media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6})
	job := dvBackfillJob{
		copyJob: copyJob{
			sourceID: retrySeed.sourceID,
			location: "films",
			key:      retrySeed.key,
			etag:     retrySeed.etag,
			size:     retrySeed.size,
			changes:  1,
		},
		readingID:    retrySeed.readingID,
		pictureIndex: 0,
	}
	transientErr := errors.New("unexpected transient probe failure")
	for attempt := 1; attempt < dvBackfillMaxAttempts; attempt++ {
		if worked, err := reader.handleDVP7BackfillError(ctx, &state, job, transientErr); err != nil || !worked {
			t.Fatalf("attempt %d = (%v, %v), want (true, nil)", attempt, worked, err)
		}
		if _, hasKey, _, _, _ := readStoredDVP7(t, ctx, reader, retrySeed.readingID); hasKey {
			t.Fatalf("attempt %d settled early as unknown", attempt)
		}
	}
	if worked, err := reader.handleDVP7BackfillError(ctx, &state, job, transientErr); err != nil || !worked {
		t.Fatalf("final attempt = (%v, %v), want (true, nil)", worked, err)
	}
	layer, hasKey, _, _, _ = readStoredDVP7(t, ctx, reader, retrySeed.readingID)
	if !hasKey || layer != media.DolbyVisionUnknown {
		t.Fatalf("exhausted retry reading = (%q, %v), want (unknown, true)", layer, hasKey)
	}
	if _, stillTracked := state.retries[retrySeed.readingID]; stillTracked {
		t.Fatalf("expected retry state cleared after settlement")
	}
}

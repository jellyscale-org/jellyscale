//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

func readinessPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User, Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func seedReadinessItem(t *testing.T, pool *pgxpool.Pool, name string, year int) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO items (id, kind, name, year) VALUES ($1, 'film', $2, $3)`, id, name, year); err != nil {
		t.Fatal(err)
	}
	return id
}

func seedReadinessCopy(t *testing.T, pool *pgxpool.Pool, itemID, loc, key, container, kfState, cueState string, lengthMs, startMs int64, picStartMs *int64, keyframes []int64, videoEnd *int64, imageCues string, reading media.Reading) (copyID, readingID, etag string) {
	t.Helper()
	copyID = uuid.NewString()
	readingID = uuid.NewString()
	etag = "etag-" + copyID[:8]
	tracksJSON, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	var kfStatePtr, cueStatePtr, cuesPtr *string
	if kfState != "" {
		kfStatePtr = &kfState
	}
	if cueState != "" {
		cueStatePtr = &cueState
	}
	if imageCues != "" {
		cuesPtr = &imageCues
	}
	if _, err := pool.Exec(context.Background(), `WITH r AS (
		INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token, track_list_id, state,
			keyframe_state, cue_state, container, length_ms, start_ms, picture_start_ms, tracks, keyframes, video_end, image_cues, reader)
		VALUES ($3, 'video', '', '', $2, $4, $5, 'read', $6, $7, $8, $9, $10, $11, $12::jsonb, $13, $14, $15::jsonb, 1)
	)
	INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, content_identity, read_key, state,
		reading_id, checked_token, seen_token)
	VALUES ($2, $1, $16, $17, $4, 1000000, '', '', 'present', $3, $4, $4)`,
		itemID, copyID, readingID, etag, uuid.NewString(), kfStatePtr, cueStatePtr, container, lengthMs, startMs,
		picStartMs, tracksJSON, keyframes, videoEnd, cuesPtr, loc, key); err != nil {
		t.Fatal(err)
	}
	return copyID, readingID, etag
}

func makeRegularKeyframes(lengthMs int64, stepMs int64) []int64 {
	var out []int64
	for ms := int64(0); ms < lengthMs; ms += stepMs {
		out = append(out, ms*ticksPerMs)
	}
	return out
}

func TestReadinessIsolatesLiveLoadFromStructuralCapacity(t *testing.T) {
	pool := readinessPool(t)
	ctx := context.Background()

	// Seed a single 4-core worker that CAN hold a 4K HDR -> 1080p SDR tone-map alone.
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes
		(id, roles, store, slots, cores, start_cores, locked, output_version, memory_budget, scratch_budget, class_cores)
		VALUES ('worker-1', 'worker', 'file:///made', 4, 4, 4, false, $1, $2, $3, '{}'::jsonb)`,
		spec.OutputVersion, int64(16)<<30, int64(64)<<30); err != nil {
		t.Fatal(err)
	}

	// Simulate heavy live viewer load saturating worker-1 completely right now.
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs
		(spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost, helper, prepare, kind)
		VALUES ('live-busy-hash', '{}'::jsonb, 'live-session-1', 0, 1, 'running', 'worker-1',
			now() + interval '5 minutes', $1, 4.0, false, false, 'muxed')`, spec.OutputVersion); err != nil {
		t.Fatal(err)
	}

	lengthMs := int64(600_000)
	videoEnd := lengthMs * ticksPerMs
	item := seedReadinessItem(t, pool, "Harbor Lantern", 2026)
	seedReadinessCopy(t, pool, item, "films", "Harbor Lantern (2026).mkv", "mkv", "read", "read",
		lengthMs, 0, nil, makeRegularKeyframes(lengthMs, 2000), &videoEnd, "{}",
		media.Reading{
			Picture: &media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
				BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
			},
			Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}},
		})

	report, err := Readiness(ctx, pool, ReadinessOptions{
		Profiles: BuiltinReadinessProfiles(),
		Scope:    ReadinessScopeAll,
	})
	if err != nil {
		t.Fatal(err)
	}

	if report.Transient.BusyWorkers != 1 || report.Transient.RunningViewerJobs != 1 {
		t.Fatalf("transient live load = (busy=%d, running=%d), want (1, 1)",
			report.Transient.BusyWorkers, report.Transient.RunningViewerJobs)
	}
	if hasCategory(report.Findings, CatClusterTooSlowTonemap) || hasCategory(report.Findings, CatClusterTooSlowEncode) {
		t.Fatalf("live busy load leaked into structural findings: %+v", report.Findings)
	}
	if report.FailCode(ReadinessSeverityError) != 0 {
		t.Fatalf("expected clean fail-on error exit code despite live load, got findings: %+v", report.Findings)
	}
}

func TestReadinessFullTaxonomyAndSuppression(t *testing.T) {
	pool := readinessPool(t)
	ctx := context.Background()

	// Worker with slow CPU tone-map rehearsal (0.59x) and NO VPPToneMap, so 4K HDR CPU tone-map fails structurally
	// unless covered by a ready prepared rendition.
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes
		(id, roles, store, slots, cores, start_cores, locked, output_version, memory_budget, scratch_budget, gpu_decode_profiles, class_cores)
		VALUES ('worker-slow', 'worker', 'file:///made', 4, 3.4, 3.4, false, $1, $2, $3, '{"hevc10"}',
			'{"rehearsal":0.59,"rehearsal_unconfirmed":1,"gpu_enc_h264_vaapi_full":1,"gpu_rc_vbr":1,"gpu_vpp_scale":1,"gpu_enc_budget":4}'::jsonb)`,
		spec.OutputVersion, int64(16)<<30, int64(64)<<30); err != nil {
		t.Fatal(err)
	}

	lengthMs := int64(600_000)
	videoEnd := lengthMs * ticksPerMs
	kfs := makeRegularKeyframes(lengthMs, 2000)

	// 1. Disc unsupported
	discItem := seedReadinessItem(t, pool, "Disc Archive", 2024)
	discCopy, discRead := uuid.NewString(), uuid.NewString()
	if _, err := pool.Exec(ctx, `WITH r AS (INSERT INTO readings (id, kind, media_source_id, token, state, reader) VALUES ($2, 'video', $1, 'e1', 'unsupported', 1))
		INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, read_key, state, reading_id, checked_token, seen_token)
		VALUES ($1, $3, 'films', 'Disc Archive (2024).iso', 'e1', 5000, '', 'present', $2, 'e1', 'e1')`,
		discCopy, discRead, discItem); err != nil {
		t.Fatal(err)
	}

	// 2. Unreadable file
	failItem := seedReadinessItem(t, pool, "Broken Reel", 2023)
	failCopy, failRead := uuid.NewString(), uuid.NewString()
	if _, err := pool.Exec(ctx, `WITH r AS (INSERT INTO readings (id, kind, media_source_id, token, state, reason, reader) VALUES ($2, 'video', $1, 'e2', 'failed', 'corrupt-container', 1))
		INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, read_key, state, reading_id, checked_token, seen_token)
		VALUES ($1, $3, 'films', 'Broken Reel (2023).mkv', 'e2', 5000, '', 'present', $2, 'e2', 'e2')`,
		failCopy, failRead, failItem); err != nil {
		t.Fatal(err)
	}

	// 3. Held copy (missing)
	heldItem := seedReadinessItem(t, pool, "Missing Copy", 2022)
	if _, err := pool.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, read_key, state)
		VALUES ($1, $2, 'films', 'Missing Copy (2022).mkv', 'e3', 5000, '', 'held')`, uuid.NewString(), heldItem); err != nil {
		t.Fatal(err)
	}

	// 4. Pending/unchecked copy
	pendItem := seedReadinessItem(t, pool, "Pending Film", 2025)
	if _, err := pool.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, read_key, state)
		VALUES ($1, $2, 'films', 'Pending Film (2025).mkv', 'e4', 5000, '', 'present')`, uuid.NewString(), pendItem); err != nil {
		t.Fatal(err)
	}

	// 5. Remembered copy_failures + unusable side file + cueless bitmap subtitle (empty points on track 2, valid points on track 3)
	faultItem := seedReadinessItem(t, pool, "Faulted Sub Film", 2025)
	faultCopy, _, faultEtag := seedReadinessCopy(t, pool, faultItem, "films", "Faulted Sub Film (2025).mkv", "mkv", "read", "read",
		lengthMs, 0, nil, kfs, &videoEnd, `{"2":{"codec":"pgs","points":[]},"3":{"codec":"pgs","points":[[0,100,200,0]]}}`,
		media.Reading{
			Picture: &media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080, BitDepth: 8, FrameRate: 24, LengthMs: lengthMs},
			Tracks: []media.Track{
				{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
				{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"},
				{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "spa"},
			},
		})
	// 5b. Cueless bitmap subtitle suppressed when images_prepared_etag matches object_etag
	preppedImgItem := seedReadinessItem(t, pool, "Prepared Bitmap", 2025)
	preppedImgCopy, _, preppedImgEtag := seedReadinessCopy(t, pool, preppedImgItem, "films", "Prepared Bitmap (2025).mkv", "mkv", "read", "read",
		lengthMs, 0, nil, kfs, &videoEnd, `{}`,
		media.Reading{
			Picture: &media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080, BitDepth: 8, FrameRate: 24, LengthMs: lengthMs},
			Tracks: []media.Track{
				{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
				{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"},
			},
		})
	if _, err := pool.Exec(ctx, `UPDATE media_sources SET images_prepared_etag = $2, subtitles_prepared_etag = $2 WHERE id = $1`, preppedImgCopy, preppedImgEtag); err != nil {
		t.Fatal(err)
	}
	// 5c. Transient media_sources.reason on already-read copy must not emit file-unreadable
	transientReasonItem := seedReadinessItem(t, pool, "Transient Copy Fault", 2025)
	trCopy, _, _ := seedReadinessCopy(t, pool, transientReasonItem, "films", "Transient Copy Fault (2025).mkv", "mkv", "read", "read",
		lengthMs, 0, nil, kfs, &videoEnd, `{}`,
		media.Reading{
			Picture: &media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080, BitDepth: 8, FrameRate: 24, LengthMs: lengthMs},
			Tracks:  []media.Track{{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true}},
		})
	if _, err := pool.Exec(ctx, `UPDATE media_sources SET reason = 'store-timeout' WHERE id = $1`, trCopy); err != nil {
		t.Fatal(err)
	}
	// 5d. Pending copy with healthy checked side file must not emit unusable-beside-tracks
	pendingHealthySideItem := seedReadinessItem(t, pool, "Pending Healthy Side", 2025)
	phsCopy, phsSideRead := uuid.NewString(), uuid.NewString()
	if _, err := pool.Exec(ctx, `WITH r AS (INSERT INTO readings (id, kind, media_source_id, token, state, reader) VALUES ($2, 'subtitle', $1, 'se1', 'read', 1)),
		m AS (INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, read_key, state) VALUES ($1, $3, 'films', 'Pending Healthy Side (2025).mkv', 'e5d', 5000, '', 'present'))
		INSERT INTO side_files (media_source_id, key, reading_id, checked_token) VALUES ($1, 'Pending Healthy Side (2025).srt', $2, 'se1')`,
		phsCopy, phsSideRead, pendingHealthySideItem); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO copy_failures (copy_id, token, failure, attempts, failed_at)
		VALUES ($1, $2, 'decoder fault', $3, now())`, faultCopy, faultEtag, transcode.FilmAttempts); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO side_files (media_source_id, key) VALUES ($1, 'Faulted Sub Film (2025).srt')`, faultCopy); err != nil {
		t.Fatal(err)
	}

	// 6. Conversion stall + withdrawn keyframe index + MP4 empty edit offset
	stallItem := seedReadinessItem(t, pool, "Stalled Offset", 2025)
	stallCopy, stallRead, stallEtag := seedReadinessCopy(t, pool, stallItem, "films", "Stalled Offset (2025).mov", "mov", "none", "read",
		lengthMs, 500, nil, nil, &videoEnd, "{}",
		media.Reading{
			Picture: &media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080, BitDepth: 8, FrameRate: 24, LengthMs: lengthMs},
			Tracks:  []media.Track{{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true}},
		})
	// 6b. Lossless audio forced convert on unsupported container (m2ts forces HLS on home-theater-earc)
	losslessItem := seedReadinessItem(t, pool, "Lossless HLS", 2025)
	seedReadinessCopy(t, pool, losslessItem, "films", "Lossless HLS (2025).m2ts", "m2ts", "read", "read",
		lengthMs, 0, nil, kfs, &videoEnd, "{}",
		media.Reading{
			Picture: &media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080, BitDepth: 8, FrameRate: 24, LengthMs: lengthMs},
			Tracks:  []media.Track{{Index: 1, Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}},
		})
	if _, err := pool.Exec(ctx, `UPDATE readings SET dropped_keyframes = ARRAY[0, 20000000] WHERE id = $1`, stallRead); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO conversion_stalls (copy_id, token, start_ms, attempts, stalled_at)
		VALUES ($1, $2, 12000, $3, now())`, stallCopy, stallEtag, transcode.StallAttempts); err != nil {
		t.Fatal(err)
	}

	// 7. DV Profile 5 (no base layer) + DV Profile 7 unclassified (counted in transient backfill)
	dv5Item := seedReadinessItem(t, pool, "DV Five", 2025)
	seedReadinessCopy(t, pool, dv5Item, "films", "DV Five (2025).mp4", "mp4", "read", "read",
		lengthMs, 0, nil, kfs, &videoEnd, "{}",
		media.Reading{
			Picture: &media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
				DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0},
			},
			Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}},
		})
	dv7Item := seedReadinessItem(t, pool, "DV Seven Unknown", 2025)
	dv7Copy, dv7Read, dv7Etag := seedReadinessCopy(t, pool, dv7Item, "films", "DV Seven Unknown (2025).mkv", "mkv", "read", "read",
		lengthMs, 0, nil, kfs, &videoEnd, "{}",
		media.Reading{
			Picture: &media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
				DolbyVision: &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6},
			},
			Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}},
		})

	// 8. 4K HDR missing keyframe index -> blocked on slow CPU worker unless prepared rendition exists.
	tonemapItem := seedReadinessItem(t, pool, "Slow HDR", 2026)
	seedReadinessCopy(t, pool, tonemapItem, "films", "Slow HDR (2026).mkv", "mkv", "none", "read",
		lengthMs, 0, nil, nil, &videoEnd, "{}",
		media.Reading{
			Picture: &media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
			},
			Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}},
		})

	// Seed a latest scan with 2 notes + a subtitle job.
	var scanID int64
	if err := pool.QueryRow(ctx, `INSERT INTO scans (trigger, state) VALUES ('request', 'finished') RETURNING id`).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO scan_notes (scan_id, line) VALUES ($1, 'note 1'), ($1, 'note 2')`, scanID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO subtitle_jobs (key, item_id, source_id, idx, state, permanent)
		VALUES ('sub-key-1', 'i', 's', 1, 'failed', true)`); err != nil {
		t.Fatal(err)
	}

	report, err := Readiness(ctx, pool, ReadinessOptions{
		Profiles: BuiltinReadinessProfiles(),
		Scope:    ReadinessScopeAll,
		Prepare:  []string{"films"},
	})
	if err != nil {
		t.Fatal(err)
	}

	wantCategories := []string{
		CatDiscUnsupported,
		CatFileUnreadable,
		CatCopyMissingOrHeld,
		CatReadingPendingUnchecked,
		CatRememberedFault,
		CatUnusableBesideTracks,
		CatCuelessBitmapSubtitles,
		CatKeyframeIndexWithdrawn,
		CatMP4EmptyEditRepackage,
		CatLosslessForcedConvert,
		CatDVNoBaseLayer,
		CatDVP7Unclassified,
		CatNoKeyframeIndex,
		CatPreparedPending,
	}
	for _, cat := range wantCategories {
		if !hasCategory(report.Findings, cat) {
			t.Errorf("missing expected category %q; got categories: %v", cat, report.Summary.ByCategory)
		}
	}
	// While startup rehearsal is unconfirmed, structural cluster-too-slow-for-tonemap must not fire.
	if hasCategory(report.Findings, CatClusterTooSlowTonemap) {
		t.Errorf("unconfirmed rehearsal emitted %s", CatClusterTooSlowTonemap)
	}
	if report.Transient.LatestScanID != scanID || report.Transient.LatestScanNotesCount != 2 {
		t.Errorf("scan transient = (id=%d notes=%d), want (%d, 2)", report.Transient.LatestScanID, report.Transient.LatestScanNotesCount, scanID)
	}
	if report.Transient.SubtitleJobsFailedPermanent != 1 {
		t.Errorf("SubtitleJobsFailedPermanent = %d, want 1", report.Transient.SubtitleJobsFailedPermanent)
	}
	if report.Transient.PendingDVBackfillReadings != 1 {
		t.Errorf("PendingDVBackfillReadings = %d, want 1", report.Transient.PendingDVBackfillReadings)
	}
	if report.Transient.UnconfirmedRehearsalWorkers != 1 {
		t.Errorf("UnconfirmedRehearsalWorkers = %d, want 1", report.Transient.UnconfirmedRehearsalWorkers)
	}

	// Confirm the slow tone-map rehearsal: structural cluster-too-slow-for-tonemap must now fire.
	if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET class_cores = class_cores - 'rehearsal_unconfirmed' WHERE id = 'worker-slow'`); err != nil {
		t.Fatal(err)
	}
	confirmed, err := Readiness(ctx, pool, ReadinessOptions{
		Profiles: BuiltinReadinessProfiles(),
		Scope:    ReadinessScopeAll,
		Prepare:  []string{"films"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !hasCategory(confirmed.Findings, CatClusterTooSlowTonemap) {
		t.Fatalf("confirmed slow rehearsal missing %s; got categories: %v", CatClusterTooSlowTonemap, confirmed.Summary.ByCategory)
	}
	for _, f := range report.Findings {
		if f.ItemID == preppedImgItem && f.Category == CatCuelessBitmapSubtitles {
			t.Errorf("images_prepared_etag did not suppress %s", CatCuelessBitmapSubtitles)
		}
		if f.ItemID == transientReasonItem && f.Category == CatFileUnreadable {
			t.Errorf("transient copy reason on read copy emitted %s", CatFileUnreadable)
		}
		if f.ItemID == pendingHealthySideItem && f.Category == CatUnusableBesideTracks {
			t.Errorf("pending copy with healthy side file emitted %s", CatUnusableBesideTracks)
		}
	}
	if report.Transient.PendingSubtitleBackfillCopies == 0 {
		t.Errorf("expected PendingSubtitleBackfillCopies > 0 from keyset loop")
	}

	// Verify held copy under --location filter stays warn when another location has a present copy.
	multiLocItem := seedReadinessItem(t, pool, "Multi Location", 2026)
	seedReadinessCopy(t, pool, multiLocItem, "archive", "Multi Location (2026).mkv", "mkv", "read", "read",
		lengthMs, 0, nil, kfs, &videoEnd, "{}",
		media.Reading{
			Picture: &media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080, BitDepth: 8, FrameRate: 24, LengthMs: lengthMs},
			Tracks:  []media.Track{{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true}},
		})
	if _, err := pool.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, read_key, state)
		VALUES ($1, $2, 'films', 'Multi Location (2026).mkv', 'ml-held', 5000, '', 'held')`, uuid.NewString(), multiLocItem); err != nil {
		t.Fatal(err)
	}
	locReport, err := Readiness(ctx, pool, ReadinessOptions{
		Profiles: BuiltinReadinessProfiles(),
		Location: "films",
		Scope:    ReadinessScopeLibrary,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range locReport.Findings {
		if f.ItemID == multiLocItem && f.Category == CatCopyMissingOrHeld && f.Severity != ReadinessSeverityWarn {
			t.Errorf("held copy with present copy in another location got severity %q, want warn", f.Severity)
		}
	}

	// Verify ready prepared rendition suppresses cluster-too-slow-for-tonemap for dv7Item on web-sdr.
	// dv7Copy is 4K HDR; build its separate video-only prepared spec hash and seed ready row at current gen.
	dv7Found := collection.Copy{
		ID: dv7Copy, VersionID: dv7Read, Token: dv7Etag, Container: "mkv", Size: 1000000,
		Reading: media.Reading{
			Picture: &media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
				DolbyVision: &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6},
			},
			Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}},
		},
	}
	prepVideo, ok := transcode.PreparedVideoSpec(dv7Read, dv7Found, videoEnd, true)
	if !ok {
		t.Fatal("expected PreparedVideoSpec for 4K DV7")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, 10, 10, now(), '-infinity')`, prepVideo.Hash(), strings.ReplaceAll(strings.ToLower(dv7Copy), "-", "")); err != nil {
		t.Fatal(err)
	}
	expiredPrep, err := Readiness(ctx, pool, ReadinessOptions{
		Profiles: []ReadinessProfile{BuiltinReadinessProfiles()[0]}, // web-sdr
		Scope:    ReadinessScopeAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	if expiredPrep.Profiles[0].PreparedReady != 0 {
		t.Fatalf("prepared row with kept_at='-infinity' counted as ready: %+v", expiredPrep.Profiles[0])
	}
	if _, err := pool.Exec(ctx, `UPDATE prepared_renditions SET kept_at = now() WHERE spec_hash = $1`, prepVideo.Hash()); err != nil {
		t.Fatal(err)
	}
	afterPrep, err := Readiness(ctx, pool, ReadinessOptions{
		Profiles: []ReadinessProfile{BuiltinReadinessProfiles()[0]}, // web-sdr
		Scope:    ReadinessScopeAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	if afterPrep.Profiles[0].PreparedReady != 1 {
		t.Fatalf("web-sdr PreparedReady = %d, want 1", afterPrep.Profiles[0].PreparedReady)
	}
	for _, f := range afterPrep.Findings {
		if f.Category == CatClusterTooSlowTonemap && f.ItemID == dv7Item {
			t.Fatalf("ready prepared rendition failed to suppress %s for DV7 item", CatClusterTooSlowTonemap)
		}
	}

	// Verify qualified full GPU pipeline suppresses cluster-too-slow-for-tonemap despite slow CPU rehearsal.
	if _, err := pool.Exec(ctx, `UPDATE transcode_nodes SET class_cores = class_cores || '{"gpu_vpp_tonemap":1}'::jsonb WHERE id = 'worker-slow'`); err != nil {
		t.Fatal(err)
	}
	afterGPU, err := Readiness(ctx, pool, ReadinessOptions{
		Profiles: []ReadinessProfile{BuiltinReadinessProfiles()[0]}, // web-sdr
		Scope:    ReadinessScopeAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	if afterGPU.Profiles[0].LiveReencodeGPU < 1 {
		t.Fatalf("expected LiveReencodeGPU >= 1 on qualified GPU worker, got %+v", afterGPU.Profiles[0])
	}
	if hasCategory(afterGPU.Findings, CatClusterTooSlowTonemap) {
		t.Fatalf("qualified GPU pipeline failed to suppress %s: %+v", CatClusterTooSlowTonemap, afterGPU.Findings)
	}
}

func TestReadinessSQLKeyframeCuttableMatchesCopyLayout(t *testing.T) {
	pool := readinessPool(t)
	ctx := context.Background()

	const sec = int64(10_000_000)
	cases := []struct {
		name      string
		keyframes []int64
		videoEnd  int64
	}{
		{"empty", []int64{}, 10 * sec},
		{"single within limit", []int64{0}, 12 * sec},
		{"single over limit", []int64{0}, 12*sec + 1},
		{"exact 12s gap", []int64{0, 12 * sec, 24 * sec}, 36 * sec},
		{"12s plus 1 tick gap", []int64{0, 12*sec + 1, 24 * sec}, 36 * sec},
		{"tail over limit", []int64{0, 10 * sec, 20 * sec}, 33 * sec},
		{"keyframe past video_end", []int64{0, 10 * sec, 20 * sec, 50 * sec}, 25 * sec},
		{"non-zero first keyframe", []int64{5 * sec, 15 * sec, 25 * sec}, 35 * sec},
		{"first keyframe >= video_end", []int64{30 * sec}, 20 * sec},
	}

	const expr = `SELECT CASE WHEN $1::bigint[] IS NOT NULL AND cardinality($1::bigint[]) > 0 AND $2::bigint > ($1::bigint[])[1] THEN
		(SELECT COALESCE(bool_and(gap <= $3::bigint), false)
		 FROM (
			 SELECT (CASE WHEN next_k IS NULL OR next_k >= $2::bigint THEN $2::bigint ELSE next_k END) - k AS gap
			 FROM (
				 SELECT k, lead(k) OVER (ORDER BY ord) AS next_k
				 FROM unnest($1::bigint[]) WITH ORDINALITY AS t(k, ord)
				 WHERE k < $2::bigint
			 ) s
		 ) g)
	ELSE false END`

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotSQL bool
			if err := pool.QueryRow(ctx, expr, tc.keyframes, tc.videoEnd, int64(spec.MaxCopySegment)).Scan(&gotSQL); err != nil {
				t.Fatal(err)
			}
			var want bool
			if len(tc.keyframes) > 0 && tc.videoEnd > tc.keyframes[0] {
				_, want = spec.CopyLayout(tc.keyframes, tc.videoEnd-tc.keyframes[0])
			}
			if gotSQL != want {
				t.Fatalf("SQL=%v, CopyLayout=%v (kfs=%v end=%d)", gotSQL, want, tc.keyframes, tc.videoEnd)
			}
		})
	}
}

func TestReadiness10kKeysetExplainAnalyze(t *testing.T) {
	pool := readinessPool(t)
	ctx := context.Background()

	// Seed 10,000 films with readings & media_sources in bulk.
	if _, err := pool.Exec(ctx, `
		WITH gen AS (
			SELECT g, gen_random_uuid() AS item_id, gen_random_uuid() AS copy_id, gen_random_uuid() AS reading_id, gen_random_uuid() AS tl_id
			FROM generate_series(1, 10000) AS g
		),
		ins_items AS (
			INSERT INTO items (id, kind, name, year)
			SELECT item_id, 'film', 'Catalog Title ' || g, 2020 + (g % 7) FROM gen
		),
		ins_readings AS (
			INSERT INTO readings (id, kind, media_source_id, token, track_list_id, state, keyframe_state, cue_state,
				container, length_ms, start_ms, tracks, keyframes, video_end, image_cues, reader)
			SELECT reading_id, 'video', copy_id, 'etag-' || g, tl_id, 'read', 'read', 'read',
				'mkv', 600000, 0,
				'{"picture":{"index":0,"codec":"h264","profile":"High","level":40,"width":1920,"height":1080,"bitDepth":8,"frameRate":24,"lengthMs":600000},"tracks":[{"index":1,"kind":"audio","codec":"aac","channels":2,"language":"eng","default":true}]}'::jsonb,
				ARRAY(SELECT (n::bigint * 20000000) FROM generate_series(0, 299) AS n),
				6000000000::bigint,
				'{}'::jsonb,
				1
			FROM gen
		)
		INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, read_key, state, reading_id, checked_token, seen_token)
		SELECT copy_id, item_id, 'films', 'Catalog Title ' || g || '.mkv', 'etag-' || g, 1000000, '', 'present', reading_id, 'etag-' || g, 'etag-' || g
		FROM gen`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE items, media_sources, readings`); err != nil {
		t.Fatal(err)
	}

	// Verify EXPLAIN (ANALYZE, BUFFERS) on the keyset page query uses items_pkey Index Scan with no Sort.
	rows, err := pool.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
		SELECT i.id::text, i.name, i.year
		FROM items i
		WHERE i.kind IN ('film', 'episode')
		  AND i.hidden_since IS NULL
		  AND i.merged_into IS NULL
		  AND ($1::uuid IS NULL OR i.id > $1::uuid)
		ORDER BY i.id
		LIMIT 500`, (*string)(nil))
	if err != nil {
		t.Fatal(err)
	}
	var planLines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		planLines = append(planLines, line)
	}
	rows.Close()
	plan := strings.Join(planLines, "\n")
	if !strings.Contains(plan, "items_pkey") || strings.Contains(plan, "Seq Scan on items") {
		t.Fatalf("keyset query did not use items_pkey index scan:\n%s", plan)
	}
	if strings.Contains(plan, "Sort  (") {
		t.Fatalf("keyset query unexpectedly performed a Sort:\n%s", plan)
	}

	// Verify EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT) on the media_sources batch query uses index scans and zero Seq Scan on media_sources.
	idRows, err := pool.Query(ctx, `SELECT id::text FROM items ORDER BY id LIMIT 500`)
	if err != nil {
		t.Fatal(err)
	}
	var sampleIDs []string
	for idRows.Next() {
		var id string
		if err := idRows.Scan(&id); err != nil {
			idRows.Close()
			t.Fatal(err)
		}
		sampleIDs = append(sampleIDs, id)
	}
	idRows.Close()
	msRows, err := pool.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT) `+readinessBatchSQL,
		sampleIDs, int64(100), int64(spec.MaxCopySegment), "")
	if err != nil {
		t.Fatal(err)
	}
	var msPlanLines []string
	for msRows.Next() {
		var line string
		if err := msRows.Scan(&line); err != nil {
			msRows.Close()
			t.Fatal(err)
		}
		msPlanLines = append(msPlanLines, line)
	}
	msRows.Close()
	msPlan := strings.Join(msPlanLines, "\n")
	if strings.Contains(msPlan, "Seq Scan on media_sources") {
		t.Fatalf("readinessBatchSQL unexpectedly performed Seq Scan on media_sources:\n%s", msPlan)
	}

	peRows, err := pool.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT) `+readinessPresentElsewhereSQL, sampleIDs[:1])
	if err != nil {
		t.Fatal(err)
	}
	var pePlanLines []string
	for peRows.Next() {
		var line string
		if err := peRows.Scan(&line); err != nil {
			peRows.Close()
			t.Fatal(err)
		}
		pePlanLines = append(pePlanLines, line)
	}
	peRows.Close()
	pePlan := strings.Join(pePlanLines, "\n")
	if strings.Contains(pePlan, "Seq Scan on media_sources") {
		t.Fatalf("readinessPresentElsewhereSQL unexpectedly performed Seq Scan on media_sources:\n%s", pePlan)
	}

	// Run full 10k-row readiness audit under a generous hang bound.
	auditCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, slots, cores, start_cores, locked, output_version, memory_budget, scratch_budget)
		VALUES ('w-10k', 'worker', 'file:///made', 8, 16, 16, false, $1, $2, $3)`,
		spec.OutputVersion, int64(16)<<30, int64(64)<<30); err != nil {
		t.Fatal(err)
	}
	report, err := Readiness(auditCtx, pool, ReadinessOptions{
		Profiles:  BuiltinReadinessProfiles(),
		BatchSize: 500,
	})
	if err != nil {
		t.Fatalf("10k readiness audit failed: %v", err)
	}
	if report.ItemsScanned != 10_000 || report.VersionsEvaluated != 10_000 {
		t.Fatalf("scanned=(items=%d versions=%d), want (10000, 10000)", report.ItemsScanned, report.VersionsEvaluated)
	}
	if !slices.ContainsFunc(report.Profiles, func(p ReadinessProfileSummary) bool { return p.Profile == "tv-4k-hdr" && p.DirectPlay == 10_000 }) {
		t.Fatalf("unexpected tv-4k-hdr summary on 10k H.264 MKV library: %+v", report.Profiles)
	}
}

func TestReadinessVersionMismatchAndStoreMismatch(t *testing.T) {
	pool := readinessPool(t)
	ctx := context.Background()

	// Seed worker on a different output version and mismatched store.
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, slots, cores, start_cores, locked, output_version, memory_budget, scratch_budget)
		VALUES ('w-old', 'worker', 'file:///store-a', 4, 8, 8, false, $1, $3, $4),
		       ('api-1', 'api', 'file:///store-b', 0, 0, 0, false, $2, 0, 0)`,
		spec.OutputVersion-1, spec.OutputVersion, int64(8)<<30, int64(32)<<30); err != nil {
		t.Fatal(err)
	}
	report, err := Readiness(ctx, pool, ReadinessOptions{
		Scope: ReadinessScopeCluster,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !hasCategory(report.Findings, CatVersionMismatch) {
		t.Fatalf("expected %s, got %+v", CatVersionMismatch, report.Findings)
	}
	if !hasCategory(report.Findings, CatStoreMismatch) {
		t.Fatalf("expected %s, got %+v", CatStoreMismatch, report.Findings)
	}
}

//go:build integration

package collection

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/watch"
)

func testBackfillLocations(t *testing.T) []Location {
	locations := []Location{
		{Name: "local", Kind: "disk", Path: "/local", ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} }},
		{Name: "nas", Kind: "disk", Path: "/nas", ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: false, FSType: "nfs"} }},
		{Name: "s3auto", Kind: "s3"},
		{Name: "s3on", Kind: "s3", PrepareSubtitles: SubtitlePrepOn},
		{Name: "off", Kind: "disk", Path: "/off", PrepareSubtitles: SubtitlePrepOff, ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} }},
	}
	for i := range locations {
		root := t.TempDir()
		listsSomething(t, root)
		locations[i].Files = store.NewPosix(root) // Each answers.
	}
	return locations
}

// listsSomething puts a file in a location's folder: an empty one may be a disk that is not mounted.
func listsSomething(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "kept"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBackfillExistingLibraryBoundedBatchesAndRestartResume(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations(t)}

	textAndBitmap := media.Reading{
		Tracks: []media.Track{
			{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
			{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Forced: true, Language: "eng"},
		},
	}
	textOnly := media.Reading{
		Tracks: []media.Track{
			{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		},
	}
	noSubs := media.Reading{
		Tracks: []media.Track{
			{Index: 1, Kind: "audio", Codec: "aac", Language: "eng"},
		},
	}

	// Seed 4 copies with no subtitle tracks, 1 already-prepared copy, 1 copy
	// needing both text and cue-less bitmap, and 11 text-only copies (2 with
	// beside .srt files).
	var noSubIDs []string
	for range 4 {
		_, sid, _ := seedCheckedReadingSource(t, pool, "local", "nosub-etag", "mkv", noSubs, nil)
		noSubIDs = append(noSubIDs, sid)
	}
	_, preparedID, _ := seedCheckedReadingSource(t, pool, "local", "done-etag", "mkv", textAndBitmap, library.ImageCues{})
	run(t, pool, `UPDATE media_sources SET subtitles_prepared_etag = object_etag, images_prepared_etag = object_etag WHERE id = $1::uuid`, preparedID)

	_, bothID, _ := seedCheckedReadingSource(t, pool, "local", "both-etag", "mkv", textAndBitmap, library.ImageCues{})
	var textOnlyIDs []string
	for i := range 11 {
		_, sid, _ := seedCheckedReadingSource(t, pool, "local", fmt.Sprintf("etag-%d", i), "mkv", textOnly, nil)
		textOnlyIDs = append(textOnlyIDs, sid)
		if i < 2 {
			seedBesideTextFile(t, pool, sid, fmt.Sprintf("title-%d.eng.srt", i), fmt.Sprintf("srt-%d", i), "eng", 1025)
		}
	}

	// Tick 1: bounded to backfillBatchSize (8), all at priority 20.
	var cursor backfillCursor
	n1, err := reader.backfillSubtitlesOnce(ctx, &cursor)
	if err != nil {
		t.Fatal(err)
	}
	if n1 != backfillBatchSize {
		t.Fatalf("tick 1 enqueued %d jobs, want %d", n1, backfillBatchSize)
	}

	// Ensure every enqueued row has priority 20 and already-prepared copy was skipped.
	var badPriority, preparedJobs int
	if err := pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE priority <> $1),
		count(*) FILTER (WHERE source_id = $2)
		FROM subtitle_jobs`, subtitlePriorityBackfill, preparedID).Scan(&badPriority, &preparedJobs); err != nil {
		t.Fatal(err)
	}
	if badPriority != 0 || preparedJobs != 0 {
		t.Fatalf("badPriority=%d preparedJobs=%d, want 0 and 0", badPriority, preparedJobs)
	}

	// Tick 2: enqueues the remaining 7 jobs (12 text + 1 image + 2 beside = 15 total).
	n2, err := reader.backfillSubtitlesOnce(ctx, &cursor)
	if err != nil {
		t.Fatal(err)
	}
	if n1+n2 != 15 {
		t.Fatalf("total enqueued after tick 2 = %d (tick1=%d tick2=%d), want 15", n1+n2, n1, n2)
	}

	// No-work and text-only copies must have their no-work watermarks stamped
	// durably by backfill itself (never left NULL to scan forever).
	var unstampedNoSub, unstampedTextOnlyImg int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_sources
		WHERE id = ANY($1::uuid[])
		  AND (subtitles_prepared_etag IS DISTINCT FROM object_etag OR images_prepared_etag IS DISTINCT FROM object_etag)`,
		noSubIDs).Scan(&unstampedNoSub); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_sources
		WHERE id = ANY($1::uuid[])
		  AND images_prepared_etag IS DISTINCT FROM object_etag`,
		textOnlyIDs).Scan(&unstampedTextOnlyImg); err != nil {
		t.Fatal(err)
	}
	if unstampedNoSub != 0 || unstampedTextOnlyImg != 0 {
		t.Fatalf("unstamped noSub=%d textOnlyImages=%d, want 0 and 0", unstampedNoSub, unstampedTextOnlyImg)
	}

	// Tick 3 with a brand-new Reader and fresh cursor (simulating worker restart):
	// zero duplicates queued, and both text + images jobs exist for bothID.
	restarted := &Reader{Pool: pool, Locations: testBackfillLocations(t)}
	var freshCursor backfillCursor
	n3, err := restarted.backfillSubtitlesOnce(ctx, &freshCursor)
	if err != nil {
		t.Fatal(err)
	}
	if n3 != 0 {
		t.Fatalf("restarted tick enqueued %d duplicate jobs, want 0", n3)
	}
	var bothCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE source_id = $1`, bothID).Scan(&bothCount); err != nil {
		t.Fatal(err)
	}
	if bothCount != 2 {
		t.Fatalf("bothID jobs = %d, want 2 (text + images)", bothCount)
	}

	// Stamp ONLY the watermarks that recordSubtitleWatermark writes for the
	// jobs actually created (text -> subtitles_prepared_etag, images ->
	// images_prepared_etag, beside -> prepared_token/prepared_etag), delete
	// subtitle_jobs (simulating the 24h sweep), and restart: zero jobs
	// re-enqueued (real post-backfill quiescence).
	run(t, pool, `UPDATE media_sources m SET subtitles_prepared_etag = m.object_etag
		FROM subtitle_jobs j WHERE j.source_id = m.id::text AND j.key LIKE '%/text'`)
	run(t, pool, `UPDATE media_sources m SET images_prepared_etag = m.object_etag
		FROM subtitle_jobs j WHERE j.source_id = m.id::text AND j.kind = 'images'`)
	run(t, pool, `UPDATE side_files s SET prepared_token = s.checked_token, prepared_etag = m.object_etag
		FROM media_sources m WHERE m.id = s.media_source_id`)
	run(t, pool, `DELETE FROM subtitle_jobs`)
	freshCursor = backfillCursor{}
	n4, err := restarted.backfillSubtitlesOnce(ctx, &freshCursor)
	if err != nil {
		t.Fatal(err)
	}
	if n4 != 0 {
		t.Fatalf("post-sweep restarted tick enqueued %d jobs, want 0", n4)
	}
}

func TestBackfillRespectsMaxQueuedCap(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations(t)}
	textOnly := media.Reading{
		Tracks: []media.Track{{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}},
	}
	for i := range backfillMaxQueued + 6 {
		seedCheckedReadingSource(t, pool, "local", fmt.Sprintf("cap-%d", i), "mkv", textOnly, nil)
	}

	var cursor backfillCursor
	for range 5 {
		if _, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil {
			t.Fatal(err)
		}
	}
	var queued int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE priority = $1 AND state IN ('queued', 'running')`, subtitlePriorityBackfill).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != backfillMaxQueued {
		t.Fatalf("queued backfill jobs = %d, want capped at %d", queued, backfillMaxQueued)
	}
}

func TestBackfillStorageDefaultsAndPreferences(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations(t)}

	accID := uuid.NewString()
	run(t, pool, `INSERT INTO accounts (id, issuer, subject) VALUES ($1::uuid, 'https://id.example.org', 'bf-pref')`, accID)
	run(t, pool, `INSERT INTO profiles (id, account_id, name, subtitle_mode, preferred_subtitle_language) VALUES ($1::uuid, $2::uuid, 'French', 'when-needed', 'fra')`,
		uuid.NewString(), accID)

	indexedReading := media.Reading{
		Tracks: []media.Track{
			{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
			{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Forced: true, Default: true, Language: "eng"},
		},
	}
	indexedCues := library.ImageCues{
		3: {Codec: "pgs", Points: [][4]int64{{10_000_000, 512, 16, 0}}},
	}
	nonPreferredDefault := media.Reading{
		Tracks: []media.Track{
			{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Default: true, Language: "jpn"},
		},
	}
	preferredCueless := media.Reading{
		Tracks: []media.Track{
			{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "fra"},
		},
	}

	_, s3AutoID, _ := seedCheckedReadingSource(t, pool, "s3auto", "s3a", "mkv", indexedReading, library.ImageCues{})
	seedBesideTextFile(t, pool, s3AutoID, "s3auto.eng.srt", "srt-s3a", "eng", 1025)
	_, s3OnID, _ := seedCheckedReadingSource(t, pool, "s3on", "s3o", "mkv", indexedReading, library.ImageCues{})
	_, offID, _ := seedCheckedReadingSource(t, pool, "off", "off-e", "mkv", indexedReading, library.ImageCues{})
	seedBesideTextFile(t, pool, offID, "off.eng.srt", "srt-off", "eng", 1025)
	_, nasIndexedID, _ := seedCheckedReadingSource(t, pool, "nas", "nasi", "mkv", indexedReading, indexedCues)
	_, nonPrefID, _ := seedCheckedReadingSource(t, pool, "local", "npd", "mkv", nonPreferredDefault, library.ImageCues{})
	_, prefID, _ := seedCheckedReadingSource(t, pool, "local", "pref", "mkv", preferredCueless, library.ImageCues{})

	var cursor backfillCursor
	if _, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil {
		t.Fatal(err)
	}

	countFor := func(srcID string) []string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT kind FROM subtitle_jobs WHERE source_id = $1 ORDER BY kind`, srcID)
		if err != nil {
			t.Fatal(err)
		}
		kinds, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return kinds
	}

	if got := countFor(s3AutoID); len(got) != 1 || got[0] != "track" {
		t.Fatalf("s3auto jobs = %v, want [track] (beside only)", got)
	}
	if got := countFor(s3OnID); len(got) != 2 || got[0] != "images" || got[1] != "track" {
		t.Fatalf("s3on jobs = %v, want [images track]", got)
	}
	if got := countFor(offID); len(got) != 0 {
		t.Fatalf("off jobs = %v, want none", got)
	}
	if got := countFor(nasIndexedID); len(got) != 1 || got[0] != "track" {
		t.Fatalf("nasIndexed jobs = %v, want [track] (skipping indexed MKV bitmap)", got)
	}
	if got := countFor(nonPrefID); len(got) != 0 {
		t.Fatalf("non-preferred default bitmap jobs = %v, want none when profile prefers fra", got)
	}
	if got := countFor(prefID); len(got) != 1 || got[0] != "images" {
		t.Fatalf("preferred fra bitmap jobs = %v, want [images]", got)
	}

	// Indexed MKV bitmap copy gets images_prepared_etag stamped; non-preferred
	// cue-less bitmap copy leaves images_prepared_etag NULL so preference
	// changes can still pick it up later.
	var nasImgWM, nonPrefSubWM, nonPrefImgWM *string
	if err := pool.QueryRow(ctx, `SELECT images_prepared_etag FROM media_sources WHERE id = $1::uuid`, nasIndexedID).Scan(&nasImgWM); err != nil {
		t.Fatal(err)
	}
	if nasImgWM == nil || *nasImgWM != "nasi" {
		t.Fatalf("nasIndexed images_prepared_etag = %v, want nasi", nasImgWM)
	}
	if err := pool.QueryRow(ctx, `SELECT subtitles_prepared_etag, images_prepared_etag FROM media_sources WHERE id = $1::uuid`, nonPrefID).Scan(&nonPrefSubWM, &nonPrefImgWM); err != nil {
		t.Fatal(err)
	}
	if nonPrefSubWM == nil || *nonPrefSubWM != "npd" || nonPrefImgWM != nil {
		t.Fatalf("nonPrefID watermarks sub=%v img=%v, want sub=npd img=nil", nonPrefSubWM, nonPrefImgWM)
	}
}

func TestBackfillYieldsToHigherPriorityWorkAndActivePlaybackOnNAS(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations(t)}
	textOnly := media.Reading{
		Tracks: []media.Track{{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}},
	}
	_, localID, _ := seedCheckedReadingSource(t, pool, "local", "l-y", "mkv", textOnly, nil)
	_, nasID, _ := seedCheckedReadingSource(t, pool, "nas", "n-y", "mkv", textOnly, nil)
	seedBesideTextFile(t, pool, nasID, "nas.eng.srt", "srt-ny", "eng", 1025)
	_, nas2ID, _ := seedCheckedReadingSource(t, pool, "nas", "n-y2", "mkv", textOnly, nil)
	_, nas3ID, _ := seedCheckedReadingSource(t, pool, "nas", "n-y3", "mkv", textOnly, nil)

	var cursor backfillCursor

	// 1. Workers disagreeing on locations pause backfill completely.
	reader.Disagree = func(context.Context, pgx.Tx) (bool, error) { return true, nil }
	if n, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil || n != 0 {
		t.Fatalf("disagree backfill = (%d, %v), want (0, nil)", n, err)
	}
	reader.Disagree = nil

	// 2. Queued newly discovered media job (priority 10) pauses backfill.
	run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
		VALUES ('proactive-hold', 'track', 'i', 's', 2, $1, 'local')`, subtitlePriorityProactive)
	if n, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil || n != 0 {
		t.Fatalf("proactive-busy backfill = (%d, %v), want (0, nil)", n, err)
	}
	run(t, pool, `DELETE FROM subtitle_jobs WHERE key = 'proactive-hold'`)

	// 3. Queued viewer subtitle job (priority 0) pauses backfill.
	run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
		VALUES ('viewer-hold', 'track', 'i', 's', 2, 0, 'local')`)
	if n, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil || n != 0 {
		t.Fatalf("viewer-busy backfill = (%d, %v), want (0, nil)", n, err)
	}
	run(t, pool, `DELETE FROM subtitle_jobs WHERE key = 'viewer-hold'`)

	// 4. Active unpaused playback blocks NAS embedded backfill while allowing
	// local and NAS beside-text, even if stale playback-paused NAS jobs fill
	// backfillMaxQueuedNAS.
	run(t, pool, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, reported_at, paused)
		VALUES ($1::uuid, decode('0123456789abcdef', 'hex'), $2::uuid, $3::uuid, $4::uuid, $5::uuid, '{}'::jsonb, 0, now(), false)`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString())
	if _, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil {
		t.Fatal(err)
	}
	var nasEmbeddedCount, localCount, nasBesideCount int
	nasPassKey := subtitles.PassKey(media.Source{ID: nasID, ETag: "n-y"})
	localPassKey := subtitles.PassKey(media.Source{ID: localID, ETag: "l-y"})
	if err := pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE key = $1),
		count(*) FILTER (WHERE key = $2),
		count(*) FILTER (WHERE source_id = $3 AND key <> $1)
		FROM subtitle_jobs`, nasPassKey, localPassKey, nasID).Scan(&nasEmbeddedCount, &localCount, &nasBesideCount); err != nil {
		t.Fatal(err)
	}
	if nasEmbeddedCount != 0 || localCount != 1 || nasBesideCount != 1 {
		t.Fatalf("during playback: nasEmbedded=%d local=%d nasBeside=%d, want 0, 1, 1", nasEmbeddedCount, localCount, nasBesideCount)
	}

	// 5. Ending playback lets NAS embedded backfill proceed, capped at backfillMaxQueuedNAS (2).
	run(t, pool, `UPDATE playbacks SET ended_at = now()`)
	if _, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil {
		t.Fatal(err)
	}
	var nasTotalEmbedded int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs
		WHERE location = 'nas' AND key LIKE '%/text' AND source_id = ANY($1::text[])`,
		[]string{nasID, nas2ID, nas3ID}).Scan(&nasTotalEmbedded); err != nil {
		t.Fatal(err)
	}
	if nasTotalEmbedded != backfillMaxQueuedNAS {
		t.Fatalf("after playback ended: nasTotalEmbedded=%d, want capped at %d", nasTotalEmbedded, backfillMaxQueuedNAS)
	}

	// Even with NAS full-file jobs capped while playback resumes, a fresh local
	// copy is still backfilled without being starved by the NAS jobs.
	run(t, pool, `UPDATE playbacks SET ended_at = NULL, reported_at = now()`)
	_, local2ID, _ := seedCheckedReadingSource(t, pool, "local", "l-y2", "mkv", textOnly, nil)
	local2Key := subtitles.PassKey(media.Source{ID: local2ID, ETag: "l-y2"})
	cursor.embeddedAfter = ""
	if _, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil {
		t.Fatal(err)
	}
	var local2Count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE key = $1`, local2Key).Scan(&local2Count); err != nil {
		t.Fatal(err)
	}
	if local2Count != 1 {
		t.Fatalf("local2Count during NAS-capped playback = %d, want 1", local2Count)
	}
}

func TestBackfillSkipsPermanentFailuresAndPromotesToProactive(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations(t)}
	textOnly := media.Reading{
		Tracks: []media.Track{{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}},
	}

	// Seed more permanent failures than backfillBatchSize to verify they never
	// fill the batch or starve healthy copies behind them.
	for i := range backfillBatchSize + 2 {
		itemID, srcID, _ := seedCheckedReadingSource(t, pool, "local", fmt.Sprintf("perm-%d", i), "mkv", textOnly, nil)
		key := subtitles.PassKey(media.Source{ID: srcID, ETag: fmt.Sprintf("perm-%d", i)})
		run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location, state, permanent, error, ended_at)
			VALUES ($1, 'track', $2, $3, 2, $4, 'local', 'failed', true, 'bad file', now())`,
			key, itemID, srcID, subtitlePriorityBackfill)
	}
	transItem, transSrc, _ := seedCheckedReadingSource(t, pool, "local", "trans-e", "mkv", textOnly, nil)
	transKey := subtitles.PassKey(media.Source{ID: transSrc, ETag: "trans-e"})
	run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location, state, permanent, attempts, error, ended_at)
		VALUES ($1, 'track', $2, $3, 2, $4, 'local', 'failed', false, 1, 'temp', now())`,
		transKey, transItem, transSrc, subtitlePriorityBackfill)

	_, healthySrc, _ := seedCheckedReadingSource(t, pool, "local", "healthy-e", "mkv", textOnly, nil)
	healthyKey := subtitles.PassKey(media.Source{ID: healthySrc, ETag: "healthy-e"})

	var cursor backfillCursor
	n, err := reader.backfillSubtitlesOnce(ctx, &cursor)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("enqueued = %d, want 1 (only healthy copy; permanent and recent transient failures skipped)", n)
	}
	var healthyState string
	var healthyPrio int16
	if err := pool.QueryRow(ctx, `SELECT state, priority FROM subtitle_jobs WHERE key = $1`, healthyKey).Scan(&healthyState, &healthyPrio); err != nil {
		t.Fatal(err)
	}
	if healthyState != "queued" || healthyPrio != subtitlePriorityBackfill {
		t.Fatalf("healthy job state=%q priority=%d, want queued/20", healthyState, healthyPrio)
	}

	// Proactive re-inspection (priority 10) promotes the queued backfill job
	// via LEAST without duplicating it.
	reader.enqueueProactiveSubtitles(ctx, "local", healthySrc)
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*), min(priority) FROM subtitle_jobs WHERE key = $1`, healthyKey).Scan(&count, &healthyPrio); err != nil {
		t.Fatal(err)
	}
	if count != 1 || healthyPrio != subtitlePriorityProactive {
		t.Fatalf("promoted backfill job count=%d priority=%d, want 1/10", count, healthyPrio)
	}

	// Mark the promoted proactive job done so the cluster is idle, then verify
	// exponential backoff and hard speculative retry cap:
	// - attempts=1 aged 6m (>5m) retries and keeps attempts=1.
	run(t, pool, `UPDATE subtitle_jobs SET state = 'done', ended_at = now() WHERE key = $1`, healthyKey)
	run(t, pool, `UPDATE subtitle_jobs SET ended_at = now() - interval '6 minutes' WHERE key = $1`, transKey)
	n2, err := reader.backfillSubtitlesOnce(ctx, &cursor)
	if err != nil {
		t.Fatal(err)
	}
	if n2 != 1 {
		t.Fatalf("attempts=1 after 6m enqueued = %d, want 1", n2)
	}
	var transState string
	var transAttempts int
	if err := pool.QueryRow(ctx, `SELECT state, attempts FROM subtitle_jobs WHERE key = $1`, transKey).Scan(&transState, &transAttempts); err != nil {
		t.Fatal(err)
	}
	if transState != "queued" || transAttempts != 1 {
		t.Fatalf("attempts=1 retry got state=%q attempts=%d, want queued and 1 (preserved)", transState, transAttempts)
	}

	// - attempts=2 aged 10m (<20m backoff) stays blocked.
	run(t, pool, `UPDATE subtitle_jobs SET state = 'failed', permanent = false, attempts = 2, ended_at = now() - interval '10 minutes' WHERE key = $1`, transKey)
	if n, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil || n != 0 {
		t.Fatalf("attempts=2 after 10m enqueued = (%d, %v), want (0, nil)", n, err)
	}

	// - attempts=2 aged 25m (>20m backoff) retries and keeps attempts=2.
	run(t, pool, `UPDATE subtitle_jobs SET ended_at = now() - interval '25 minutes' WHERE key = $1`, transKey)
	if n, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil || n != 1 {
		t.Fatalf("attempts=2 after 25m enqueued = (%d, %v), want (1, nil)", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT attempts FROM subtitle_jobs WHERE key = $1`, transKey).Scan(&transAttempts); err != nil {
		t.Fatal(err)
	}
	if transAttempts != 2 {
		t.Fatalf("attempts=2 retry reset attempts to %d, want 2", transAttempts)
	}

	// - attempts=3 (speculativeMaxAttempts) stays blocked even after 2 hours.
	run(t, pool, `UPDATE subtitle_jobs SET state = 'failed', permanent = false, attempts = $2, ended_at = now() - interval '2 hours' WHERE key = $1`,
		transKey, speculativeMaxAttempts)
	if n, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil || n != 0 {
		t.Fatalf("attempts=%d after 2h enqueued = (%d, %v), want (0, nil)", speculativeMaxAttempts, n, err)
	}
}

func TestBackfillRollbackDoesNotAdvanceCursor(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations(t)}
	textOnly := media.Reading{
		Tracks: []media.Track{{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}},
	}
	for i := range 3 {
		seedCheckedReadingSource(t, pool, "local", fmt.Sprintf("rb-%d", i), "mkv", textOnly, nil)
	}

	// Fail on the 2nd insert so the 1st copy would have been queued and the
	// cursor would have advanced if cursor state were mutated in place.
	run(t, pool, `CREATE FUNCTION fail_second_backfill() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF (SELECT count(*) FROM subtitle_jobs) >= 1 THEN
				RAISE EXCEPTION 'simulated mid-batch insert failure';
			END IF;
			RETURN NEW;
		END $$`)
	run(t, pool, `CREATE TRIGGER fail_second_backfill_trg BEFORE INSERT ON subtitle_jobs
		FOR EACH ROW EXECUTE FUNCTION fail_second_backfill()`)

	var cursor backfillCursor
	_, err := reader.backfillSubtitlesOnce(ctx, &cursor)
	if err == nil || !strings.Contains(err.Error(), "simulated mid-batch insert failure") {
		t.Fatalf("expected rollback error, got %v", err)
	}
	if cursor.embeddedAfter != "" {
		t.Fatalf("cursor.embeddedAfter mutated on rollback to %q, want empty", cursor.embeddedAfter)
	}

	// Clear the fault and verify all 3 copies are now enqueued (none skipped).
	run(t, pool, `DROP TRIGGER fail_second_backfill_trg ON subtitle_jobs`)
	run(t, pool, `DROP FUNCTION fail_second_backfill()`)
	n, err := reader.backfillSubtitlesOnce(ctx, &cursor)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("after rollback retry enqueued %d jobs, want 3 (none skipped)", n)
	}
}

func TestBackfillSkipsBlockedAndMarksUnreadableBesideSidecars(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations(t)}
	noSubs := media.Reading{
		Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "aac", Language: "eng"}},
	}

	// 1. Healthy sidecar.
	_, srcID, _ := seedCheckedReadingSource(t, pool, "s3auto", "side-e", "mkv", noSubs, nil)
	seedBesideTextFile(t, pool, srcID, "healthy.eng.srt", "srt-ok", "eng", 1025)

	// 2. Sidecar with a cooldown transient failure job already present.
	seedBesideTextFile(t, pool, srcID, "cooldown.spa.srt", "srt-cd", "spa", 1026)
	cdReading := media.Reading{Tracks: []media.Track{{Index: 0, Kind: "subtitle", Text: true, Beside: true, Fingerprint: "fp-srt-cd"}}}
	rawCD, _ := json.Marshal(cdReading)
	cdKey, cdIdx, ok, _ := besideSubtitleKey("s3auto", srcID, "side-e", []int32{1026}, rawCD)
	if !ok {
		t.Fatal("failed to build cooldown sidecar key")
	}
	run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location, state, permanent, attempts, ended_at)
		VALUES ($1, 'track', 'i', $2, $3, $4, 's3auto', 'failed', false, 1, now())`,
		cdKey, srcID, cdIdx, subtitlePriorityBackfill)

	// 3. Unreadable sidecar (should be watermarked without enqueueing a job).
	badReadingID := uuid.NewString()
	badRaw, _ := json.Marshal(media.Reading{Tracks: []media.Track{{Index: 0, Kind: "subtitle", Text: true, Beside: true, Unreadable: true}}})
	run(t, pool, `INSERT INTO readings (id, kind, media_source_id, token, state, reader, tracks)
		VALUES ($1::uuid, 'subtitle', $2::uuid, 'srt-bad', 'read', $3, $4::jsonb)`,
		badReadingID, srcID, readerVersion, string(badRaw))
	run(t, pool, `INSERT INTO side_files (media_source_id, key, reading_id, checked_token, seen_token, numbers)
		VALUES ($1::uuid, 'bad.eng.srt', $2::uuid, 'srt-bad', 'srt-bad', ARRAY[1027::int])`,
		srcID, badReadingID)

	var cursor backfillCursor
	n, err := reader.backfillSubtitlesOnce(ctx, &cursor)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("enqueued = %d, want 1 (healthy sidecar only)", n)
	}
	var badTok, badETag *string
	if err := pool.QueryRow(ctx, `SELECT prepared_token, prepared_etag FROM side_files WHERE media_source_id = $1::uuid AND key = 'bad.eng.srt'`, srcID).Scan(&badTok, &badETag); err != nil {
		t.Fatal(err)
	}
	if badTok == nil || *badTok != "srt-bad" || badETag == nil || *badETag != "side-e" {
		t.Fatalf("unreadable sidecar watermark = (%v, %v), want (srt-bad, side-e)", badTok, badETag)
	}
	var cdState string
	if err := pool.QueryRow(ctx, `SELECT state FROM subtitle_jobs WHERE key = $1`, cdKey).Scan(&cdState); err != nil {
		t.Fatal(err)
	}
	if cdState != "failed" {
		t.Fatalf("cooldown sidecar job state = %q, want failed (skipped in SQL)", cdState)
	}
}

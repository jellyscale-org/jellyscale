//go:build integration

package collection

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/watch"
)

func testBackfillLocations() []Location {
	return []Location{
		{Name: "local", Kind: "disk", Path: "/local", ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} }},
		{Name: "nas", Kind: "disk", Path: "/nas", ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: false, FSType: "nfs"} }},
		{Name: "s3auto", Kind: "s3"},
		{Name: "s3on", Kind: "s3", PrepareSubtitles: SubtitlePrepOn},
		{Name: "off", Kind: "disk", Path: "/off", PrepareSubtitles: SubtitlePrepOff, ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} }},
	}
}

func TestBackfillExistingLibraryBoundedBatchesAndRestartResume(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations()}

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

	// Seed 12 already-checked copies needing text (plus 1 needing images and 2
	// beside .srt files), plus 4 copies with no subtitle tracks at all, and 1
	// already-prepared copy with matching watermarks.
	for range 4 {
		seedCheckedReadingSource(t, pool, "local", "nosub-etag", "mkv", noSubs, nil)
	}
	_, preparedID, _ := seedCheckedReadingSource(t, pool, "local", "done-etag", "mkv", textAndBitmap, library.ImageCues{})
	run(t, pool, `UPDATE media_sources SET subtitles_prepared_etag = object_etag, images_prepared_etag = object_etag WHERE id = $1::uuid`, preparedID)

	_, bothID, _ := seedCheckedReadingSource(t, pool, "local", "both-etag", "mkv", textAndBitmap, library.ImageCues{})
	for i := range 11 {
		_, sid, _ := seedCheckedReadingSource(t, pool, "local", fmt.Sprintf("etag-%d", i), "mkv", textOnly, nil)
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

	// Tick 3 with a brand-new Reader and fresh cursor (simulating worker restart):
	// zero duplicates queued, and both text + images jobs exist for bothID.
	restarted := &Reader{Pool: pool, Locations: testBackfillLocations()}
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

	// Complete all jobs and stamp watermarks, delete subtitle_jobs (simulating
	// 24h sweep), and restart: zero jobs re-enqueued.
	run(t, pool, `UPDATE media_sources SET subtitles_prepared_etag = object_etag, images_prepared_etag = object_etag`)
	run(t, pool, `UPDATE side_files s SET prepared_token = s.checked_token, prepared_etag = m.object_etag FROM media_sources m WHERE m.id = s.media_source_id`)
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
	reader := &Reader{Pool: pool, Locations: testBackfillLocations()}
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
	reader := &Reader{Pool: pool, Locations: testBackfillLocations()}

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
}

func TestBackfillYieldsToHigherPriorityWorkAndActivePlaybackOnNAS(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations()}
	textOnly := media.Reading{
		Tracks: []media.Track{{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}},
	}
	_, localID, _ := seedCheckedReadingSource(t, pool, "local", "l-y", "mkv", textOnly, nil)
	_, nasID, _ := seedCheckedReadingSource(t, pool, "nas", "n-y", "mkv", textOnly, nil)
	seedBesideTextFile(t, pool, nasID, "nas.eng.srt", "srt-ny", "eng", 1025)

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

	// 4. Active unpaused playback blocks NAS embedded backfill while allowing local and NAS beside-text.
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

	// 5. Ending playback lets NAS embedded backfill proceed on the next tick.
	run(t, pool, `UPDATE playbacks SET ended_at = now()`)
	if _, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE key = $1`, nasPassKey).Scan(&nasEmbeddedCount); err != nil {
		t.Fatal(err)
	}
	if nasEmbeddedCount != 1 {
		t.Fatalf("after playback ended: nasEmbedded=%d, want 1", nasEmbeddedCount)
	}
}

func TestBackfillSkipsPermanentFailuresAndPromotesToProactive(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations()}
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
	run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location, state, permanent, error, ended_at)
		VALUES ($1, 'track', $2, $3, 2, $4, 'local', 'failed', false, 'temp', now())`,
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
	// aging the transient failure past backfillTransientRetry lets backfill
	// retry it while permanent failures stay untouched forever.
	run(t, pool, `UPDATE subtitle_jobs SET state = 'done', ended_at = now() WHERE key = $1`, healthyKey)
	run(t, pool, `UPDATE subtitle_jobs SET ended_at = now() - interval '10 minutes' WHERE state = 'failed'`)
	n2, err := reader.backfillSubtitlesOnce(ctx, &cursor)
	if err != nil {
		t.Fatal(err)
	}
	if n2 != 1 {
		t.Fatalf("after transient cooldown enqueued = %d, want 1", n2)
	}
	var transState string
	if err := pool.QueryRow(ctx, `SELECT state FROM subtitle_jobs WHERE key = $1`, transKey).Scan(&transState); err != nil {
		t.Fatal(err)
	}
	if transState != "queued" {
		t.Fatalf("transient failure state = %q, want queued after cooldown", transState)
	}
}

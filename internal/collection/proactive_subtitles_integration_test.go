//go:build integration

package collection

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/watch"
)

func seedCheckedReadingSource(t *testing.T, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, location, etag, container string, reading media.Reading, cues library.ImageCues) (itemID, sourceID, readingID string) {
	t.Helper()
	ctx := context.Background()
	itemID = uuid.NewString()
	sourceID = uuid.NewString()
	readingID = uuid.NewString()
	rawTracks, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	var rawCues any
	if cues != nil {
		b, err := json.Marshal(cues)
		if err != nil {
			t.Fatal(err)
		}
		rawCues = string(b)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, name, name_key) VALUES ($1::uuid, 'film', 'Synthetic Horizon', 'synthetic horizon')`, itemID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO readings (id, kind, media_source_id, token, state, reader, container, length_ms, start_ms, tracks, image_cues, cue_state)
		VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', $4, $5, 60000, 0, $6::jsonb, $7::jsonb, CASE WHEN $7 IS NULL THEN NULL ELSE 'read' END)`,
		readingID, sourceID, etag, readerVersion, container, string(rawTracks), rawCues); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, size, object_etag, checked_token, seen_token, reading_id, state)
		VALUES ($1::uuid, $2::uuid, $3, 'synthetic.mkv', 1024, $4, $4, $4, $5::uuid, 'present')`,
		sourceID, itemID, location, etag, readingID); err != nil {
		t.Fatal(err)
	}
	return itemID, sourceID, readingID
}

func seedBesideTextFile(t *testing.T, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, sourceID, sideKey, sideToken, lang string, idx int) string {
	t.Helper()
	ctx := context.Background()
	readingID := uuid.NewString()
	reading := media.Reading{
		Tracks: []media.Track{{
			Index:       0,
			Kind:        "subtitle",
			Codec:       "subrip",
			Language:    lang,
			Text:        true,
			Beside:      true,
			Key:         sideKey,
			Version:     sideToken,
			Fingerprint: "fp-" + sideToken,
		}},
	}
	raw, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO readings (id, kind, media_source_id, token, state, reader, tracks)
		VALUES ($1::uuid, 'subtitle', $2::uuid, $3, 'read', $4, $5::jsonb)`,
		readingID, sourceID, sideToken, readerVersion, string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO side_files (media_source_id, key, reading_id, checked_token, seen_token, numbers)
		VALUES ($1::uuid, $2, $3::uuid, $4, $4, ARRAY[$5::int])`,
		sourceID, sideKey, readingID, sideToken, idx); err != nil {
		t.Fatal(err)
	}
	return readingID
}

func TestFinishCheckPublishesImmediatelyAndEnqueuesProactiveSubtitles(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader, copies := listedFilm(t, pool, shortFilm(t), "film.mkv")
	reader.Locations[0].Kind = "disk"
	reader.Locations[0].Path = "/local"
	reader.Locations[0].ProbeFS = func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} }

	job, err := reader.claimFirstRead(ctx)
	if err != nil || job == nil {
		t.Fatalf("claimFirstRead: %v %v", job, err)
	}
	found, err := reader.examine(ctx, *job)
	if err != nil {
		t.Fatal(err)
	}
	// Inject a synthetic embedded text track and a cue-less forced bitmap track
	// so we prove finishCheck publishes immediately and enqueues both jobs
	// without skipping discovery.
	found.probe.Container = "mkv"
	found.probe.ImageCues = library.ImageCues{}
	found.probe.Tracks = append(found.probe.Tracks,
		media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		media.Track{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Forced: true, Language: "eng"},
	)
	reader.finishCheck(ctx, *job, found)

	// Media must be published immediately (checked_token = object_etag).
	var checked bool
	if err := pool.QueryRow(ctx, `SELECT checked_token = object_etag FROM media_sources WHERE id = $1::uuid`, copies[0]).Scan(&checked); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("finishCheck did not publish copy immediately")
	}

	src := media.Source{ID: copies[0], ETag: found.token}
	rows, err := pool.Query(ctx, `SELECT key, kind, priority, location, state FROM subtitle_jobs ORDER BY key`)
	if err != nil {
		t.Fatal(err)
	}
	type jobRow struct {
		Key, Kind string
		Priority  int16
		Location  string
		State     string
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[jobRow])
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d subtitle_jobs (%+v), want 2 (images + text)", len(got), got)
	}
	wantImages := jobRow{Key: subtitles.ImagesKey(src), Kind: "images", Priority: subtitlePriorityProactive, Location: reader.Locations[0].Name, State: "queued"}
	wantText := jobRow{Key: subtitles.PassKey(src), Kind: "track", Priority: subtitlePriorityProactive, Location: reader.Locations[0].Name, State: "queued"}
	if got[0] != wantImages || got[1] != wantText {
		t.Fatalf("got jobs %+v, want [%+v, %+v]", got, wantImages, wantText)
	}

	// Re-running enqueue with watermarks already matching triggers zero duplicates.
	run(t, pool, `UPDATE media_sources SET subtitles_prepared_etag = object_etag, images_prepared_etag = object_etag WHERE id = $1::uuid`, copies[0])
	run(t, pool, `DELETE FROM subtitle_jobs`)
	reader.enqueueProactiveSubtitles(ctx, reader.Locations[0].Name, copies[0])
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected 0 jobs when watermarks match, got %d", count)
	}
}

func TestProactiveStorageAwareDefaultsAndIndexedBitmapSkipping(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	indexedReading := media.Reading{
		Tracks: []media.Track{
			{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
			{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Forced: true, Default: true, Language: "eng"},
		},
	}
	indexedCues := library.ImageCues{
		3: {Codec: "pgs", Points: [][4]int64{{10_000_000, 512, 16, 0}}},
	}
	reader := &Reader{
		Pool: pool,
		Locations: []Location{
			{Name: "s3auto", Kind: "s3"},
			{Name: "s3on", Kind: "s3", PrepareSubtitles: SubtitlePrepOn},
			{Name: "localoff", Kind: "disk", Path: "/localoff", PrepareSubtitles: SubtitlePrepOff, ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: true} }},
			{Name: "nas", Kind: "disk", Path: "/nas", ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: false, FSType: "nfs"} }},
		},
	}

	// 1. S3 auto: skips embedded text & images, enqueues beside text only.
	_, s3AutoSrc, _ := seedCheckedReadingSource(t, pool, "s3auto", "etag-1", "mkv", indexedReading, library.ImageCues{})
	seedBesideTextFile(t, pool, s3AutoSrc, "synthetic.eng.srt", "srt-1", "eng", 1025)
	reader.enqueueProactiveSubtitles(ctx, "s3auto", s3AutoSrc)
	var keys []string
	rows, err := pool.Query(ctx, `SELECT key FROM subtitle_jobs WHERE source_id = $1 ORDER BY key`, s3AutoSrc)
	if err != nil {
		t.Fatal(err)
	}
	keys, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0] == subtitles.PassKey(media.Source{ID: s3AutoSrc, ETag: "etag-1"}) || keys[0] == subtitles.ImagesKey(media.Source{ID: s3AutoSrc, ETag: "etag-1"}) {
		t.Fatalf("s3 auto jobs = %v, want beside-text job only", keys)
	}

	// 2. S3 on: opts into embedded text and cue-less bitmap prep.
	_, s3OnSrc, _ := seedCheckedReadingSource(t, pool, "s3on", "etag-2", "mkv", indexedReading, library.ImageCues{})
	reader.enqueueProactiveSubtitles(ctx, "s3on", s3OnSrc)
	var s3OnCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE source_id = $1`, s3OnSrc).Scan(&s3OnCount); err != nil {
		t.Fatal(err)
	}
	if s3OnCount != 2 {
		t.Fatalf("s3 on jobs = %d, want 2 (text + images)", s3OnCount)
	}

	// 3. localoff: enqueues nothing (even beside text).
	_, localOffSrc, _ := seedCheckedReadingSource(t, pool, "localoff", "etag-3", "mkv", indexedReading, library.ImageCues{})
	seedBesideTextFile(t, pool, localOffSrc, "synthetic.eng.srt", "srt-3", "eng", 1025)
	reader.enqueueProactiveSubtitles(ctx, "localoff", localOffSrc)
	var offCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE source_id = $1`, localOffSrc).Scan(&offCount); err != nil {
		t.Fatal(err)
	}
	if offCount != 0 {
		t.Fatalf("localoff jobs = %d, want 0", offCount)
	}

	// 4. NAS with indexed MKV bitmap track: enqueues text pass ONLY, skips ImagesKey and PNG packs.
	_, nasSrc, _ := seedCheckedReadingSource(t, pool, "nas", "etag-4", "mkv", indexedReading, indexedCues)
	reader.enqueueProactiveSubtitles(ctx, "nas", nasSrc)
	rows, err = pool.Query(ctx, `SELECT key, kind FROM subtitle_jobs WHERE source_id = $1`, nasSrc)
	if err != nil {
		t.Fatal(err)
	}
	type pair struct{ Key, Kind string }
	nasJobs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[pair])
	if err != nil {
		t.Fatal(err)
	}
	wantText := subtitles.PassKey(media.Source{ID: nasSrc, ETag: "etag-4"})
	if len(nasJobs) != 1 || nasJobs[0].Key != wantText {
		t.Fatalf("nas indexed mkv jobs = %+v, want only %s", nasJobs, wantText)
	}
}

func TestChangedETagInvalidatesWatermarksAndReenqueues(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader, copies := listedFilm(t, pool, shortFilm(t), "film.mkv")
	reader.Locations[0].Kind = "disk"
	reader.Locations[0].Path = "/local"
	reader.Locations[0].ProbeFS = func(string) watch.Capability { return watch.Capability{Watchable: true} }

	job, err := reader.claimFirstRead(ctx)
	if err != nil || job == nil {
		t.Fatalf("claimFirstRead: %v %v", job, err)
	}
	found, err := reader.examine(ctx, *job)
	if err != nil {
		t.Fatal(err)
	}
	found.probe.Container = "mkv"
	found.probe.ImageCues = library.ImageCues{}
	found.probe.Tracks = append(found.probe.Tracks,
		media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
	)
	reader.finishCheck(ctx, *job, found)

	// Mark watermark done for v1 and attach a prepared beside file.
	sideKey := "film.eng.srt"
	seedBesideTextFile(t, pool, copies[0], sideKey, "srt-v1", "eng", 1025)
	run(t, pool, `UPDATE media_sources SET subtitles_prepared_etag = object_etag WHERE id = $1::uuid`, copies[0])
	run(t, pool, `UPDATE side_files SET prepared_token = checked_token, prepared_etag = (SELECT object_etag FROM media_sources WHERE id = $1::uuid) WHERE media_source_id = $1::uuid AND key = $2`, copies[0], sideKey)
	run(t, pool, `DELETE FROM subtitle_jobs`)

	// Unchanged rescan triggers zero duplicate jobs.
	reader.enqueueProactiveSubtitles(ctx, reader.Locations[0].Name, copies[0])
	var unchangedCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs`).Scan(&unchangedCount); err != nil {
		t.Fatal(err)
	}
	if unchangedCount != 0 {
		t.Fatalf("unchanged rescan enqueued %d jobs, want 0", unchangedCount)
	}

	// Simulate Scanner.writeRow updating media_sources.object_etag to etagV2
	// BEFORE Reader claims the check (so found.token == job.etag during finishCheck).
	etagV2 := found.token + "-v2"
	run(t, pool, `UPDATE media_sources SET object_etag = $2, checked_token = NULL, worker = $3, lease_expires_at = clock_timestamp() + interval '30 seconds' WHERE id = $1::uuid`,
		copies[0], etagV2, reader.Worker)
	recheckJob := *job
	recheckJob.etag = etagV2
	recheckJob.firstReading = ""
	recheckJob.recheck = false
	foundV2 := found
	foundV2.token = etagV2
	reader.finishCheck(ctx, recheckJob, foundV2)

	// Side-file prepared_etag still names v1, so both embedded text pass and
	// beside text file must be re-enqueued for v2 even though found.token == job.etag.
	var totalV2 int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs`).Scan(&totalV2); err != nil {
		t.Fatal(err)
	}
	if totalV2 != 2 {
		t.Fatalf("changed ETag (scan-first) enqueued %d jobs, want 2 (embedded + beside)", totalV2)
	}
}

func TestActiveSubtitlePreferencesIgnoresOffProfiles(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	accID := uuid.NewString()
	run(t, pool, `INSERT INTO accounts (id, issuer, subject) VALUES ($1::uuid, 'https://id.example.org', 'sub-pref')`, accID)
	run(t, pool, `INSERT INTO profiles (id, account_id, name, subtitle_mode, preferred_subtitle_language) VALUES
		($1::uuid, $4::uuid, 'Off', 'off', 'deu'),
		($2::uuid, $4::uuid, 'French', 'when-needed', 'fra'),
		($3::uuid, $4::uuid, 'Default', 'always', NULL)`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), accID)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	langs, includeDefault, err := activeSubtitlePreferences(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	if !includeDefault {
		t.Fatal("expected includeDefault=true when an active profile has no preferred language")
	}
	if len(langs) != 1 || langs[0] != "fra" {
		t.Fatalf("activeSubtitlePreferences langs = %v, want [fra] (ignoring subtitle_mode=off profile)", langs)
	}
}

// If inserting the proactive subtitle job fails transiently inside finishCheck,
// the transaction rolls back atomically so the copy stays unchecked for retry
// rather than being published without its proactive subtitle job.
func TestFinishCheckRollsBackIfProactiveEnqueueFails(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader, copies := listedFilm(t, pool, shortFilm(t), "atomic.mkv")
	reader.Locations[0].Kind = "disk"
	reader.Locations[0].Path = "/local"
	reader.Locations[0].ProbeFS = func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} }

	job, err := reader.claimFirstRead(ctx)
	if err != nil || job == nil {
		t.Fatalf("claimFirstRead: %v %v", job, err)
	}
	found, err := reader.examine(ctx, *job)
	if err != nil {
		t.Fatal(err)
	}
	found.probe.Container = "mkv"
	found.probe.ImageCues = library.ImageCues{}
	found.probe.Tracks = append(found.probe.Tracks,
		media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
	)

	run(t, pool, `CREATE FUNCTION fail_subtitle_insert() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'transient subtitle_jobs failure'; END $$`)
	run(t, pool, `CREATE TRIGGER fail_subtitle_insert_trg BEFORE INSERT ON subtitle_jobs
		FOR EACH ROW EXECUTE FUNCTION fail_subtitle_insert()`)
	reader.finishCheck(ctx, *job, found)

	var checkedToken *string
	if err := pool.QueryRow(ctx, `SELECT checked_token FROM media_sources WHERE id = $1::uuid`, copies[0]).Scan(&checkedToken); err != nil {
		t.Fatal(err)
	}
	if checkedToken != nil {
		t.Fatalf("checked_token = %q after proactive enqueue DB failure, want NULL (rolled back for retry)", *checkedToken)
	}

	// Clearing the transient fault and re-running finishCheck commits BOTH the
	// published copy and its proactive subtitle job atomically.
	run(t, pool, `DROP TRIGGER fail_subtitle_insert_trg ON subtitle_jobs`)
	run(t, pool, `DROP FUNCTION fail_subtitle_insert()`)
	run(t, pool, `UPDATE readings SET worker = $2, lease_expires_at = clock_timestamp() + interval '30 seconds' WHERE id = $1::uuid`, job.firstReading, reader.Worker)
	reader.finishCheck(ctx, *job, found)

	if err := pool.QueryRow(ctx, `SELECT checked_token FROM media_sources WHERE id = $1::uuid`, copies[0]).Scan(&checkedToken); err != nil {
		t.Fatal(err)
	}
	if checkedToken == nil || *checkedToken != found.token {
		t.Fatalf("checked_token = %v after retry, want %q", checkedToken, found.token)
	}
	var jobCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE source_id = $1`, copies[0]).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != 1 {
		t.Fatalf("expected 1 proactive subtitle job committed atomically, got %d", jobCount)
	}
}

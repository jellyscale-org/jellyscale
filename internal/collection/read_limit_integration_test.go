//go:build integration

package collection

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

func TestLimitedStorageHasOneReaderAndStillListsNewFilms(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	const key = "film.mkv"
	reader, copies := listedFilm(t, pool, peakFilm(t, ".mkv"), key)
	reader.Locations[0].ReadLimit = 1
	run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location, state, worker, lease_expires_at)
		VALUES ('subtitles/x/e/text', 'track', 'i', 's', 2, $1, 'films', 'running', 'other', now() + interval '1 hour')`, subtitlePriorityProactive)

	// Reading a new film is not one of the limited reads, and does not wait for them.
	takeEverythingDue(t, reader)
	var reading string
	if err := pool.QueryRow(ctx, "SELECT reading_id::text FROM media_sources WHERE id = $1::uuid", copies[0]).Scan(&reading); err != nil {
		t.Fatal(err)
	}
	if !holds(t, pool, "(SELECT state = 'read' FROM readings WHERE id = $1::uuid)", reading) {
		t.Fatal("a new film was not read while a pass ran on its storage")
	}

	scanAsked(t, pool, reading)
	if job, err := reader.claimScan(ctx); err != nil || job != nil {
		t.Fatalf("a scan was claimed (%+v, %v) while a subtitle pass read that storage: together they exceed the limit", job, err)
	}
	run(t, pool, `UPDATE subtitle_jobs SET state = 'done'`)
	if job, err := reader.claimScan(ctx); err != nil || job == nil {
		t.Fatalf("claim once the pass ended = %v, %v", job, err)
	}
	// And the scan now has the turn.
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		free, err := TakeReadTurn(ctx, tx, "films")
		if err == nil && free {
			t.Error("the location's turn was free while a scan read it")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// heldRead notes the size of the first read of a film's bytes and holds it there, so
// that the worker is stopped in the middle of the scan and not after it.
type heldRead struct {
	Files
	first   chan int
	release chan struct{}
}

func (s heldRead) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := s.Files.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return held{body, s}, object, nil
}

type held struct {
	io.ReadCloser
	store heldRead
}

func (h held) Read(p []byte) (int, error) {
	if len(p) > 512 { // The server's first read only sniffs the type.
		select {
		case h.store.first <- len(p):
		default:
		}
		<-h.store.release
	}
	return h.ReadCloser.Read(p)
}

func TestALimitedScanIsPacedAndStopsWithItsWorker(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	films := heldRead{Files: reader.Locations[0].Files, first: make(chan int, 1), release: make(chan struct{})}
	reader.Locations[0].Files = films
	reader.Locations[0].ReadLimit = 100_000
	job, err := reader.claimScan(context.Background())
	if err != nil || job == nil {
		t.Fatalf("claimScan: %v, %v", job, err)
	}
	running, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	release := sync.OnceFunc(func() { close(films.release) })
	go func() {
		defer close(ended)
		reader.scan(running, *job)
	}()
	t.Cleanup(func() { stop(); release(); <-ended })
	select {
	case size := <-films.first:
		// A quarter second of the limit, where an unlimited scan takes more.
		if size != 25_000 {
			t.Fatalf("the scan asked the disk for %d bytes at once, so no limit of 100000 a second holds it", size)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the scan never read the film")
	}
	stop()
	release()
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("stopping the worker waited for the limited scan")
	}
	if !holds(t, pool, "(SELECT worker IS NULL AND reason IS NULL AND attempts = 0 FROM peak_scans WHERE id = $1::uuid)", reading) {
		t.Fatal("the scan was not given back for another worker")
	}
}

func TestLimitedBackfillGoesOnWhilePeopleWatch(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader := &Reader{Pool: pool, Locations: testBackfillLocations()}
	reader.Locations[1].ReadLimit = sharedReadLimit // "nas"
	textOnly := media.Reading{
		Tracks: []media.Track{{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}},
	}
	_, localID, _ := seedCheckedReadingSource(t, pool, "local", "l-y", "mkv", textOnly, nil)
	_, nasID, _ := seedCheckedReadingSource(t, pool, "nas", "n-y", "mkv", textOnly, nil)
	run(t, pool, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, reported_at, paused)
		VALUES ($1::uuid, decode('0123456789abcdef', 'hex'), $2::uuid, $3::uuid, $4::uuid, $5::uuid, '{}'::jsonb, 0, now(), false)`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString())
	run(t, pool, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state)
		VALUES ('h', '{}', 'o', 0, 0, 1, 'queued')`)

	var cursor backfillCursor
	if _, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil {
		t.Fatal(err)
	}
	queued := func(id, etag string) bool {
		return holds(t, pool, "EXISTS (SELECT 1 FROM subtitle_jobs WHERE key = $1)", subtitles.PassKey(media.Source{ID: id, ETag: etag}))
	}
	if !queued(nasID, "n-y") {
		t.Error("nothing was prepared on limited storage while a viewer watched")
	}
	if queued(localID, "l-y") {
		t.Error("a pass with no limit was queued beside a live transcode")
	}
}

func TestACountAPlayAskedForGoesBeforeSpeculativePasses(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader, reading, _ := peakRead(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	reader.Locations[0].ReadLimit = 1
	asked := func() (asked bool) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) {
			asked, err = ScanAsked(ctx, tx, "films")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return asked
	}
	if asked() {
		t.Fatal("a count no Play asked for holds passes back")
	}
	scanAsked(t, pool, reading)
	if !asked() {
		t.Fatal("a Play asked for a count, and passes would still be claimed ahead of it")
	}
	run(t, pool, `UPDATE peak_scans SET attempts = 1, retry_at = now() + interval '1 hour'`)
	if asked() {
		t.Fatal("a count waiting for its retry holds passes back, and nothing would read")
	}
}

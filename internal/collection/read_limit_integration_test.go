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
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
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
		free, err := TakeReadTurn(ctx, tx, "films", true)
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

// playAnswered is a playback as Play leaves it, before any progress report.
func playAnswered(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	run(t, pool, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms)
		VALUES ($1::uuid, decode('0123456789abcdef', 'hex'), $2::uuid, $3::uuid, $4::uuid, $5::uuid, '{}'::jsonb, 0)`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString())
}

// sharedStorage makes the reader's location shared storage read at a byte a
// second, so that a count there runs until something stops it.
func sharedStorage(reader *Reader) *Reader {
	reader.Locations[0].Class, reader.Locations[0].ReadLimit = StorageNAS, 1
	return reader
}

func TestAnUnaskedCountHasTheOneTurnAndStopsForAPlay(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader, reading, _ := peakRead(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	sharedStorage(reader)
	job, err := reader.claimScan(ctx)
	if err != nil || job == nil || !job.eager {
		t.Fatalf("claim of a count nobody asked for = %+v, %v", job, err)
	}
	other, _, _ := peakRead(t, pool, peakFilm(t, ".mkv", "-metadata", "title=other"), "other.mkv")
	sharedStorage(other).Worker = "another"
	if second, err := other.claimScan(ctx); err != nil || second != nil {
		t.Fatalf("a second worker took a count (%+v, %v) while one read that storage", second, err)
	}

	running, stop := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		reader.scan(running, *job)
	}()
	t.Cleanup(func() { stop(); <-ended })
	playAnswered(t, pool)
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the count went on reading beside a viewer")
	}
	if stored := storedPeakOf(t, pool, reading); stored.Scan || stored.Exact == nil || *stored.Exact {
		t.Fatalf("reading holds %+v, want the count still due with no attempt counted", stored)
	}
	claim := func(while string, want bool) {
		t.Helper()
		next, err := reader.claimScan(ctx)
		if err != nil || (next != nil) != want {
			t.Fatalf("claim %s = %+v, %v, want one: %v", while, next, err, want)
		}
	}
	claim("while a viewer plays", false)
	run(t, pool, `UPDATE playbacks SET ended_at = now()`)
	claim("just after a playback ended, when it may be pressed again", false)
	run(t, pool, `UPDATE playbacks SET ended_at = now() - interval '6 minutes'`)
	claim("minutes after the last playback ended", true)
	// An app that gave up without a word leaves no end, only an old report.
	run(t, pool, `UPDATE peak_scans SET worker = NULL, lease_expires_at = NULL`)
	run(t, pool, `UPDATE playbacks SET ended_at = NULL, reported_at = now() - interval '3 minutes'`)
	claim("just after a playback went silent", false)
}

func TestACountAPlayAskedForDoesNotStopForViewers(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader, reading, _ := peakRead(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	sharedStorage(reader)
	job, err := reader.claimScan(ctx)
	if err != nil || job == nil || !job.eager {
		t.Fatalf("claim of a count nobody asked for = %+v, %v", job, err)
	}
	playAnswered(t, pool)
	needs := func(want bool) {
		t.Helper()
		if got, err := reader.viewerNeedsStorage(ctx, reading); err != nil || got != want {
			t.Fatalf("the running count has to make way: %v, %v, want %v", got, err, want)
		}
	}
	needs(true)
	scanAsked(t, pool, reading)
	needs(false)

	claim := func(want bool) {
		t.Helper()
		run(t, pool, `UPDATE peak_scans SET worker = NULL, lease_expires_at = NULL, retry_at = NULL`)
		next, err := reader.claimScan(ctx)
		if err != nil || (next != nil) != want {
			t.Fatalf("claim of an asked count while a viewer plays = %+v, %v, want one: %v", next, err, want)
		}
	}
	claim(true)
	// With no limit to spare the viewer, even an asked count waits.
	reader.Locations[0].ReadLimit = 0
	claim(false)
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

// A copy made ahead of time reads the whole film too, so it holds the turn.
func TestACopyBeingMadeHoldsALimitedLocationsTurn(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader, copies := listedFilm(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	reader.Locations[0].ReadLimit = 1
	takeEverythingDue(t, reader)
	var reading string
	if err := pool.QueryRow(ctx, "SELECT reading_id::text FROM media_sources WHERE id = $1::uuid", copies[0]).Scan(&reading); err != nil {
		t.Fatal(err)
	}
	scanAsked(t, pool, reading)
	// A job names its film in the spec without dashes.
	run(t, pool, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, helper, prepare, output_version)
		VALUES ('h', jsonb_build_object('Source', replace($1::text, '-', '')), 'prepare', 0, 0, 'running', 'other', now() + interval '1 hour', true, true, 1)`, copies[0])

	if job, err := reader.claimScan(ctx); err != nil || job != nil {
		t.Fatalf("a scan was claimed (%+v, %v) while a copy was made from that storage: together they exceed the limit", job, err)
	}
	run(t, pool, `UPDATE transcode_jobs SET state = 'queued', worker = NULL, lease_expires_at = NULL`)
	if job, err := reader.claimScan(ctx); err != nil || job != nil {
		t.Fatalf("a scan was claimed (%+v, %v) beside a copy waiting to start, which was given the turn", job, err)
	}
	// Its worker stopped before claiming it, and no worker takes it this late.
	run(t, pool, `UPDATE transcode_jobs SET created_at = now() - interval '1 minute'`)
	if job, err := reader.claimScan(ctx); err != nil || job == nil {
		t.Fatalf("claim once the queued copy expired = %v, %v", job, err)
	}
}

// scanRunning is a full scan of the library, as another worker holds one.
func scanRunning(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	run(t, pool, `INSERT INTO scans (trigger, state, worker, started_at, lease_expires_at)
		VALUES ('request', 'running', 'another', now(), now() + interval '1 hour')`)
}

func TestNoUnaskedCountStartsWhileAScanReads(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader, reading, _ := peakRead(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	claim := func(while string, want bool) {
		t.Helper()
		run(t, pool, `UPDATE peak_scans SET worker = NULL, lease_expires_at = NULL, retry_at = NULL, attempts = 0`)
		job, err := reader.claimScan(ctx)
		if err != nil || (job != nil) != want {
			t.Fatalf("claim %s = %+v, %v, want one: %v", while, job, err, want)
		}
	}
	scanRunning(t, pool)
	claim("on a local disk with no limit", true)
	reader.Locations[0].ReadLimit = 1
	claim("on limited storage while a scan reads", false)
	reader.Locations[0].Class, reader.Locations[0].ReadLimit = StorageNAS, 0
	claim("on shared storage while a scan reads", false)
	// Its worker died.
	run(t, pool, `UPDATE scans SET lease_expires_at = now() - interval '1 second'`)
	claim("once the scan's lease ran out", true)
	// It gets no answer, and its worker goes on renewing the lease.
	run(t, pool, `UPDATE scans SET lease_expires_at = now() + interval '1 hour', started_at = now() - interval '31 minutes'`)
	claim("beside a scan that has run for half an hour", true)
	run(t, pool, `UPDATE scans SET started_at = now()`)
	sharedStorage(reader)
	scanAsked(t, pool, reading)
	claim("of a count a Play asked for", true)
}

// heldCount starts a count nobody asked for, on storage limited so that it
// reads for some seconds, then a scan. The count must be held for all of
// longer. ended closes when the worker is done with the job.
func heldCount(t *testing.T, longer time.Duration) (pool *pgxpool.Pool, reading string, ended chan struct{}) {
	t.Helper()
	pool = tracedPool(t, nil)
	reader, reading, _ := peakRead(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	sharedStorage(reader)
	job, err := reader.claimScan(context.Background())
	if err != nil || job == nil || !job.eager {
		t.Fatalf("claim of a count nobody asked for = %+v, %v", job, err)
	}
	films := heldRead{Files: reader.Locations[0].Files, first: make(chan int, 1), release: make(chan struct{})}
	close(films.release) // Only the first read is waited for.
	reader.Locations[0].Files, reader.Locations[0].ReadLimit = films, max(job.size/5, 1)
	running, stop := context.WithCancel(context.Background())
	ended = make(chan struct{})
	go func() {
		defer close(ended)
		reader.scan(running, *job)
	}()
	t.Cleanup(func() { stop(); <-ended })
	select {
	case <-films.first:
	case <-time.After(30 * time.Second):
		t.Fatal("the count never read the film")
	}
	scanRunning(t, pool)
	select {
	case <-ended:
		t.Fatalf("the count ended beside a scan: %v", storedPeakOf(t, pool, reading))
	case <-time.After(longer):
	}
	return pool, reading, ended
}

func counted(t *testing.T, pool *pgxpool.Pool, reading string, ended chan struct{}) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the count stayed held")
	}
	if stored := storedPeakOf(t, pool, reading); stored.Exact == nil || !*stored.Exact {
		t.Fatalf("reading holds %+v, want the film counted by the attempt that was held", stored)
	}
}

// The scan outlasts the time a read may make no progress.
func TestAScanHoldsARunningCountWhichThenGoesOn(t *testing.T) {
	pool, reading, ended := heldCount(t, 70*time.Second)
	run(t, pool, `UPDATE scans SET state = 'finished', worker = NULL, lease_expires_at = NULL`)
	counted(t, pool, reading, ended)
}

func TestAPlayAskingForAHeldCountLetsItRun(t *testing.T) {
	pool, reading, ended := heldCount(t, 8*time.Second)
	scanAsked(t, pool, reading)
	counted(t, pool, reading, ended)
}

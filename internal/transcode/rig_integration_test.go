//go:build integration

package transcode

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/library/librarytest/storetest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/dbtest"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"

	"jellyscale/internal/testenv"
)

// These tests need a disposable database and ffmpeg; test/integration.sh
// provides both. Segments land in a real store, ffmpeg is the real thing, and
// processes are counted by reading /proc.

var (
	filmOnce sync.Once
	filmDir  string
)

func TestMain(m *testing.M) {
	if id := os.Getenv("JELLYSCALE_TEST_WORKER"); id != "" {
		workerProcess(id) // A worker of its own, for tests that kill or stop one.
		return
	}
	if id := os.Getenv("JELLYSCALE_TEST_SWEEPER"); id != "" {
		sweeperProcess(id) // A worker that sweeps once (sweep_processes_integration_test.go).
		return
	}
	if track := os.Getenv("JELLYSCALE_TEST_API_TRACK"); track != "" {
		apiProcessBody(track) // An api replica asking for a subtitle track.
		return
	}
	code := m.Run()
	if filmDir != "" {
		os.RemoveAll(filmDir)
	}
	os.Exit(code)
}

// film is a 90 second 720p clip with AAC. Tests that need ffmpeg to still be
// running when they act use slow, because how long an encode takes depends on
// the machine.
func film(t *testing.T) string {
	t.Helper()
	filmOnce.Do(func() {
		dir, err := os.MkdirTemp("", "jellyscale-film-")
		if err != nil {
			t.Fatal(err)
		}
		testenv.FFmpeg(t)
		run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24:duration=90",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=90",
			"-c:v", "libx264", "-preset", "ultrafast", "-crf", "28", "-g", "240", "-c:a", "aac", filepath.Join(dir, "film.mkv"))
		filmDir = dir
	})
	if filmDir == "" {
		t.Fatal("the film could not be made; see the first test that asked for it")
	}
	return filmDir
}

type rig struct {
	dsn        string
	pool       *pgxpool.Pool
	sources    *library.Sources
	spec       playback.Spec
	hash       string
	user       string
	segments   store.Store
	scratch    string
	storeURI   string // What workers register as their transcodeStore.
	log        *slog.Logger
	rigLog     *slog.Logger // The rig's own logger backed by logs, even if a test replaces r.log.
	logs       *logBuffer
	dumpedOnce *sync.Once
	kept       []*keptWorker
}

// dumpOnFailure logs live database rows and locks once when the test fails.
// Calling it again after a worker's stop cleanup puts it before stop in LIFO
// cleanup order, so the snapshot sees the live jobs, nodes, viewers and locks.
func (r *rig) dumpOnFailure(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { r.dumpIfFailed(t) })
}

// dumpIfFailed is also called by a worker's stop before it stops anything: a test's deferred stop runs before
// every cleanup.
func (r *rig) dumpIfFailed(t *testing.T) {
	t.Helper()
	if t.Failed() {
		r.dumpedOnce.Do(func() { dumpEngineStateOnce(t, r.pool) })
	}
}

// holdSweepTurns marks the segment and asset sweep turns taken now, so a
// worker started without an explicit SweepEvery does not sweep stores in the
// background while a test runs. Explicit Worker.Sweep calls ignore the turns.
func (r *rig) holdSweepTurns(t *testing.T) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), `INSERT INTO sweeps (name, at) VALUES ('segments', now()), ('assets', now())
		ON CONFLICT (name) DO UPDATE SET at = now()`); err != nil {
		t.Fatalf("holding sweep turns: %s", sqlError(err))
	}
}

// awaitHeartbeats returns once every job running now has had n heartbeats of production timing dealt with, or
// has finished. A put renews a lease too, so one renewal proves nothing. But a job's keeper is one goroutine whose
// heartbeat falls due within a heartbeat from now, so a renewal Postgres made n+1 heartbeats from now or later
// (lease_expires_at less the lease; a claim's longer lease reads as the future) follows n heartbeats whose
// answers it has acted on. It fails the test if one of the jobs is cancelled or fails, or none is left running.
func (r *rig) awaitHeartbeats(t *testing.T, n int) {
	t.Helper()
	var since time.Time
	var watched []int64
	if err := r.pool.QueryRow(context.Background(), "SELECT now(), array_agg(id) FROM transcode_jobs WHERE state = 'running'").Scan(&since, &watched); err != nil {
		t.Fatal(sqlError(err))
	}
	if len(watched) == 0 {
		t.Fatal("no running job to observe heartbeats of")
	}
	after := since.Add(time.Duration(n+1) * liveTiming("heartbeat"))
	var running int
	waitFor(t, "heartbeats of every running job", time.Minute, func() bool {
		var waiting int
		var ended []int64
		err := r.pool.QueryRow(context.Background(), `SELECT
				count(*) FILTER (WHERE state = 'running'),
				count(*) FILTER (WHERE state = 'running' AND lease_expires_at - make_interval(secs => $2) NOT BETWEEN $3 AND now()),
				array_agg(id) FILTER (WHERE state IN ('cancelled', 'failed'))
			FROM transcode_jobs WHERE id = ANY($1)`, watched, defaultLease.Seconds(), after).Scan(&running, &waiting, &ended)
		if err != nil {
			t.Fatal(sqlError(err))
		}
		if len(ended) > 0 {
			t.Fatalf("jobs %v were ended while their heartbeats were awaited: %+v", ended, r.jobsOf(t, r.hash))
		}
		return waiting == 0
	})
	if running == 0 {
		t.Fatalf("none of jobs %v lived through %d heartbeats", watched, n)
	}
}

// keptWorker is a worker the rig started, which fresh ends and starts again around the truncate that forgets the
// nodes: a TRUNCATE under a live worker meets its writes, and a worker whose row is forgotten takes itself for dead
type keptWorker struct {
	start func() (stop func())
	stop  func() // Of the worker that runs.
	ended bool   // The test stopped it, for good.
}

// keep starts a worker and returns the stop that ends it for good, whichever start of it is running.
func (r *rig) keep(start func() (stop func())) (stop func()) {
	w := &keptWorker{start: start, stop: start()}
	r.kept = append(r.kept, w)
	return func() {
		w.ended = true
		w.stop()
	}
}

// whileWorkersAreStopped runs forget with every worker the test has not stopped ended, and starts them again.
func (r *rig) whileWorkersAreStopped(forget func()) {
	for _, w := range r.kept {
		if !w.ended {
			w.stop()
		}
	}
	forget()
	for _, w := range r.kept {
		if !w.ended {
			w.stop = w.start()
		}
	}
}

// sharedState is what outlives a test's rows in the database: the user triggers
// and functions, and the settings of the database itself.
func sharedState(t *testing.T, pool *pgxpool.Pool) map[string]bool {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT 'trigger ' || tgname || ' on ' || tgrelid::regclass FROM pg_trigger WHERE NOT tgisinternal
		UNION ALL SELECT 'function ' || oid::regprocedure FROM pg_proc WHERE pronamespace = 'public'::regnamespace
		UNION ALL SELECT 'setting ' || unnest(setconfig) FROM pg_db_role_setting
			WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database())`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var what string
		if err := rows.Scan(&what); err != nil {
			t.Fatal(err)
		}
		found[what] = true
	}
	return found
}

func newRig(t *testing.T, segments store.Store) *rig {
	t.Helper()
	testenv.FFmpeg(t)
	// D-070: whether a worker's job runs beside an extraction of its own is read from a count that is process-wide
	// (mediatool.Extracting: a tool that runs, or ended within the speed window), and a CI process runs about a hundred tests in
	// sequence, so a tool an earlier test left running or ended just now would make this test's job count as beside one
	// (a lone worker's job is then also counted as own_extraction). Every rig starts from a quiet process: at most the window
	// of the last tool's end. The wait bounds a hang.
	waitFor(t, "the tools of earlier tests in this process to have ended and the speed window to have passed", time.Minute, func() bool {
		return !mediatool.Extracting(speedWindow * time.Second)
	})
	dsn := testenv.DatabaseURL(t)
	testenv.NoStrays(t, dsn) // First, so it runs after every cleanup of the rig's workers and of the test.
	dir := film(t)
	pool, err := dbtest.OpenDSN(context.Background(), dsn)
	if err != nil {
		t.Fatal(sqlError(err))
	}
	t.Cleanup(pool.Close)
	// The rig only truncates tables, so what a test makes besides rows stays for every
	// test after it: the guard fails the one that leaves it.
	before := sharedState(t, pool)
	t.Cleanup(func() {
		after := sharedState(t, pool)
		for what := range after {
			if !before[what] {
				t.Errorf("the test left %s in the database", what)
			}
		}
	})
	logs := &logBuffer{}
	// To stderr as well, so that a test that hangs, and runs no cleanup, still printed its workers' lines.
	rigLog := slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, logs), nil))
	r := &rig{dsn: dsn, pool: pool, sources: &library.Sources{Pool: pool}, scratch: t.TempDir(),
		log: rigLog, rigLog: rigLog, logs: logs, dumpedOnce: &sync.Once{}}
	t.Cleanup(func() {
		if text := r.logs.String(); t.Failed() && text != "" {
			t.Logf("rig worker logs:\n%s", text)
		}
	})
	r.dumpOnFailure(t)
	if segments == nil {
		segments = store.NewPosix(t.TempDir())
	}
	r.segments = segments
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatalf("%s: %s", sql, sqlError(err))
		}
	}
	exec("TRUNCATE items, media_sources, readings, side_files, scans, scan_notes, transcode_jobs, transcode_viewers, transcode_nodes, transcode_reaper, subtitle_jobs, chapter_images, sweeps, sweep_evictions CASCADE")
	item := uuid.NewString()
	r.user = uuid.NewString()
	r.setMade(t, "file://"+dir)
	exec(`INSERT INTO items (id) VALUES ($1)`, item)
	made, err := store.NewPosix(dir).Stat(context.Background(), "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO media_sources (id, item_id, location, store_key, size, object_etag)
		VALUES ($1, $1, $4, 'film.mkv', $2, $3)`, item, made.Size, made.ETag, "file://"+dir)
	readingID := uuid.NewString()
	exec(`INSERT INTO readings (id, kind, media_source_id, token, state, container, length_ms, tracks)
		VALUES ($1, 'video', $2, $3, 'read', 'mkv', 90000, '{}')`, readingID, item, made.ETag)
	exec(`UPDATE media_sources SET reading_id = $2, checked_token = object_etag WHERE id = $1`, item, readingID)
	r.spec = playback.Spec{Item: db.CompactID(item), Source: db.CompactID(item), ETag: made.ETag, AudioIndex: 1,
		VideoBitrate: 1_500_000, AudioBitrate: 128_000, Width: 1280, Height: 720}
	r.hash = r.spec.Hash()
	return r
}

// addFilm adds another checked copy of the rig's film, with the reading a scan
// would have stored for it.
func (testRig *rig) addFilm(test *testing.T, id string, made store.Object, reading media.Reading, chapters []byte) {
	test.Helper()
	testRig.exec(test, `INSERT INTO items (id) VALUES ($1)`, id)
	testRig.exec(test, `INSERT INTO media_sources (id, item_id, location, store_key, size, object_etag)
		VALUES ($1, $1, (SELECT location FROM media_sources LIMIT 1), 'film.mkv', $2, $3)`, id, made.Size, made.ETag)
	readingID := uuid.NewString()
	testRig.exec(test, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, chapters)
		VALUES ($1, 'video', $2, $3, 'read', 'mkv', $4, $5)`, readingID, id, made.ETag, reading, chapters)
	testRig.exec(test, `UPDATE media_sources SET reading_id = $2, checked_token = object_etag WHERE id = $1`, id, readingID)
}

// updateReadings changes stored facts as the tests' former unfiltered
// media_sources updates did.
func (testRig *rig) updateReadings(test *testing.T, assignment string, args ...any) {
	test.Helper()
	testRig.exec(test, "UPDATE readings SET "+assignment, args...)
}

// setMade names the location for what the rig's workers make, those in
// processes of their own included.
func (testRig *rig) setMade(test *testing.T, uri string) {
	test.Helper()
	testRig.sources.Made = uri
	test.Setenv("JELLYSCALE_TEST_MADE", uri)
}

// filmVersion is the size and version of film.mkv, for a row a test adds for it.
func filmVersion(test *testing.T) store.Object {
	test.Helper()
	found, err := store.NewPosix(film(test)).Stat(context.Background(), "film.mkv")
	if err != nil {
		test.Fatal(err)
	}
	return found
}

// restat records the size and version the rig's film has now where the rows say
// it is, as a scan would, and makes the rig's spec that version's.
func (testRig *rig) restat(test *testing.T) {
	test.Helper()
	films, err := storetest.Open(testRig.stringOf(test, "SELECT location FROM media_sources"))
	if err != nil {
		test.Fatal(err)
	}
	testRig.restatFrom(test, films)
}

// restatFrom is restat for a film the test's workers read from films.
func (testRig *rig) restatFrom(test *testing.T, films store.Store) {
	test.Helper()
	var key string
	if err := testRig.pool.QueryRow(context.Background(), "SELECT store_key FROM media_sources WHERE id = $1::uuid", testRig.spec.Source).Scan(&key); err != nil {
		test.Fatal(err)
	}
	found, err := films.Stat(context.Background(), key)
	if err != nil {
		test.Fatal(err)
	}
	if _, err := testRig.pool.Exec(context.Background(), "UPDATE media_sources SET size = $2, object_etag = $3, checked_token = $3 WHERE id = $1::uuid", testRig.spec.Source, found.Size, found.ETag); err != nil {
		test.Fatal(err)
	}
	testRig.updateReadings(test, "token = $1 WHERE id = (SELECT reading_id FROM media_sources WHERE id = $2::uuid)", found.ETag, testRig.spec.Source)
	testRig.spec.ETag = found.ETag
	testRig.hash = testRig.spec.Hash()
}

// refile makes the rig's film, in the film directory, a new version: the same
// bytes written at a later time.
func (testRig *rig) refile(test *testing.T) {
	test.Helper()
	path := filepath.Join(film(test), testRig.stringOf(test, "SELECT store_key FROM media_sources"))
	info, err := os.Stat(path)
	if err != nil {
		test.Fatal(err)
	}
	later := info.ModTime().Add(time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		test.Fatal(err)
	}
	testRig.restat(test)
}

// jobs is one stream replica: its own pool, as in production.
func (r *rig) jobs(t *testing.T) *Jobs {
	t.Helper()
	pool, err := dbtest.OpenDSN(context.Background(), r.dsn)
	if err != nil {
		t.Fatal(sqlError(err))
	}
	t.Cleanup(pool.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hub := &Hub{Pool: pool, Log: r.log}
	go hub.Run(ctx)
	return &Jobs{Pool: pool, Segments: r.segments, Hub: hub, QueueTimeout: 5 * time.Second, WaitTimeout: 60 * time.Second}
}

// worker runs a worker until the test ends. Cancelling the returned function
// stops it and waits for its ffmpeg to be gone.
func (r *rig) worker(t *testing.T, change func(*Worker)) (stop func()) {
	t.Helper()
	return r.keep(func() func() { return r.startWorker(t, change) })
}

func (r *rig) startWorker(t *testing.T, change func(*Worker)) (stop func()) {
	t.Helper()
	id := uuid.NewString()
	// Each worker's sessions carry a name of their own, unless the test named them, so that its stop can wait for
	// exactly them (sessionsEnded).
	dsn, app := r.dsn, applicationNameOf(t, r.dsn)
	if app == "" {
		app = "rig-worker-" + id
		dsn = withApplicationName(t, r.dsn, app)
	}
	pool, err := dbtest.OpenDSN(context.Background(), dsn)
	if err != nil {
		t.Fatal(sqlError(err))
	}
	var media storetest.Cache
	// Lease and Heartbeat stay zero so the worker runs at production timings (10 s and 3 s).
	w := &Worker{ID: id, Pool: pool, Sources: &library.Sources{Pool: pool, Made: r.sources.Made}, ChapterImages: true, Segments: r.segments, Log: r.log, Media: media.Open,
		Scratch: r.scratch, Slots: 2, Idle: 60 * time.Second,
		// A whole film's lead, so a job runs to the end unless a test bounds it.
		Lead: time.Hour,
		// D-064: what a worker counts is the lesser of the CPUs it may use and its ceiling, and it learns from its
		// jobs. The rig's workers have a kernel of their own that shows 64 idle CPUs, so that a test's declared figure is the
		// figure on any host and no sample moves it; the checks of learning set theirs.
		Kernel: &fakeKernel{cpus: 64}}
	// A job costing more cores than the two (a 4K AV1 fallback costs 2.4) is refused by a worker that declares fewer.
	if r.spec.Item != "" {
		if cost := r.spec.Cost(); cost > float64(w.Slots) {
			w.Slots = int(math.Ceil(cost))
		}
	}
	if change != nil {
		change(w)
	}
	if w.Log == nil {
		w.Log = r.rigLog
	} else if w.Log != r.rigLog {
		w.Log = slog.New(teeHandler{first: w.Log.Handler(), second: r.rigLog.Handler()})
	}
	// Background store sweeping stays off unless the test asked for a sweep period.
	if w.SweepEvery == 0 {
		w.SweepEvery = 24 * time.Hour
		r.holdSweepTurns(t)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.Hub = &Hub{Pool: pool, Log: w.Log}
	go w.Hub.Run(ctx)
	done := make(chan struct{})
	go func() {
		var registered sync.WaitGroup
		registered.Add(1)
		go func() {
			defer registered.Done()
			// A test that sets a heartbeat registers at it.
			w.Present(ctx, "worker", r.storeURI, w.heartbeat())
		}()
		subtitlesDone := make(chan struct{})
		go func() {
			w.RunSubtitles(ctx)
			close(subtitlesDone)
		}()
		chaptersDone := make(chan struct{})
		go func() {
			w.RunChapterImages(ctx)
			close(chaptersDone)
		}()
		w.Run(ctx)
		<-subtitlesDone
		<-chaptersDone
		registered.Wait()
		close(done)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			r.dumpIfFailed(t)
			cancel()
			<-done
			pool.Close()
			// A statement whose context was cancelled can still be running in Postgres after the pool is closed: the
			// cancel request reaches the server later. The worker is stopped when none of its sessions still works.
			sessionsEnded(t, r.dsn, app)
		})
	}
	t.Cleanup(stop)
	r.dumpOnFailure(t)
	// Registration runs beside the worker, and a slow commit on a loaded machine
	// delays it by a heartbeat or more; a test that asks for a slot before then
	// finds no worker at all (TestAFailedHelperDoesNotFailTheViewer in CI).
	waitFor(t, "worker "+w.ID+" to register", 30*time.Second, func() bool { return r.locked(w.ID) })
	return stop
}

// slow makes ffmpeg read its input at the speed of the film, so a job takes as
// long as the film plays and is still running when a test ends it. Without
// this, a fast machine finishes the encode before the test acts, and a test of
// stopping ffmpeg would pass because ffmpeg stopped itself.
func slow(t *testing.T) {
	t.Helper()
	film(t) // Made at full speed, before the shim is in the way.
	real := testenv.FFmpeg(t)
	dir := t.TempDir()
	script := "#!/bin/sh\nexec " + real + " -re \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func (r *rig) viewer(psid string) Viewer {
	return Viewer{PlaySessionID: psid, DeviceID: "device", UserID: r.user}
}

// fetch asks for a segment as a viewer and returns its bytes.
func (r *rig) fetch(t *testing.T, j *Jobs, psid string, n int) ([]byte, error) {
	t.Helper()
	return r.fetchAt(t, j, psid, n, 0)
}

// fetchAt is fetch for a client whose playlist says it starts at segment
// startAt, which matters to the init segment.
func (r *rig) fetchAt(t *testing.T, j *Jobs, psid string, n, startAt int) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := j.Watch(ctx, r.viewer(psid), r.hash, n); err != nil {
		return nil, err
	}
	return bytesOf(j.Segment(ctx, r.spec, r.hash, r.viewer(psid), n, startAt))
}

func (r *rig) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %s", sql, sqlError(err))
	}
	return n
}

// ffmpegProcesses lists the running ffmpeg command lines that write into the
// rig's scratch directory.
func (r *rig) ffmpegProcesses() []string {
	entries, _ := os.ReadDir("/proc")
	var found []string
	for _, entry := range entries {
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if filepath.Base(args[0]) == "ffmpeg" && strings.Contains(string(raw), r.scratch) {
			found = append(found, strings.Join(args, " "))
		}
	}
	return found
}

func waitFor(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// segmentStart reports which segment a running ffmpeg was started at.
func segmentStart(cmdline string) string {
	fields := strings.Fields(cmdline)
	for i, f := range fields {
		if f == "-start_number" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

// s3Segments returns a segment store on each S3 target test/integration.sh set up.
func s3Segments(t *testing.T) map[string]store.Store {
	t.Helper()
	stores := map[string]store.Store{}
	for _, entry := range testenv.S3(t) {
		name, uri, _ := strings.Cut(entry, "=")
		if uri == "" {
			continue
		}
		parsed, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		query := parsed.Query()
		t.Setenv("JELLYSCALE_S3_ACCESS_KEY", query.Get("key"))
		t.Setenv("JELLYSCALE_S3_SECRET_KEY", query.Get("secret"))
		query.Del("key")
		query.Del("secret")
		parsed.RawQuery = query.Encode()
		parsed.Path = "/segments-" + uuid.NewString()
		opened, err := storetest.Open(parsed.String())
		if err != nil {
			t.Fatal(err)
		}
		stores[name] = opened
	}
	return stores
}

func isMP4Segment(data []byte) bool {
	return len(data) > 1000 && bytes.Contains(data[:16], []byte("styp"))
}

// applicationNameOf is the application_name a DSN gives its sessions, or "".
func applicationNameOf(t testing.TB, dsn string) string {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.RuntimeParams["application_name"]
}

// sessionsEnded waits until no session named app is running a statement or holding a transaction, and fails the
// test if one still is after 30 seconds.
func sessionsEnded(t testing.TB, dsn, app string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, withApplicationName(t, dsn, "rig-stop"))
	if err != nil {
		t.Errorf("checking that %s's sessions ended: %v", app, err)
		return
	}
	defer conn.Close(context.Background())
	for {
		var working int
		err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE application_name = $1
			AND state IN ('active', 'idle in transaction', 'idle in transaction (aborted)')`, app).Scan(&working)
		if err != nil {
			t.Errorf("%s still had a session working in Postgres when its worker was stopped: %v", app, err)
			return
		}
		if working == 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Errorf("%s still had %d sessions working in Postgres 30 s after its worker was stopped", app, working)
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

//go:build integration

package transcode

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"

	"jellyscale/internal/testenv"
)

// logBuffer is a log destination that goroutines can share.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *logBuffer) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// A job nobody took in the queue timeout is dead: PlaybackInfo must stop
// offering the transcode it stands for, and a worker that turns up later must
// not start ffmpeg for a viewer who left long ago.
func TestStaleQueuedJobsAreDead(t *testing.T) {
	r := newRig(t, nil)
	j := r.jobs(t)
	ctx := context.Background()
	if _, _, err := j.ensure(ctx, r.spec, r.hash, psid(0), 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, "INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, slots) VALUES (1099511627776, 1099511627776, 'gone', 2)"); err != nil {
		t.Fatal(err)
	}
	if got, err := j.LookAt(ctx, r.spec, -1, "", ""); err != nil || got.Text != "" {
		t.Fatalf("a fresh queued job is joined: %q %v", got.Text, err)
	}
	if _, err := r.pool.Exec(ctx, "DELETE FROM transcode_nodes; UPDATE transcode_jobs SET created_at = now() - interval '5 minutes'"); err != nil {
		t.Fatal(err)
	}
	if got, err := j.LookAt(ctx, r.spec, -1, "", ""); err != nil || !strings.Contains(got.Text, "no transcode worker") {
		t.Fatalf("a queued job nobody took for minutes still counts as live: %q %v", got.Text, err)
	}

	// A worker returning to a queue with a stale job in it doesn't start it.
	if _, err := r.pool.Exec(ctx, "UPDATE transcode_jobs SET state = 'queued', created_at = now() - interval '5 minutes'"); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Pool: r.pool, ID: "w"}
	if _, ok, err := w.claim(ctx); err != nil || ok {
		t.Fatalf("a worker claimed a job that waited minutes: %v %v", ok, err)
	}
}

// Workers at capacity are busy, not missing, and the error says so.
func TestFullWorkersAreBusyNotMissing(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.insertNode(t, "w", 1, playback.OutputVersion)
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, lease_expires_at, worker, output_version)
		VALUES ('other', '{}', 'o', 0, 0, 'running', now() + interval '1 minute', 'w', `+strconv.Itoa(playback.OutputVersion)+`)`); err != nil {
		t.Fatal(err)
	}
	j := r.jobs(t)
	j.QueueTimeout = time.Second
	if got, _ := j.LookAt(ctx, r.spec, -1, "", ""); !strings.Contains(got.Text, "cores are short") {
		t.Fatalf("refusal: %q", got.Text)
	}
	if _, err := r.fetch(t, j, psid(0), 0); !errors.Is(err, ErrBusy) {
		t.Fatalf("got %v", err)
	}
	if state := mustScalar(t, r, "SELECT state FROM transcode_jobs WHERE spec_hash = '"+r.hash+"'"); state != "cancelled" {
		t.Fatalf("the job the viewer gave up on is %s, and a worker would still start it", state)
	}
}

// Stores that differ between registered nodes are named, and a spec that
// already has a live job is offered anyway, since a viewer joins it.
func TestStoreMismatchIsFoundInTheNodes(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	j := r.jobs(t)
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, slots, output_version, memory_budget, scratch_budget) VALUES
		('w', 'worker', 'file:///var/segments', 2, $1, 1099511627776, 1099511627776), ('a', 'api', 's3://bucket/segments', 0, $1, 0, 0)`, playback.OutputVersion); err != nil {
		t.Fatal(err)
	}
	got, err := j.LookAt(ctx, r.spec, -1, "", "")
	if err != nil || !strings.Contains(got.Text, "file:///var/segments") || !strings.Contains(got.Text, "s3://bucket/segments") ||
		!strings.Contains(got.Text, "api") || !strings.Contains(got.Text, "worker") {
		t.Fatalf("got %q %v", got.Text, err)
	}
	if _, _, err := j.ensure(ctx, r.spec, r.hash, psid(0), 0, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := j.LookAt(ctx, r.spec, -1, "", ""); err != nil || got.Text != "" {
		t.Fatalf("a live job is joined whatever the stores say: %q %v", got.Text, err)
	}
	// One store everywhere is fine.
	if _, err := r.pool.Exec(ctx, "UPDATE transcode_nodes SET store = 'file:///var/segments'; TRUNCATE transcode_jobs"); err != nil {
		t.Fatal(err)
	}
	if got, err := j.LookAt(ctx, r.spec, -1, "", ""); err != nil || got.Text != "" {
		t.Fatalf("matching stores: %q %v", got.Text, err)
	}
	// A worker with no store only extracts subtitles, and shares no segments.
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, slots) VALUES (1099511627776, 1099511627776, 'sub', 'worker', '', 0)`); err != nil {
		t.Fatal(err)
	}
	if got, err := j.LookAt(ctx, r.spec, -1, "", ""); err != nil || got.Text != "" {
		t.Fatalf("a subtitle-only worker refused transcodes: %q %v", got.Text, err)
	}
}

// Seeking back before the point a resume started at needs a job there.
func TestSeekBackBeforeTheResumePoint(t *testing.T) {
	slow(t)
	r := newRig(t, nil)
	r.worker(t, nil)
	j := r.jobs(t)
	if _, err := r.fetchAt(t, j, psid(0), 12, 12); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if body, err := r.fetchAt(t, j, psid(0), 3, 12); err != nil || !isMP4Segment(body) {
		t.Fatalf("segment 3 after a resume at 12: %d bytes, %v", len(body), err)
	}
	if time.Since(began) > 20*time.Second {
		t.Fatalf("took %v", time.Since(began))
	}
}

// jellyfin-web asks for the new stream before it deletes the old one, and a
// viewer must not be refused for the cores their own stream is about to free.
func TestChangingStreamIsNotRefusedByTheViewersOwnJob(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.insertNode(t, "w", 1, playback.OutputVersion)
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, lease_expires_at, worker, output_version)
		VALUES ('other', '{}', 'old', 0, 0, 'running', now() + interval '1 minute', 'w', `+strconv.Itoa(playback.OutputVersion)+`)`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id)
		VALUES ('old', 'other', $1, 'device')`, r.user); err != nil {
		t.Fatal(err)
	}
	j := r.jobs(t)
	if got, err := j.LookAt(ctx, r.spec, -1, r.user, "device"); err != nil || got.Text != "" {
		t.Fatalf("the viewer's own job fills the only slot: %q %v", got.Text, err)
	}
	if got, _ := j.LookAt(ctx, r.spec, -1, r.user, "another device"); !strings.Contains(got.Text, "cores are short") {
		t.Fatalf("someone else's job isn't busy: %q", got.Text)
	}
	// Stopping frees the slot at once, not at the job's next heartbeat.
	if err := j.Stop(ctx, r.user, "old", "", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := j.LookAt(ctx, r.spec, -1, r.user, "another device"); got.Text != "" {
		t.Fatalf("a stopped viewer's job still holds the slot: %q", got.Text)
	}
}

// ffmpeg that hangs holds its lease for as long as the worker lives, so the
// worker has to stop the job itself, and the viewer gets an answer. A tool that
// stands still is a stall that nothing says is the film's: the viewer who waited
// is given one fresh job, which stands still at the same place, ends as nobody's
// fault and is not made again, and the spec is refused for failureMemory as the
// last attempt.
func TestHungFFmpegFailsTheJob(t *testing.T) {
	testenv.FFmpeg(t)
	film(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := newRig(t, nil)
	r.worker(t, func(w *Worker) { w.Stall = time.Second })
	j := r.jobs(t)
	began := time.Now()
	_, err := r.fetch(t, j, psid(0), 0)
	var failed FailedError
	if !errors.As(err, &failed) || !strings.Contains(failed.Reason, "no segment") {
		t.Fatalf("got %v", err)
	}
	if time.Since(began) > 30*time.Second {
		t.Fatalf("took %v", time.Since(began))
	}
	if got, err := j.LookAt(context.Background(), r.spec, -1, "", ""); err != nil || !strings.Contains(got.Text, "the last attempt failed") {
		t.Errorf("the spec is offered again after its job stalled: %q, %v", got.Text, err)
	}
	if jobs := r.count(t, "SELECT count(*) FROM transcode_jobs"); jobs != 2 {
		t.Errorf("%d jobs ran, want the stalled one and the one made for the request that waited", jobs)
	}
	if first := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed' AND fault = 'worker' AND again"); first != 1 {
		t.Errorf("%d jobs ended as the worker's fault to be made again, want the first stall", first)
	}
	if faults := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed' AND fault IS NULL AND NOT again"); faults != 1 {
		t.Errorf("%d jobs ended as nobody's fault with no fresh job, want the second stall", faults)
	}
}

// The init segment is asked for before the first media segment, and comes
// with any job, so a resume's init request starts the job at the resume point
// and not one at 0 that the media request would replace.
func TestInitSegmentOfAResumeStartsNoJobAtZero(t *testing.T) {
	slow(t)
	r := newRig(t, nil)
	r.worker(t, nil)
	j := r.jobs(t)
	init, err := r.fetchAt(t, j, psid(0), -1, 12)
	if err != nil || !bytes.Contains(init[:32], []byte("ftyp")) {
		t.Fatalf("init: %d bytes, %v", len(init), err)
	}
	if _, err := r.fetchAt(t, j, psid(0), 12, 12); err != nil {
		t.Fatal(err)
	}
	if jobs := r.count(t, "SELECT count(*) FROM transcode_jobs"); jobs != 1 {
		t.Fatalf("%d jobs, want the one at the resume point", jobs)
	}
	if start := r.count(t, "SELECT start_segment FROM transcode_jobs"); start != 12 {
		t.Fatalf("the job started at %d", start)
	}
}

// A seek that lands in another viewer's job drops the viewer's own earlier job.
func TestSeekJoiningAnothersJobEndsTheOwn(t *testing.T) {
	slow(t)
	r := newRig(t, nil)
	var logs logBuffer
	r.worker(t, func(w *Worker) { w.Log = logs.logger() })
	j := r.jobs(t)
	if _, err := r.fetch(t, j, psid(0), 0); err != nil { // Viewer A, from the start.
		t.Fatal(err)
	}
	if _, err := r.fetch(t, j, psid(1), 10); err != nil { // Viewer B, somewhere else.
		t.Fatal(err)
	}
	if _, err := r.fetch(t, j, psid(0), 11); err != nil { // A seeks into B's job.
		t.Fatal(err)
	}
	waitFor(t, "A's earlier ffmpeg to exit", 10*time.Second, func() bool {
		procs := r.ffmpegProcesses()
		// B's job is at 10, or in the chunk after the one that began there.
		return len(procs) == 1 && (segmentStart(procs[0]) == "10" || segmentStart(procs[0]) == "12")
	})
	if jobs := r.count(t, "SELECT count(*) FROM transcode_jobs"); jobs != 2 {
		t.Fatalf("%d jobs", jobs)
	}
	waitFor(t, "the log to say why", 5*time.Second, func() bool { return strings.Contains(logs.String(), "a newer job replaced") })
	if strings.Contains(logs.String(), "lease lost") {
		t.Fatalf("a replaced job is logged as a lost lease:\n%s", logs.String())
	}
}

// A worker cut short by shutdown records its job as interrupted, not done or
// failed, and a viewer's request starts it again at once.
func TestShutdownInterruptsRatherThanFinishesOrFails(t *testing.T) {
	slow(t)
	r := newRig(t, nil)
	stop := r.worker(t, nil)
	j := r.jobs(t)
	if _, err := r.fetch(t, j, psid(0), 0); err != nil {
		t.Fatal(err)
	}
	stop()
	if state := mustScalar(t, r, "SELECT state FROM transcode_jobs"); state != "cancelled" {
		t.Fatalf("a job cut short by shutdown is %s", state)
	}
	if got, err := j.LookAt(context.Background(), r.spec, -1, "", ""); err != nil || strings.Contains(got.Text, "failed") {
		t.Fatalf("shutdown counts as a failure: %q %v", got.Text, err)
	}
	r.worker(t, nil)
	if body, err := r.fetch(t, j, psid(0), 1); err != nil || !isMP4Segment(body) {
		t.Fatalf("restart after shutdown: %d bytes, %v", len(body), err)
	}
}

// Shutdown while a job is still starting must not read as a failure either.
func TestShutdownDuringStartupIsNotAFailure(t *testing.T) {
	r := newRig(t, nil)
	started, release := make(chan struct{}), make(chan struct{})
	var startOnce, releaseOnce sync.Once
	var wid string
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	stop := r.worker(t, func(w *Worker) {
		wid = w.ID
		// Keep the background asset sweep and chapter queueing off w.Media so started fires only when the job opens its film.
		w.NoAssetSweep, w.ChapterLocations = true, nil
		w.Media = func(string) (store.Store, error) {
			startOnce.Do(func() { close(started) })
			<-release
			return nil, errors.New("late failure")
		}
	})
	fetchCtx, cancelFetch := context.WithCancel(context.Background())
	fetchDone := make(chan struct{})
	j := r.jobs(t)
	go func() {
		defer close(fetchDone)
		if err := j.Watch(fetchCtx, r.viewer(psid(0)), r.hash, 0); err == nil {
			_, _ = bytesOf(j.Segment(fetchCtx, r.spec, r.hash, r.viewer(psid(0)), 0, 0))
		}
	}()
	t.Cleanup(func() {
		cancelFetch()
		<-fetchDone
	})
	<-started
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	// Wait until shutdown has cancelled the worker's context and released its liveness lock before unblocking w.Media.
	waitFor(t, "worker shutdown to begin", 5*time.Second, func() bool { return !r.locked(wid) })
	releaseOnce.Do(func() { close(release) })
	<-done
	cancelFetch()
	<-fetchDone
	// The still-waiting fetch may have queued a replacement by now. The job
	// that was starting is the first one; that is the one shutdown must have
	// cancelled, not failed. An unqualified read can return either row.
	starting := mustScalar(t, r, "SELECT min(id)::text FROM transcode_jobs WHERE spec_hash = '"+r.hash+"'")
	if state := mustScalar(t, r, "SELECT state FROM transcode_jobs WHERE id = "+starting); state != "cancelled" {
		t.Fatalf("a job cut short while starting is %s", state)
	}
}

// A crashed worker leaves its folder and its jobs' behind; the next one clears
// them, but not the folder of another worker on the same host that lives,
// however long ago that was touched, since workers share the scratch folder.
func TestWorkerClearsScratchLeftByACrash(t *testing.T) {
	r := newRig(t, nil)
	made := func(name string) string {
		dir := filepath.Join(r.scratch, name)
		if err := os.MkdirAll(filepath.Join(dir, "job-1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "job-1", "0.m4s"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-10 * time.Minute)
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	crashed, live := made("worker-crashed"), made("worker-live")
	// The living worker's lock, which the kernel would let go were it killed.
	lock, err := os.Open(live)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	r.worker(t, nil)
	waitFor(t, "the old directory to go", 5*time.Second, func() bool {
		_, err := os.Stat(crashed)
		return os.IsNotExist(err)
	})
	if _, err := os.Stat(filepath.Join(live, "job-1")); err != nil {
		t.Fatalf("another worker's job directory was removed: %v", err)
	}
}

// A client that asks again after a failure, as a browser does when it gives up
// on a request, gets the failure again for a while rather than a new ffmpeg
// every time. PlaybackInfo's memory runs from when the job ended, not began.
func TestRecentFailureIsNotRestartedByAnotherRequest(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, "INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, slots) VALUES (1099511627776, 1099511627776, 'w', 2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, error, created_at, ended_at, output_version)
		VALUES ($1, '{}', 'o', 0, 0, 'failed', 'ffmpeg made no segment', now() - interval '5 minutes', now(), `+strconv.Itoa(playback.OutputVersion)+`)`, r.hash); err != nil {
		t.Fatal(err)
	}
	j := r.jobs(t)
	if got, _ := j.LookAt(ctx, r.spec, -1, "", ""); !strings.Contains(got.Text, "no segment") {
		t.Fatalf("a job that ran for minutes and failed just now is forgotten: %q", got.Text)
	}
	var failed FailedError
	if _, err := r.fetch(t, j, psid(0), 0); !errors.As(err, &failed) || !strings.Contains(failed.Reason, "no segment") {
		t.Fatalf("got %v", err)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'queued'"); n != 0 {
		t.Fatalf("%d jobs started again", n)
	}
}

// A viewer who seeks replaces their own earlier job, but not one that another
// viewer joined: that viewer's next segment is still coming from it.
func TestSeekLeavesAJobAnotherViewerJoined(t *testing.T) {
	r := newRig(t, nil)
	j := r.jobs(t)
	ctx := context.Background()
	ensure := func(session string, n int) int64 {
		t.Helper()
		if err := j.Watch(ctx, r.viewer(session), r.hash, -1); err != nil {
			t.Fatal(err)
		}
		id, _, err := j.ensure(ctx, r.spec, r.hash, session, n, n)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := ensure(psid(0), 0)
	if joined := ensure(psid(1), 1); joined != first {
		t.Fatalf("the second viewer started job %d instead of joining %d", joined, first)
	}
	far := ensure(psid(0), 12) // The first viewer seeks.
	if far == first {
		t.Fatal("a seek past the job joined it")
	}
	if state := mustScalar(t, r, "SELECT state FROM transcode_jobs WHERE id = "+strconv.FormatInt(first, 10)); state != "queued" {
		t.Fatalf("the job the second viewer joined is %s", state)
	}
	if again := ensure(psid(1), 2); again != first {
		t.Fatalf("the second viewer's next segment started job %d", again)
	}
	// With nobody else on it, a seek does end the viewer's own job.
	if err := j.Stop(ctx, r.user, psid(1), "", ""); err != nil {
		t.Fatal(err)
	}
	if joined := ensure(psid(0), 14); joined != far {
		t.Fatalf("a seek near job %d started job %d", far, joined)
	}
	if state := mustScalar(t, r, "SELECT state FROM transcode_jobs WHERE id = "+strconv.FormatInt(first, 10)); state != "cancelled" {
		t.Fatalf("a job joined by nobody else is %s: the seek should have replaced it", state)
	}
}

// A worker that died leaves a running job with an expired lease. Sweeping it
// is not a failure of the spec: viewers restart it and PlaybackInfo offers it.
func TestSweepingADeadWorkersJobDoesNotRefuseTheSpec(t *testing.T) {
	r := newRig(t, nil)
	j := r.jobs(t)
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, "INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, slots, output_version) VALUES (1099511627776, 1099511627776, 'w', 2, $1)", playback.OutputVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version)
		VALUES ($1, '{}', 'o', 0, 3, 'running', 'dead', now() - interval '30 seconds', `+strconv.Itoa(playback.OutputVersion)+`)`, r.hash); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Pool: r.pool, Log: r.log}
	if err := w.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if state := mustScalar(t, r, "SELECT state FROM transcode_jobs"); state != "cancelled" {
		t.Fatalf("a job whose worker died is %s", state)
	}
	if got, err := j.LookAt(ctx, r.spec, -1, "", ""); err != nil || got.Text != "" {
		t.Fatalf("PlaybackInfo refuses the spec: %q %v", got.Text, err)
	}
	if _, _, err := j.ensure(ctx, r.spec, r.hash, psid(0), 0, 0); err != nil {
		t.Fatalf("a viewer's request is refused: %v", err)
	}
}

// A worker that is restarting leaves the queue empty for a few seconds. A
// request for a segment waits the queue timeout for its replacement, instead
// of answering 503 at once.
func TestRequestWaitsForAReplacementWorker(t *testing.T) {
	r := newRig(t, nil)
	j := r.jobs(t)
	type result struct {
		data []byte
		err  error
	}
	got := make(chan result, 1)
	began := time.Now()
	go func() {
		data, err := r.fetch(t, j, psid(0), 0)
		got <- result{data, err}
	}()
	time.Sleep(2 * time.Second)
	r.worker(t, nil)
	res := <-got
	if res.err != nil || len(res.data) == 0 {
		t.Fatalf("after %v: %d bytes, %v", time.Since(began), len(res.data), res.err)
	}
}

// A viewer who joined another's job and then seeked elsewhere no longer keeps
// that job alive, so it ends with the viewer who started it.
func TestAJobEndsWhenNobodyIsWatchingIt(t *testing.T) {
	r := newRig(t, nil)
	j := r.jobs(t)
	ctx := context.Background()
	for i := range 2 {
		if err := j.Watch(ctx, r.viewer(psid(i)), r.hash, -1); err != nil {
			t.Fatal(err)
		}
	}
	first, _, err := j.ensure(ctx, r.spec, r.hash, psid(0), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	joined, _, err := j.ensure(ctx, r.spec, r.hash, psid(1), 1, 0)
	if err != nil || joined != first {
		t.Fatalf("the second viewer started job %d, not %d: %v", joined, first, err)
	}
	far, _, err := j.ensure(ctx, r.spec, r.hash, psid(1), 300, 300)
	if err != nil || far == first {
		t.Fatalf("a far seek joined job %d: %v", far, err)
	}
	if err := j.Stop(ctx, r.user, psid(0), "", ""); err != nil {
		t.Fatal(err)
	}
	state := func(id int64) string {
		return mustScalar(t, r, "SELECT state FROM transcode_jobs WHERE id = "+strconv.FormatInt(id, 10))
	}
	if state(first) != "cancelled" || state(far) != "queued" {
		t.Fatalf("after the starter stopped, the first job is %s and the seek's is %s", state(first), state(far))
	}
}

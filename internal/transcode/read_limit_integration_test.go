//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// limit makes location shared storage that w reads at rate bytes a second.
func limit(w *Worker, location string, rate int64) {
	w.StorageClasses = map[string]string{location: "nas"}
	w.ReadLimits = map[string]int64{location: rate}
}

func (r *rig) watchPlayback(t *testing.T) {
	t.Helper()
	r.exec(t, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, reported_at, paused)
		VALUES ($1::uuid, decode('0123456789abcdef', 'hex'), $2::uuid, $3::uuid, $4::uuid, $5::uuid, '{}'::jsonb, 0, now(), false)`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString())
}

func TestLimitedReadsTakeTurnsAndWaitWhilePeopleWatch(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w1, w2 := newDirectSubtitleWorker(t, r, nil), newDirectSubtitleWorker(t, r, nil)
	limit(w1, "nas", 20_000_000)
	limit(w2, "nas", 20_000_000)
	for _, key := range []string{"subtitles/a/e/text", "subtitles/b/e/text"} {
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: key, Index: 2, Priority: SubtitlePriorityProactive, Location: "nas"}, failureMemory); err != nil {
			t.Fatal(err)
		}
	}
	idle := func(while string) {
		t.Helper()
		if job, ok, err := w1.claimProactiveSubtitle(ctx, ""); err != nil || ok {
			t.Fatalf("claimed %s (%v, %v) %s", job.Key, ok, err, while)
		}
	}
	r.watchPlayback(t)
	idle("while a viewer plays")
	r.exec(t, `UPDATE playbacks SET ended_at = now()`)
	idle("just after a playback ended, when it may be pressed again")
	r.exec(t, `UPDATE playbacks SET ended_at = now() - interval '6 minutes'`)

	job, ok, err := w1.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok {
		t.Fatalf("claim on idle storage = %v, %v", ok, err)
	}
	if second, ok, err := w2.claimProactiveSubtitle(ctx, ""); err != nil || ok {
		t.Fatalf("second worker claimed %s (%v, %v) while a pass read that storage: together they exceed the limit", second.Key, ok, err)
	}
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: "subtitles/v/e/text", Kind: "track", Item: "i", Source: "v", Index: 2, Priority: SubtitlePriorityViewer, Location: "nas"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if viewer, ok, err := w1.claimSubtitle(ctx, "viewer", ""); err != nil || !ok {
		t.Fatalf("viewer's job = %+v, %v, %v, want it claimed beside the limited pass", viewer, ok, err)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE priority = 0`)
	r.exec(t, `UPDATE playbacks SET ended_at = NULL, reported_at = now()`)
	if !w1.shouldYieldProactiveCluster(ctx, job) {
		t.Fatal("a limited pass went on reading beside a viewer")
	}
}

func TestSpeculativePassesLetAnAskedCountGoFirst(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, nil)
	limit(w, "films", 20_000_000)
	src, item, reading, _, _ := insertCoalescedFixture(t, r)
	if err := collection.QueueScan(ctx, r.pool, reading); err != nil {
		t.Fatal(err)
	}
	if r.count(t, `SELECT count(*) FROM peak_scans WHERE worker IS NULL AND reason IS NULL`) != 1 {
		t.Fatal("no count is queued for the film a Play asked about")
	}
	queue := func(key string, priority int16) {
		t.Helper()
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: item, Source: src.ID, Index: 2, Priority: priority, Location: "films"}, failureMemory); err != nil {
			t.Fatal(err)
		}
	}
	queue("subtitles/a/e/text", SubtitlePriorityProactive)
	if job, ok, err := w.claimProactiveSubtitle(ctx, ""); err != nil || ok {
		t.Fatalf("claimed %s (%v, %v) ahead of a count a Play asked for", job.Key, ok, err)
	}
	queue("subtitles/b/e/text", SubtitlePriorityNextEpisode)
	if job, ok, err := w.claimProactiveSubtitle(ctx, ""); err != nil || !ok || job.Priority != SubtitlePriorityNextEpisode {
		t.Fatalf("claim = %+v, %v, %v, want the next episode's pass, which a viewer is near", job, ok, err)
	}
}

func TestPassesWaitForStartTimes(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, nil)
	location := r.location(t)
	limit(w, location, 20_000_000)
	// A worker still filling start times holds this.
	fill, held, err := db.TryLock(ctx, r.pool, collection.StartTimesLock)
	if err != nil || !held {
		t.Fatalf("lock = %v, %v", held, err)
	}
	t.Cleanup(fill.Release)
	queue := func(key, location string, priority int16) {
		t.Helper()
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: key, Index: 2, Priority: priority, Location: location}, failureMemory); err != nil {
			t.Fatal(err)
		}
	}
	claim := func() string {
		t.Helper()
		job, key := claimProactive(t, w)
		r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE key = $1`, job.Key)
		return key
	}
	queue("subtitles/backlog/e/text", location, SubtitlePriorityBackfill)
	queue("subtitles/new/e/text", location, SubtitlePriorityProactive)
	if key := claim(); key != "" {
		t.Fatalf("claimed %s while films wait for start times", key)
	}
	queue("subtitles/elsewhere/e/text", "unshared", SubtitlePriorityBackfill)
	if key := claim(); key != "subtitles/elsewhere/e/text" {
		t.Fatalf("claimed %q, want the pass on storage where reads take no turns", key)
	}
	// A file waiting to be checked keeps the fill from reading, for as long as it takes.
	r.exec(t, `UPDATE media_sources SET checked_token = NULL`)
	if key := claim(); key != "subtitles/new/e/text" {
		t.Fatalf("claimed %q, want the new film's pass while the fill is kept from reading", key)
	}
	if key := claim(); key != "" {
		t.Fatalf("claimed %s, a backlog pass, while films wait for start times", key)
	}
	r.exec(t, `UPDATE media_sources SET checked_token = object_etag`)
	queue("subtitles/newer/e/text", location, SubtitlePriorityProactive)
	if key := claim(); key != "" {
		t.Fatalf("claimed %s once the fill could read again", key)
	}
	fill.Release()
	for _, want := range []string{"subtitles/newer/e/text", "subtitles/backlog/e/text"} {
		if key := claim(); key != want {
			t.Fatalf("claimed %q once the fill was done, want %s", key, want)
		}
	}
}

// A copy holds a limited location's turn for hours, so films waiting for start times would wait behind a library of
// copies. Where copies take no turn they go on.
func TestNoCopyTakesTheTurnWhileStartTimesAreFilled(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	location := r.location(t)
	preparer := r.preparer(location)
	fill, held, err := db.TryLock(ctx, r.pool, collection.StartTimesLock)
	if err != nil || !held {
		t.Fatalf("lock = %v, %v", held, err)
	}
	t.Cleanup(fill.Release)
	queued := func(while string, want int) {
		t.Helper()
		r.pass(t, preparer)
		if jobs := r.prepareJobs(t); len(jobs) != want {
			t.Fatalf("copies queued %s: %v, want %d", while, jobs, want)
		}
	}
	queued("from storage where copies take no turn", 1)
	r.exec(t, `DELETE FROM transcode_jobs WHERE prepare; DELETE FROM prepared_renditions`)

	preparer.ReadLimits = map[string]int64{location: 20_000_000}
	queued("from limited storage while films wait for start times", 0)
	fill.Release()
	queued("once the fill is done", 1)
}

// readSizes notes how much of the film each read of the disk asked for.
type readSizes struct {
	store.Store
	once  sync.Once
	first chan int
}

func (s *readSizes) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := s.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return sizedBody{ReadCloser: body, store: s}, object, nil
}

type sizedBody struct {
	io.ReadCloser
	store *readSizes
}

func (b sizedBody) Read(p []byte) (int, error) {
	b.store.once.Do(func() { b.store.first <- len(p) })
	return b.ReadCloser.Read(p)
}

// stalledPass starts a speculative pass over the rig's film on storage limited
// to a byte a second, so that only lifting the limit lets it end.
func stalledPass(t *testing.T, r *rig) (w *Worker, key string, ended chan struct{}) {
	t.Helper()
	return limitedPass(t, r, 0, func(int64) int64 { return 1 })
}

// limitedPass starts a speculative pass over the rig's film on storage limited
// to what rate gives for its size, and returns once it reads. ended closes when
// the worker is done with the job.
func limitedPass(t *testing.T, r *rig, timeout time.Duration, rate func(size int64) int64) (w *Worker, key string, ended chan struct{}) {
	t.Helper()
	ctx := context.Background()
	source, _ := r.track(t)
	key = subtitles.PassKey(source)
	w = newDirectSubtitleWorker(t, r, nil)
	w.Heartbeat, w.Lease = 100*time.Millisecond, time.Minute
	w.SubtitleTimeout, w.SubtitleStall = timeout, 10*time.Second
	limit(w, source.StoreURI, rate(source.Size))
	var cache storetest.Cache
	disk, err := cache.Open(source.StoreURI)
	if err != nil {
		t.Fatal(err)
	}
	films := &readSizes{Store: disk, first: make(chan int, 1)}
	w.Media = func(string) (store.Store, error) { return films, nil }
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: r.spec.Item, Source: source.ID, Index: 2, Priority: SubtitlePriorityProactive, Location: source.StoreURI}, failureMemory); err != nil {
		t.Fatal(err)
	}
	job, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	running, stop := context.WithCancel(ctx)
	ended = make(chan struct{})
	go func() {
		defer close(ended)
		w.runSubtitle(running, running, job)
	}()
	t.Cleanup(func() { stop(); <-ended })
	select {
	case size := <-films.first:
		if int64(size) > max(rate(source.Size)/4, 1) {
			t.Fatalf("the pass asked the disk for %d bytes at once, so the limit of %d a second does not hold it", size, rate(source.Size))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the pass never read the film")
	}
	return w, key, ended
}

func (r *rig) subtitleState(t *testing.T, key string) (state string, attempts int) {
	t.Helper()
	if err := r.pool.QueryRow(context.Background(), `SELECT state, attempts FROM subtitle_jobs WHERE key = $1`, key).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	return state, attempts
}

func TestPlaybackStopsALimitedPass(t *testing.T) {
	r := newRig(t, nil)
	_, key, ended := stalledPass(t, r)
	r.watchPlayback(t)
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the limited pass went on reading beside a viewer")
	}
	if state, attempts := r.subtitleState(t, key); state != "queued" || attempts != 0 {
		t.Fatalf("the pass is %s with %d attempts, want queued again with none counted", state, attempts)
	}
}

// A viewer's own work is claimed beside a limited pass and is not paced; the
// pass gives way to it, as to any viewer's subtitle request.
func TestAViewersJobIsNeitherPacedNorMadeToWaitByALimitedPass(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w, key, ended := stalledPass(t, r)

	source, found, err := r.sources.Source(ctx, r.spec.Item, "")
	if err != nil || !found {
		t.Fatalf("source: %v %v", found, err)
	}
	fonts := subtitles.FontsKey(source.ID, source.ETag)
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: fonts, Kind: "fonts", Item: r.spec.Item, Source: source.ID, Priority: SubtitlePriorityViewer, Location: source.StoreURI}, failureMemory); err != nil {
		t.Fatal(err)
	}
	viewer, ok, err := w.claimSubtitle(ctx, "viewer", "")
	if err != nil || !ok {
		t.Fatalf("viewer claim = %v, %v", ok, err)
	}
	// Claimed and not yet run, so it is still there when the pass looks.
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the pass went on reading beside a viewer's request")
	}
	if state, attempts := r.subtitleState(t, key); state != "queued" || attempts != 0 {
		t.Fatalf("the pass is %s after attempt %d, want queued with no attempt used", state, attempts)
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	w.runSubtitle(bounded, bounded, viewer)
	if state, _ := r.subtitleState(t, fonts); state != "done" {
		t.Fatalf("the viewer's job is %s, want done: at 1 byte a second it would not be", state)
	}
}

// A pass a viewer comes to wait for is theirs: it runs at full speed from then,
// and their own playback does not stop it.
func TestAViewerWaitingForALimitedPassLiftsItsLimit(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	_, key, ended := stalledPass(t, r)
	source, found, err := r.sources.Source(ctx, r.spec.Item, "")
	if err != nil || !found {
		t.Fatalf("source: %v %v", found, err)
	}
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: r.spec.Item, Source: source.ID, Index: 2, Priority: SubtitlePriorityViewer, Location: source.StoreURI}, failureMemory); err != nil {
		t.Fatal(err)
	}
	r.watchPlayback(t)
	select {
	case <-ended:
	case <-time.After(60 * time.Second):
		t.Fatal("the pass stayed limited although a viewer waits for it")
	}
	if state, attempts := r.subtitleState(t, key); state != "done" || attempts != 1 {
		t.Fatalf("the pass is %s after attempt %d, want done on its first", state, attempts)
	}
}

func TestShutdownStopsALimitedPass(t *testing.T) {
	r := newRig(t, nil)
	w, key, ended := stalledPass(t, r)
	w.yieldProactive(errDraining)
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("stopping the worker waited for the limited pass")
	}
	if state, attempts := r.subtitleState(t, key); state != "queued" || attempts != 0 {
		t.Fatalf("the pass is %s with %d attempts, want queued again with none counted", state, attempts)
	}
}

// scanRunning is a full scan of the library, as another worker holds one.
func (r *rig) scanRunning(t *testing.T) {
	t.Helper()
	r.exec(t, `INSERT INTO scans (trigger, state, worker, started_at, lease_expires_at)
		VALUES ('request', 'running', 'another', now(), now() + interval '1 hour')`)
}

// heldPass starts a pass on storage limited so that it reads for some seconds,
// then a scan. The pass must be held for all of longer.
func heldPass(t *testing.T, r *rig, timeout, longer time.Duration) (key string, ended chan struct{}) {
	t.Helper()
	_, key, ended = limitedPass(t, r, timeout, func(size int64) int64 { return max(size/5, 1) })
	r.scanRunning(t)
	select {
	case <-ended:
		state, attempts := r.subtitleState(t, key)
		t.Fatalf("the pass ended beside a scan, %s after attempt %d", state, attempts)
	case <-time.After(longer):
	}
	return key, ended
}

func (r *rig) doneOnce(t *testing.T, key string, ended chan struct{}) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the pass stayed held")
	}
	if state, attempts := r.subtitleState(t, key); state != "done" || attempts != 1 {
		t.Fatalf("the pass is %s after attempt %d, want done on its first", state, attempts)
	}
}

// The scan outlasts the time a pass may make no progress, and the pass's own
// time limit: 5 s, and 10 s more for a read this limited.
func TestAScanHoldsARunningPassWhichThenGoesOn(t *testing.T) {
	r := newRig(t, nil)
	key, ended := heldPass(t, r, 5*time.Second, 18*time.Second)
	r.exec(t, `UPDATE scans SET state = 'finished', worker = NULL, lease_expires_at = NULL`)
	r.doneOnce(t, key, ended)
}

func TestAViewerWaitingForAHeldPassLetsItRun(t *testing.T) {
	r := newRig(t, nil)
	key, ended := heldPass(t, r, 0, 8*time.Second)
	source, found, err := r.sources.Source(context.Background(), r.spec.Item, "")
	if err != nil || !found {
		t.Fatalf("source: %v %v", found, err)
	}
	if err := enqueueJob(context.Background(), r.pool, subtitleJob{Key: key, Kind: "track", Item: r.spec.Item, Source: source.ID, Index: 2, Priority: SubtitlePriorityViewer, Location: source.StoreURI}, failureMemory); err != nil {
		t.Fatal(err)
	}
	r.doneOnce(t, key, ended)
}

// Nothing holds it, so a pass that could be held still ends at its time limit.
// Storage with its limit off has no time added for a limited read.
func TestAPassNothingHoldsStillEndsAtItsTimeLimit(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	source, _ := r.track(t)
	key := subtitles.PassKey(source)
	w := newDirectSubtitleWorker(t, r, nil)
	w.Heartbeat, w.Lease = 100*time.Millisecond, time.Minute
	w.SubtitleTimeout = 2 * time.Second
	limit(w, source.StoreURI, 0)
	shimFFmpeg(t, "exec sleep 600")
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: r.spec.Item, Source: source.ID, Index: 2, Priority: SubtitlePriorityProactive, Location: source.StoreURI}, failureMemory); err != nil {
		t.Fatal(err)
	}
	job, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	bounded, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	w.runSubtitle(bounded, bounded, job)
	var state, reason string
	if err := r.pool.QueryRow(ctx, "SELECT state, coalesce(error, '') FROM subtitle_jobs WHERE key = $1", key).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || !strings.Contains(reason, "took longer than 2s") {
		t.Fatalf("the pass is %s (%q), want failed at its limit", state, reason)
	}
}

func TestNoPassStartsWhileAScanReads(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, nil)
	limit(w, "nas", 20_000_000)
	queue := func(key, location string, priority int16) {
		t.Helper()
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: key, Index: 2, Priority: priority, Location: location}, failureMemory); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(while, want string) {
		t.Helper()
		job, _, err := w.claimProactiveSubtitle(ctx, "")
		if err != nil || job.Key != want {
			t.Fatalf("claim %s = %q, %v, want %q", while, job.Key, err, want)
		}
	}
	r.scanRunning(t)
	queue("subtitles/a/e/text", "nas", SubtitlePriorityProactive)
	claim("while a scan reads", "")
	queue("subtitles/b/e/text", "local", SubtitlePriorityProactive)
	claim("from a local disk while a scan reads", "subtitles/b/e/text")
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE key = 'subtitles/b/e/text'`)
	queue("subtitles/v/e/text", "nas", SubtitlePriorityViewer)
	if viewer, ok, err := w.claimSubtitle(ctx, "viewer", ""); err != nil || !ok {
		t.Fatalf("viewer's job = %+v, %v, %v, want it claimed while a scan reads", viewer, ok, err)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE priority = 0`)
	r.exec(t, `UPDATE scans SET lease_expires_at = now() - interval '1 second'`)
	claim("once the scan's lease ran out", "subtitles/a/e/text")
}

func TestAQueuedPassTheSettingNoLongerAllowsIsDropped(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, nil)
	w.NoEmbeddedPrep, w.NoBesidePrep = []string{"off", "beside-only"}, []string{"off"}
	queue := func(key, location string, priority int16) {
		t.Helper()
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: key, Index: 2, Priority: priority, Location: location}, failureMemory); err != nil {
			t.Fatal(err)
		}
	}
	// Queued before the setting changed.
	queue("subtitles/a/e/text", "off", SubtitlePriorityProactive)
	queue("subtitles/b/e/9", "off", SubtitlePriorityNextEpisode)
	queue("subtitles/c/e/text", "beside-only", SubtitlePriorityProactive)
	queue("subtitles/d/e/9", "beside-only", SubtitlePriorityProactive)
	queue("subtitles/e/e/text", "on", SubtitlePriorityProactive)
	queue("subtitles/v/e/text", "off", SubtitlePriorityViewer)
	// One claim while the request waits, then the request itself: it stays.
	if _, _, err := w.claimProactiveSubtitle(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if viewer, ok, err := w.claimSubtitle(ctx, "viewer", ""); err != nil || !ok || viewer.Key != "subtitles/v/e/text" {
		t.Fatalf("viewer claim = %+v, %v, %v, want the request on the location that prepares nothing", viewer, ok, err)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE priority = 0`)

	claimed := map[string]bool{}
	for {
		job, ok, err := w.claimProactiveSubtitle(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		claimed[job.Key] = true
	}
	if len(claimed) != 2 || !claimed["subtitles/d/e/9"] || !claimed["subtitles/e/e/text"] {
		t.Fatalf("claimed %v, want only what the setting allows", claimed)
	}
	// A row left queued would hold backfill back everywhere, so they are gone.
	if left := r.count(t, `SELECT count(*) FROM subtitle_jobs WHERE state = 'queued' AND priority > 0`); left != 0 {
		t.Fatalf("%d speculative passes are still queued", left)
	}
}

// A copy made ahead of time is one of the reads that take turns on a limited
// location, both ways, and what runs elsewhere does not wait for it.
func TestCopiesTakeTurnsWithLimitedPasses(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	location := r.location(t)
	preparer := r.preparer(location)
	preparer.ReadLimits = map[string]int64{location: 20_000_000}
	w := newDirectSubtitleWorker(t, r, nil)
	limit(w, location, 20_000_000)
	queue := func(key string) {
		t.Helper()
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: key, Index: 2, Priority: SubtitlePriorityProactive, Location: location}, failureMemory); err != nil {
			t.Fatal(err)
		}
	}
	queue("subtitles/a/e/text")
	if job, ok, err := w.claimProactiveSubtitle(ctx, ""); err != nil || !ok {
		t.Fatalf("claim = %+v, %v, %v", job, ok, err)
	}
	r.pass(t, preparer)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("a copy was queued (%v) while a pass read that storage: together they exceed the limit", jobs)
	}

	// A film elsewhere is copied meanwhile.
	other := uuid.NewString()
	r.addFilm(t, other, filmVersion(t), media.Reading{}, nil)
	r.readAs(t, other, uhdHDR)
	dir := t.TempDir() // It answers and lists something, as a location to copy from does.
	if err := os.WriteFile(filepath.Join(dir, "kept"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	elsewhere := "file://" + dir
	r.exec(t, `UPDATE media_sources SET location = $2 WHERE id = $1::uuid`, other, elsewhere)
	preparer.Prepare = []string{location, elsewhere}
	r.pass(t, preparer)
	if jobs := r.prepareJobs(t); len(jobs) != 1 || r.stringOf(t, `SELECT replace(spec->>'Source', '-', '') FROM transcode_jobs WHERE prepare`) != db.CompactID(other) {
		t.Fatalf("with the turn of one location taken, the copy of a film elsewhere is not queued: %v", jobs)
	}
	r.exec(t, `DELETE FROM transcode_jobs WHERE prepare; DELETE FROM prepared_renditions`)
	preparer.Prepare = []string{location}

	r.exec(t, `UPDATE subtitle_jobs SET state = 'done'`)
	r.pass(t, preparer)
	if jobs := r.prepareJobs(t); len(jobs) != 1 {
		t.Fatalf("copies queued once the pass ended: %v, want one", jobs)
	}
	queue("subtitles/b/e/text")
	if job, ok, err := w.claimProactiveSubtitle(ctx, ""); err != nil || ok {
		t.Fatalf("claimed %s (%v, %v) while a copy was being made from that storage", job.Key, ok, err)
	}
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: "subtitles/v/e/text", Kind: "track", Item: "i", Source: "v", Index: 2, Priority: SubtitlePriorityViewer, Location: location}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if viewer, ok, err := w.claimSubtitle(ctx, "viewer", ""); err != nil || !ok {
		t.Fatalf("viewer's job = %+v, %v, %v, want it claimed beside the copy", viewer, ok, err)
	}
}

// No copy is started from shared storage while someone plays, or just after.
// One from a local disk is.
func TestNoCopyStartsFromSharedStorageWhilePeopleWatch(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	location := r.location(t)
	preparer := r.preparer(location)
	queued := func(while string, want int) {
		t.Helper()
		r.pass(t, preparer)
		if jobs := r.prepareJobs(t); len(jobs) != want {
			t.Fatalf("copies queued %s: %v, want %d", while, jobs, want)
		}
	}
	r.watchPlayback(t)
	queued("from a local disk while a viewer plays", 1)
	r.exec(t, `DELETE FROM transcode_jobs WHERE prepare; DELETE FROM prepared_renditions`)

	preparer.StorageClasses = map[string]string{location: "nas"}
	queued("while a viewer plays", 0)
	r.exec(t, `UPDATE playbacks SET ended_at = now()`)
	queued("just after a playback ended", 0)
	r.exec(t, `UPDATE playbacks SET ended_at = now() - interval '6 minutes'`)
	queued("minutes after the last playback ended", 1)
	r.exec(t, `DELETE FROM transcode_jobs WHERE prepare; DELETE FROM prepared_renditions`)
	r.scanRunning(t)
	queued("while a scan reads", 0)
	r.exec(t, `UPDATE scans SET lease_expires_at = now() - interval '1 second'`)
	queued("once the scan's lease ran out", 1)
}

// A copy made ahead of time reads at the location's limit and stops when a
// viewer plays, a scan reads or a viewer waits for subtitles from there; a
// conversion a viewer waits for does none of it.
func TestACopyIsReadAtTheLimitAndAViewersConversionIsNot(t *testing.T) {
	for _, kind := range []struct {
		name    string
		prepare bool
		audio   bool
		scan    bool
		asked   bool
	}{{"viewer", false, false, false, false}, {"copy of the picture", true, false, false, false}, {"copy of the sound", true, true, false, false},
		{"copy beside a scan", true, false, true, false}, {"copy beside a viewer's subtitles", true, false, false, true}} {
		t.Run(kind.name, func(t *testing.T) {
			r := newRig(t, nil)
			ctx := context.Background()
			source, found, err := r.sources.Source(ctx, r.spec.Item, "")
			if err != nil || !found {
				t.Fatal(found, err)
			}
			made := r.spec
			made.Prepared = kind.prepare
			if kind.audio {
				r.readAs(t, r.spec.Source, uhdHDR)
				copies, err := collection.CopiesIn(ctx, r.pool, []string{source.StoreURI})
				if err != nil || len(copies) != 1 {
					t.Fatal(copies, err)
				}
				var ok bool
				made, ok = PreparedAudioSpecForTrack(copies[0].VersionID, copies[0].Copy, source.RunTimeTicks, true, preparedDefaultAudioIndexes(copies[0].Copy)[0])
				if !ok {
					t.Fatal("no audio rendition for the rig's film")
				}
			}
			var cache storetest.Cache
			disk, err := cache.Open(source.StoreURI)
			if err != nil {
				t.Fatal(err)
			}
			films := &readSizes{Store: disk, first: make(chan int, 1)}
			r.worker(t, func(w *Worker) {
				limit(w, source.StoreURI, 1)
				w.Media = func(uri string) (store.Store, error) {
					if uri == source.StoreURI {
						return films, nil
					}
					return cache.Open(uri)
				}
			})
			raw, err := json.Marshal(made)
			if err != nil {
				t.Fatal(err)
			}
			if kind.prepare {
				r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments) VALUES ($1, $2, 1, 10)`, made.Hash(), made.Source)
			}
			if !kind.prepare {
				r.watchedBy(t, made, "tv") // Or the job ends before it reads: nobody wants it.
				r.watchPlayback(t)
				r.scanRunning(t)
			}
			r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, helper, prepare, cost, kind)
				VALUES ($1, $2, 'owner', 0, 0, $3, $4, $4, 0.05, $5)`, made.Hash(), raw, playback.OutputVersion, kind.prepare, jobKindOf(made))

			select {
			case size := <-films.first:
				if kind.prepare && size != 1 {
					t.Fatalf("the copy asked the disk for %d bytes at once, so the limit of 1 a second does not hold it", size)
				}
				if !kind.prepare && size == 1 {
					t.Fatal("a viewer's conversion was held to the limit")
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the job never read the film")
			}
			ends := "done"
			if kind.prepare {
				switch {
				case kind.scan:
					r.scanRunning(t)
				case kind.asked:
					// Already running elsewhere: this worker would take a queued one and end it before the copy looks.
					r.exec(t, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location, state, worker, lease_expires_at)
						VALUES ('subtitles/asked/e/text', 'track', 'i', 'asked', 2, $1, $2, 'running', 'another', now() + interval '1 hour')`,
						SubtitlePriorityViewer, source.StoreURI)
				default:
					r.watchPlayback(t)
				}
				ends = "cancelled"
			}
			waitFor(t, "the job to end "+ends, 30*time.Second, func() bool {
				return r.count(t, `SELECT count(*) FROM transcode_jobs WHERE state = $1`, ends) == 1
			})
			if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE attempts > 0`); n != 0 {
				t.Fatal("a copy that was stopped used up an attempt")
			}
		})
	}
}

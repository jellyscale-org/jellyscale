//go:build integration

package transcode

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func (r *rig) chapterSettings(t *testing.T) library.ChapterSettings {
	t.Helper()
	return library.ChapterSettings{Locations: []string{r.location(t)}}
}

func (r *rig) queueJob(t *testing.T, key, kind, location string, priority int16) {
	t.Helper()
	id := uuid.NewString()
	if err := enqueueJob(context.Background(), r.pool, subtitleJob{Key: key, Kind: kind, Item: id, Source: id, Priority: priority, Location: location}, failureMemory); err != nil {
		t.Fatal(err)
	}
}

// claimProactive is the next speculative job w may start, "" for none.
func claimProactive(t *testing.T, w *Worker) (subtitleJob, string) {
	t.Helper()
	job, ok, err := w.claimProactiveSubtitle(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return subtitleJob{}, ""
	}
	return job, job.Key
}

func TestChapterPicturesGiveWayToViewersAndTheSubtitlesNextWanted(t *testing.T) {
	subtitle := func(priority int16) func(*testing.T, *rig) {
		return func(t *testing.T, r *rig) { r.queueJob(t, "subtitles/wanted/e/text", "track", "", priority) }
	}
	made := func(t *testing.T, r *rig) {
		r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE kind <> 'chapters'`)
	}
	for _, each := range []struct {
		name       string
		start, end func(*testing.T, *rig)
	}{
		{"while a viewer plays", func(t *testing.T, r *rig) { r.watchPlayback(t) }, func(t *testing.T, r *rig) {
			r.exec(t, `UPDATE playbacks SET ended_at = now() - interval '6 minutes'`)
		}},
		{"while a viewer waits for a subtitle", subtitle(SubtitlePriorityViewer), made},
		{"while the next episode's subtitles are wanted", subtitle(SubtitlePriorityNextEpisode), made},
		{"while a new file's subtitles are wanted", subtitle(SubtitlePriorityProactive), made},
	} {
		t.Run(each.name, func(t *testing.T) {
			r := newRig(t, nil)
			ctx := context.Background()
			w := newDirectSubtitleWorker(t, r, nil)
			r.queueJob(t, "chapters/first", "chapters", "", library.ChapterPriority)
			first, key := claimProactive(t, w)
			if key != "chapters/first" {
				t.Fatalf("claimed %q on an idle cluster, want the chapter job", key)
			}
			if w.shouldYieldProactiveCluster(ctx, first) {
				t.Fatal("the picture being made gives way on an idle cluster")
			}
			r.queueJob(t, "chapters/second", "chapters", "", library.ChapterPriority)

			each.start(t, r)
			if !w.shouldYieldProactiveCluster(ctx, first) {
				t.Error("the picture being made goes on")
			}
			// Whatever else starts meanwhile, also once it runs, no picture does.
			for {
				job, key := claimProactive(t, w)
				if key == "" {
					break
				}
				if job.Kind == "chapters" {
					t.Fatalf("a new picture was started: %s", key)
				}
			}

			each.end(t, r)
			if _, key := claimProactive(t, w); key != "chapters/second" {
				t.Errorf("claimed %q afterwards, want the waiting chapter job", key)
			}
		})
	}
}

func TestChapterPicturesGoBeforeTheExistingLibrarysSubtitlesNewestFilmFirst(t *testing.T) {
	r := newRig(t, nil)
	w := newDirectSubtitleWorker(t, r, nil)
	made := filmVersion(t)
	older, newer := uuid.NewString(), uuid.NewString()
	for i, id := range []string{older, newer} {
		r.addFilm(t, id, made, media.Reading{Picture: &media.Picture{Index: 0}}, []byte(`[{"startMs":0,"name":"a"}]`))
		r.exec(t, `UPDATE media_sources SET added_at = now() - make_interval(days => $2) WHERE id = $1`, id, 2-i)
	}
	r.queueJob(t, "subtitles/old/e/text", "track", "", SubtitlePriorityBackfill)
	if err := library.EnqueueChapterImages(context.Background(), r.pool, r.chapterSettings(t)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"chapters/" + newer, "chapters/" + older, "subtitles/old/e/text"} {
		job, key := claimProactive(t, w)
		if key != want {
			t.Fatalf("claimed %q, want %q", key, want)
		}
		r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE key = $1`, job.Key)
	}
}

func TestChapterPicturesGoBeforeFullHDCopies(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	node := r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	r.pass(t, r.preparer(r.location(t)))
	if jobs := r.prepareJobs(t); len(jobs) != 1 {
		t.Fatalf("no copy queued to hold back: %v", jobs)
	}
	r.queueJob(t, "chapters/first", "chapters", "", library.ChapterPriority)
	w := &Worker{Pool: r.pool, Log: r.log, ID: node}
	if job, ok, err := w.claim(ctx); err != nil || ok {
		t.Fatalf("claimed job %d (%v, %v) while a chapter picture waits", job.ID, ok, err)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done'`)
	if job, ok, err := w.claim(ctx); err != nil || !ok || !job.Prepare {
		t.Errorf("claim = %+v, %v, %v, want the copy once no picture waits", job, ok, err)
	}
}

// A queued copy holds a limited location's turn, and none is claimed while a
// picture waits: queued all the same, copy after copy would hold the turn the
// picture needs.
func TestNoFullHDCopyIsQueuedWhileAChapterPictureWaits(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	location := r.location(t)
	w := r.preparer(location)
	limit(w, location, 20_000_000)
	r.queueJob(t, "chapters/first", "chapters", location, library.ChapterPriority)
	var log bytes.Buffer
	w.Log = slog.New(slog.NewTextHandler(&log, nil))
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Errorf("queued %v while a chapter picture waits", jobs)
	}
	if strings.Contains(log.String(), "no idle worker") {
		t.Errorf("the log blames the workers for a picture that goes first:\n%s", log.String())
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done'`)
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 1 {
		t.Errorf("queued %v once no picture waits, want the copy", jobs)
	}
}

func TestChapterPicturesTakeTheirTurnAtALimitedLocation(t *testing.T) {
	r := newRig(t, nil)
	w1, w2 := newDirectSubtitleWorker(t, r, nil), newDirectSubtitleWorker(t, r, nil)
	limit(w1, "nas", 20_000_000)
	limit(w2, "nas", 20_000_000)
	r.queueJob(t, "subtitles/old/e/text", "track", "nas", SubtitlePriorityBackfill)
	r.queueJob(t, "chapters/first", "chapters", "nas", library.ChapterPriority)
	if _, key := claimProactive(t, w1); key != "chapters/first" {
		t.Fatalf("claimed %q, want the chapter job", key)
	}
	if _, key := claimProactive(t, w2); key != "" {
		t.Fatalf("claimed %q beside a picture read from that storage: together they exceed the limit", key)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE key = 'chapters/first'`)
	if _, key := claimProactive(t, w2); key != "subtitles/old/e/text" {
		t.Fatalf("claimed %q, want the subtitle pass", key)
	}
	r.queueJob(t, "chapters/second", "chapters", "nas", library.ChapterPriority)
	if _, key := claimProactive(t, w1); key != "" {
		t.Errorf("claimed %q beside a pass over that storage", key)
	}
}

// Pictures seek all through a film, so on limited storage they wait for start
// times to be filled in, as the existing library's subtitle passes do.
func TestChapterPicturesWaitForStartTimes(t *testing.T) {
	r := newRig(t, nil)
	w := newDirectSubtitleWorker(t, r, nil)
	limit(w, "nas", 20_000_000)
	// A worker still filling start times holds this.
	fill, held, err := db.TryLock(context.Background(), r.pool, collection.StartTimesLock)
	if err != nil || !held {
		t.Fatalf("lock = %v, %v", held, err)
	}
	t.Cleanup(fill.Release)
	r.queueJob(t, "chapters/limited", "chapters", "nas", library.ChapterPriority)
	if _, key := claimProactive(t, w); key != "" {
		t.Fatalf("claimed %q while films wait for start times", key)
	}
	r.queueJob(t, "chapters/local", "chapters", "disk", library.ChapterPriority)
	if _, key := claimProactive(t, w); key != "chapters/local" {
		t.Fatalf("claimed %q, want the pictures on storage where reads take no turns", key)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE key = 'chapters/local'`)
	fill.Release()
	if _, key := claimProactive(t, w); key != "chapters/limited" {
		t.Errorf("claimed %q once the fill was done, want the waiting chapter job", key)
	}
}

// Listing new films never waits behind pictures: while a scan reads the library,
// none is started on shared or limited storage and the one being made stops.
func TestChapterPicturesWaitWhileAScanReadsTheLibrary(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, nil)
	limit(w, "nas", 20_000_000)
	r.queueJob(t, "chapters/first", "chapters", "nas", library.ChapterPriority)
	first, key := claimProactive(t, w)
	if key == "" {
		t.Fatal("no chapter job claimed on an idle cluster")
	}
	r.exec(t, `INSERT INTO scans (trigger, state, worker, started_at, lease_expires_at)
		VALUES ('request', 'running', 'another', now(), now() + interval '1 hour')`)
	if !w.shouldYieldProactiveCluster(ctx, first) {
		t.Error("the picture being made goes on beside a scan")
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done'`)
	r.queueJob(t, "chapters/second", "chapters", "nas", library.ChapterPriority)
	if _, key := claimProactive(t, w); key != "" {
		t.Errorf("claimed %q while a scan reads", key)
	}
	// A disk with no limit is shared with a scan.
	r.queueJob(t, "chapters/local", "chapters", "disk", library.ChapterPriority)
	local, key := claimProactive(t, w)
	if key != "chapters/local" || w.shouldYieldProactiveCluster(ctx, local) {
		t.Errorf("claimed %q from a disk with no limit, want its picture made beside the scan", key)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done' WHERE key = 'chapters/local'`)
	r.exec(t, `UPDATE scans SET state = 'finished', worker = NULL, lease_expires_at = NULL`)
	if _, key := claimProactive(t, w); key != "chapters/second" {
		t.Errorf("claimed %q after the scan, want the waiting chapter job", key)
	}
}

// The picture being read from limited storage is read at the limit, stops for a
// viewer who starts playing, and is made once they have gone, without the stop
// counting against the file's attempts.
func TestAViewerStopsThePictureBeingMadeAndItIsMadeLater(t *testing.T) {
	testenv.FFmpeg(t)
	r := newRig(t, nil)
	ctx := context.Background()
	r.updateReadings(t, `tracks = '{"picture":{"index":0},"tracks":[],"attachments":[]}', chapters = '[{"startMs":0,"name":"a"}]'`)
	location := r.location(t)
	w := newDirectSubtitleWorker(t, r, nil)
	w.Heartbeat, w.Lease = 100*time.Millisecond, time.Minute
	w.ChapterLocations = []string{location}
	// A byte a second: nothing but the limit being lifted lets the read end.
	limit(w, location, 1)
	var cache storetest.Cache
	disk, err := cache.Open(location)
	if err != nil {
		t.Fatal(err)
	}
	films := &readSizes{Store: disk, first: make(chan int, 1)}
	w.Media = func(string) (store.Store, error) { return films, nil }
	if err := library.EnqueueChapterImages(ctx, r.pool, r.chapterSettings(t)); err != nil {
		t.Fatal(err)
	}
	job, key := claimProactive(t, w)
	if key == "" {
		t.Fatal("no chapter job to claim")
	}
	yielded := vecCounterValue(t, proactiveSubtitleJobs, "chapters", "yielded")
	running, stop := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		w.runSubtitle(running, running, job)
	}()
	t.Cleanup(func() { stop(); <-ended })
	select {
	case size := <-films.first:
		if size != 1 {
			t.Fatalf("the frame read asked the disk for %d bytes at once, so the limit of 1 a second does not hold it", size)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the film was never read")
	}
	r.watchPlayback(t)
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the picture went on being made beside a viewer")
	}
	if state, attempts := r.subtitleState(t, key); state != "queued" || attempts != 0 {
		t.Fatalf("the job is %s with %d attempts, want queued again with none counted", state, attempts)
	}
	if n := r.count(t, `SELECT attempts FROM chapter_images`); n != 0 {
		t.Errorf("%d attempts of the file version used by giving way, want none", n)
	}
	if got := vecCounterValue(t, proactiveSubtitleJobs, "chapters", "yielded") - yielded; got != 1 {
		t.Errorf("%v chapter jobs counted as yielded, want 1", got)
	}

	r.exec(t, `UPDATE playbacks SET ended_at = now() - interval '6 minutes'`)
	w.ReadLimits = nil
	job, key = claimProactive(t, w)
	if key == "" {
		t.Fatal("the job was not there to claim once the viewer had gone")
	}
	bounded, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	w.runSubtitle(bounded, bounded, job)
	if n := r.count(t, `SELECT count(*) FROM chapter_images WHERE state = 'done' AND attempts = 1 AND keys[1] <> ''`); n != 1 {
		t.Error("no picture was made once the viewer had gone")
	}
}

// Chapter pictures count toward the limit of what the server makes.
func TestChapterPicturesCountTowardTheMadeStoreLimit(t *testing.T) {
	segments := store.NewPosix(t.TempDir())
	r := newRig(t, segments)
	if err := segments.Put(context.Background(), "chapters/source/version/0.digest.jpg", strings.NewReader(strings.Repeat("x", 1000))); err != nil {
		t.Fatal(err)
	}
	if err := r.sweeper(segments, 1<<40, slog.New(slog.DiscardHandler)).Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	var held int64
	if err := r.pool.QueryRow(context.Background(), "SELECT store_bytes FROM sweeps WHERE name = 'segments'").Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 1000 {
		t.Errorf("the made store is recorded as holding %d bytes, want the picture's 1000", held)
	}
}

// A made store that chapter pictures hold past its limit, with nothing there to
// evict, still converts for a viewer.
func TestAViewerPlaysWhileChapterPicturesHoldTheMadeStorePastItsLimit(t *testing.T) {
	segments := store.NewPosix(t.TempDir())
	r := newRig(t, segments)
	if err := segments.Put(context.Background(), "chapters/source/version/0.digest.jpg", strings.NewReader(strings.Repeat("x", 1000))); err != nil {
		t.Fatal(err)
	}
	if err := r.sweeper(segments, 500, slog.New(slog.DiscardHandler)).Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.worker(t, func(w *Worker) { w.Budget = 500 })
	r.playThrough(t, r.jobs(t), psid(0), 0, 3)
}

// picturedFilm gives the rig's film a chapter with a picture of 1000 bytes made of it, and returns the picture's key.
func (r *rig) picturedFilm(t *testing.T, st store.Store) string {
	t.Helper()
	r.exec(t, `UPDATE readings SET chapters = '[{"name":"one","startMs":0}]'
		WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`, r.spec.Source)
	var source, etag string
	if err := r.pool.QueryRow(context.Background(), "SELECT id::text, object_etag FROM media_sources WHERE id = $1::uuid", r.spec.Source).Scan(&source, &etag); err != nil {
		t.Fatal(err)
	}
	picture := library.ChapterKey(library.ChapterDir(source, etag), 0, []byte("x"))
	putSized(t, st, picture, 1000)
	r.exec(t, `INSERT INTO chapter_images (source_id, etag, state, attempts, keys) VALUES ($1, $2, 'done', 1, $3)`,
		source, etag, []string{picture})
	return picture
}

// Pictures can be made again, so with no idle piece left to remove they go to make room, before a copy that is still
// being made and never instead of a finished one. They are not made again until there is room for what went.
func TestTheBudgetRemovesChapterPicturesForRoomAndThenLeavesThemUnmade(t *testing.T) {
	ctx := context.Background()
	r, st, w, copies := madeCopy(t)
	w.ChapterLocations = []string{r.location(t)}
	viewed, partial := hex32("v"), hex32("b")
	three := []int64{1000, 1000, 1000}
	r.seedSpec(t, st, viewed, three, 3*time.Hour)
	r.seedSpec(t, st, partial, three, -1)
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, permanent)
		VALUES ($1, 's', 0, 9, 2, true)`, partial)
	picture := r.picturedFilm(t, st)
	// Everything but the idle spec.
	held := int64(1000)
	for _, hash := range append(slices.Clone(copies), partial) {
		held += 1000 * int64(len(keysUnder(t, st, "segments/"+hash)))
	}
	sweep := func(budget int64) {
		t.Helper()
		w.Budget = budget
		if err := w.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	queued := func() int {
		t.Helper()
		if err := w.queueChapterImages(ctx); err != nil {
			t.Fatal(err)
		}
		return r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters'")
	}

	sweep(held)
	if left := keysUnder(t, st, "segments/"+viewed); len(left) != 0 {
		t.Errorf("the idle spec was to go before any picture and keeps %v", left)
	}
	if len(keysUnder(t, st, "chapters")) != 1 {
		t.Fatal("the picture went while there was an idle piece to remove")
	}

	sweep(held - 1)
	if left := keysUnder(t, st, "chapters"); len(left) != 0 {
		t.Fatalf("over the budget the picture stays: %v", left)
	}
	if n := r.count(t, "SELECT count(*) FROM chapter_images WHERE state <> 'done' AND keys = '{}' AND attempts = 0"); n != 1 {
		t.Error("the removed picture does not read as not made yet")
	}
	if left := keysUnder(t, st, "segments/"+partial); len(left) != 3 {
		t.Errorf("the unfinished copy went before the picture: %v", left)
	}
	for _, hash := range copies {
		if !r.ready(t, st, hash) {
			t.Errorf("the budget removed the finished copy %.8s", hash)
		}
	}
	// The store is now under the budget, but not by enough to hold the picture again.
	for range 2 {
		sweep(held - 1)
		if n := queued(); n != 0 {
			t.Fatalf("%d chapter jobs queued with no room for the removed picture, which would only be removed again", n)
		}
	}

	sweep(held + 1)
	if n := queued(); n != 1 {
		t.Errorf("%d chapter jobs queued once there was room, want 1", n)
	}
	// A film whose chapter job waits keeps what it has, over the budget or not.
	putSized(t, st, picture, 1000)
	sweep(1)
	if len(keysUnder(t, st, "chapters")) != 1 {
		t.Error("the picture of a film whose chapter job waits was removed")
	}
}

// The last sweep may have recorded far less than the store holds now. The one that removes a picture records what it
// found first: a job queued on the old total would store the same key again for this sweep to delete.
func TestNoChapterJobIsQueuedWhileItsPictureIsBeingRemovedForRoom(t *testing.T) {
	ctx := context.Background()
	st := &spyStore{Store: store.NewPosix(t.TempDir())}
	r := newRig(t, st)
	r.readAs(t, r.spec.Source, uhdHDR)
	r.picturedFilm(t, st)
	// Over the budget with what is watched, by less than what was recorded and what goes would show.
	r.seedSpec(t, st, hex32("v"), []int64{1000}, 0)
	r.exec(t, "INSERT INTO sweeps (name, store_bytes) VALUES ('segments', 0)")
	w := r.sweeper(st, 1500, slog.New(slog.DiscardHandler))
	w.ChapterLocations = []string{r.location(t)}
	queued := -1 // stays so when nothing is removed
	st.beforeDelete = func(string) {
		if err := w.queueChapterImages(ctx); err != nil {
			t.Error(err)
		}
		queued = r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters'")
	}
	if err := w.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if queued != 0 {
		t.Errorf("%d chapter jobs queued while the picture was being removed (-1: none was removed), want 0", queued)
	}
}

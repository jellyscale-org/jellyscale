//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// What a film that is moved, removed or out of reach costs the jobs that read it: nothing. The scans, the checks,
// the preparer and the worker are all real, over a films location of the test's own.

// shelf is a films location whose folder a test changes under the jobs.
type shelf struct {
	r    *rig
	root string // The location's folder.
	uri  string // Its name.
	// onOpen runs each time a job of the test's worker asks for the location's store, before it is given.
	onOpen atomic.Pointer[func()]
}

// newShelf makes a location of a short film at each path, and has it scanned and read. A path with "Subtitled" in it
// has a text subtitle track, which the reading of it has a subtitle job queued for.
func newShelf(t *testing.T, r *rig, paths ...string) *shelf {
	t.Helper()
	root := filepath.Join(t.TempDir(), "films")
	s := &shelf{r: r, root: root, uri: "file://" + root}
	r.exec(t, "TRUNCATE items CASCADE") // The rig's own film is no part of this test.
	for i, path := range paths {
		s.clip(t, path, 300+100*i)
	}
	files := store.NewPosix(root)
	files.Name = s.uri
	locations := []collection.Location{{Name: s.uri, Files: files}}
	alone := func(context.Context, pgx.Tx) (bool, error) { return false, nil }
	scanner := &collection.Scanner{Pool: r.pool, Locations: locations, Worker: "shelf", Disagree: alone, Out: io.Discard}
	reader := &collection.Reader{Pool: r.pool, Locations: locations, Worker: "shelf", Disagree: alone}
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { scanner.Run(ctx) })
	running.Go(func() { reader.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		running.Wait()
	})
	r.exec(t, "INSERT INTO scans (trigger) VALUES ('start')")
	waitFor(t, "the films to be scanned and read", time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM checked_sources WHERE state = 'present' AND reading_state = 'read'") == len(paths)
	})
	return s
}

// clip writes a six second film, its sound's pitch making it unlike the others.
func (s *shelf) clip(t *testing.T, path string, pitch int) {
	t.Helper()
	testenv.FFmpeg(t)
	out := filepath.Join(s.root, path)
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	subtitled := strings.Contains(path, "Subtitled")
	testenv.CachedFile(t, fixtureCache(t), []string{"transcode-away-v1", strconv.Itoa(pitch), strconv.FormatBool(subtitled)}, ".mkv", out, func(to string) error {
		args := []string{"-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=6",
			"-f", "lavfi", "-i", "sine=frequency=" + strconv.Itoa(pitch) + ":sample_rate=48000:duration=6"}
		if subtitled {
			srt := filepath.Join(t.TempDir(), "lines.srt")
			if err := os.WriteFile(srt, []byte("1\n00:00:01,000 --> 00:00:02,000\nA line\n"), 0o644); err != nil {
				return err
			}
			args = append(args, "-i", srt, "-c:s", "srt")
		}
		run(t, "ffmpeg", append(args, "-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "aac", to)...)
		return nil
	})
}

func (s *shelf) id(t *testing.T, path string) string {
	t.Helper()
	return s.r.stringOf(t, "SELECT id::text FROM media_sources WHERE store_key = '"+path+"'")
}

// claim4K has the film's reading say its picture is 4K, which is what a location's preparer takes.
func (s *shelf) claim4K(t *testing.T, path string) {
	t.Helper()
	picture := uhdSDR
	picture.FrameRate = 24
	reading, err := json.Marshal(media.Reading{Picture: &picture, Tracks: stereo})
	if err != nil {
		t.Fatal(err)
	}
	s.r.exec(t, "UPDATE readings SET tracks = $2 WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)", s.id(t, path), reading)
}

// Bystanders keep a rename or a removal short of most of the location, which a scan would hold instead.
const otherFilm, lastFilm = "Other Film (2003)/Other Film (2003).mkv", "Last Film (2004)/Last Film (2004).mkv"

// noCopy leaves the films' readings nothing for the preparer to copy.
func (s *shelf) noCopy(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		s.r.exec(t, "UPDATE readings SET tracks = '{}' WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)", s.id(t, path))
	}
}

// worker runs a worker that makes the location's copies and subtitles.
func (s *shelf) worker(t *testing.T) (stop func()) {
	t.Helper()
	return s.r.worker(t, func(w *Worker) {
		opened := w.Media
		w.Media = func(name string) (store.Store, error) {
			if do := s.onOpen.Load(); do != nil && name == s.uri {
				(*do)()
			}
			return opened(name)
		}
		w.Slots = 8
	})
}

// preparer is a worker that only prepares the location's copies.
func (s *shelf) preparer() *Worker {
	w := s.r.preparer(s.uri)
	w.Segments = s.r.segments
	return w
}

// during has do run once, when a job of the test's worker first asks for the location's store.
func (s *shelf) during(do func()) {
	once := sync.OnceFunc(do)
	s.onOpen.Store(&once)
}

// whenBothAsk has do run once a copy and a subtitle job both have asked for the location's store, and holds each
// until it has.
func (s *shelf) whenBothAsk(t *testing.T, do func()) {
	var asked atomic.Int32
	done := make(chan struct{})
	both := func() {
		if asked.Add(1) == 2 {
			do()
			close(done)
		}
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Error("only one of the two jobs asked for the location's store")
		}
	}
	s.onOpen.Store(&both)
}

func (s *shelf) rename(t *testing.T, from, to string) {
	if err := os.Rename(filepath.Join(s.root, from), filepath.Join(s.root, to)); err != nil {
		t.Error(err)
	}
}

// foundAs waits for a scan to record the film under its new name, and for a check to see it there.
func (s *shelf) foundAs(t *testing.T, path string) {
	t.Helper()
	waitFor(t, "a scan to record the new name", time.Minute, func() bool {
		return s.r.count(t, "SELECT count(*) FROM media_sources WHERE store_key = $1", path) == 1
	})
	s.retryNow(t)
	waitFor(t, "a check of the file under its new name", time.Minute, func() bool {
		return s.r.count(t, "SELECT count(*) FROM checked_sources WHERE store_key = $1", path) == 1
	})
}

// retryNow passes the while a file is left alone for after it could not be read.
func (s *shelf) retryNow(t *testing.T) {
	t.Helper()
	s.r.exec(t, "UPDATE media_sources SET retry_at = clock_timestamp() WHERE retry_at IS NOT NULL")
}

// attempts is how many failures are held against the film's copies.
func (s *shelf) attempts(t *testing.T) int {
	t.Helper()
	return s.r.count(t, "SELECT COALESCE(sum(attempts), 0) FROM prepared_renditions")
}

func TestAFilmRenamedWhileItIsCopiedCostsNoAttemptAndFinishesUnderItsNewName(t *testing.T) {
	r := newRig(t, nil)
	const film, renamed = "Test Film (2001)/Test Film (2001).mkv", "Test Film (2001)/Test Film (2001) v2.mkv"
	s := newShelf(t, r, film, otherFilm, lastFilm)
	s.claim4K(t, film)
	s.noCopy(t, otherFilm, lastFilm)
	s.during(func() { s.rename(t, film, renamed) })
	stop := s.worker(t)
	preparer := s.preparer()
	r.pass(t, preparer)
	waitFor(t, "the copy of the renamed film to fail", time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed'") == 1
	})
	stop() // The failed job's accounts are settled once its worker has ended.
	if n := s.attempts(t); n != 0 {
		t.Fatalf("a rename during the copy cost %d attempts", n)
	}

	s.worker(t)
	s.foundAs(t, renamed)
	waitFor(t, "the copy to be made under the new name", 2*time.Minute, func() bool {
		r.pass(t, preparer)
		return r.count(t, "SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") > 0
	})
	if n := s.attempts(t); n != 0 {
		t.Errorf("the copy made after the rename has %d attempts against it", n)
	}
}

// subtitleJob waits for the reading of the film to have queued its subtitle job.
func (s *shelf) subtitleJob(t *testing.T, path string) (key string) {
	t.Helper()
	source := strings.ReplaceAll(s.id(t, path), "-", "")
	of := "FROM subtitle_jobs WHERE replace(source_id::text, '-', '') = '" + source + "' AND kind = 'track'"
	waitFor(t, "a subtitle job of "+path, time.Minute, func() bool { return s.r.count(t, "SELECT count(*) "+of) == 1 })
	return s.r.stringOf(t, "SELECT key "+of)
}

// ended waits for the subtitle job to end and says how.
func (s *shelf) ended(t *testing.T, key string) (state string) {
	t.Helper()
	waitFor(t, "the subtitle job to end", time.Minute, func() bool {
		state = s.r.stringOf(t, "SELECT state FROM subtitle_jobs WHERE key = '"+key+"'")
		return state == "done" || state == "failed"
	})
	return state
}

// unread fails the test unless the failed subtitle job counts no attempt and may be run again.
func (s *shelf) unread(t *testing.T, key string) {
	t.Helper()
	if state := s.ended(t, key); state != "failed" {
		t.Fatalf("the subtitle job ended %s while its film could not be read", state)
	}
	if n := s.r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE key = $1 AND attempts = 0 AND NOT permanent", key); n != 1 {
		t.Fatalf("a film that could not be read cost its subtitle job an attempt")
	}
}

// longAgo moves a failed subtitle job's end back past the wait before it is queued again, and short of the day
// after which its row is swept.
func (s *shelf) longAgo(t *testing.T, key string) {
	t.Helper()
	s.r.exec(t, "UPDATE subtitle_jobs SET ended_at = now() - interval '1 hour' WHERE key = $1", key)
}

func TestAFilmRenamedWhileItsSubtitlesAreExtractedCostsNoAttemptAndTheyAreMadeUnderItsNewName(t *testing.T) {
	r := newRig(t, nil)
	const film, renamed = "Subtitled Film (2002)/Subtitled Film (2002).mkv", "Subtitled Film (2002)/Subtitled Film (2002) v2.mkv"
	s := newShelf(t, r, film, otherFilm, lastFilm)
	key := s.subtitleJob(t, film)
	s.during(func() { s.rename(t, film, renamed) })
	s.worker(t)
	s.unread(t, key)

	s.foundAs(t, renamed)
	s.longAgo(t, key)
	// The reader's own pass queues it again.
	waitFor(t, "the subtitles to be extracted under the new name", 2*time.Minute, func() bool {
		return r.stringOf(t, "SELECT state FROM subtitle_jobs WHERE key = '"+key+"'") == "done"
	})
}

func TestAFilmRemovedWhileAJobReadsItCostsNoAttemptAndIsNotQueuedAgain(t *testing.T) {
	r := newRig(t, nil)
	const copied, subtitled = "Test Film (2001)/Test Film (2001).mkv", "Subtitled Film (2002)/Subtitled Film (2002).mkv"
	s := newShelf(t, r, copied, subtitled, otherFilm, lastFilm)
	s.claim4K(t, copied)
	s.noCopy(t, otherFilm, lastFilm)
	key := s.subtitleJob(t, subtitled)
	preparer := s.preparer()
	s.whenBothAsk(t, func() {
		for _, path := range []string{copied, subtitled} {
			if err := os.Remove(filepath.Join(s.root, path)); err != nil {
				t.Error(err)
			}
		}
	})
	stop := s.worker(t)
	r.pass(t, preparer)
	waitFor(t, "the copy of the removed film to fail", time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed'") == 1
	})
	s.unread(t, key)
	waitFor(t, "a scan to hide both removed films", time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM media_sources WHERE state = 'hidden'") == 2
	})
	stop() // The failed copy's accounts are settled once its worker has ended.
	if n := s.attempts(t); n != 0 {
		t.Errorf("a film removed during the copy cost %d attempts", n)
	}

	s.worker(t)
	s.longAgo(t, key)
	r.pass(t, preparer)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Errorf("a removed film's copy was queued again: %v", jobs)
	}
}

func TestStorageTakenAwayDuringJobsCostsNothingAndTheyResumeWhenItIsBack(t *testing.T) {
	t.Run("its folder is gone", func(t *testing.T) { storageTakenAway(t, false) })
	// A disk that is not mounted leaves its mount point there and empty.
	t.Run("an empty mount point is left", func(t *testing.T) { storageTakenAway(t, true) })
}

func storageTakenAway(t *testing.T, mountPointStays bool) {
	r := newRig(t, nil)
	const copied, subtitled = "Test Film (2001)/Test Film (2001).mkv", "Subtitled Film (2002)/Subtitled Film (2002).mkv"
	const waiting = "Waiting Film (2003)/Waiting Film (2003).mkv"
	s := newShelf(t, r, copied, subtitled, waiting)
	s.claim4K(t, copied)
	s.claim4K(t, waiting)
	key := s.subtitleJob(t, subtitled)
	preparer := s.preparer()
	away := s.root + ".away"
	s.whenBothAsk(t, func() {
		if err := os.Rename(s.root, away); err != nil {
			t.Error(err)
		}
		if mountPointStays {
			if err := os.Mkdir(s.root, 0o755); err != nil {
				t.Error(err)
			}
		}
	})
	stop := s.worker(t)
	r.pass(t, preparer) // One film's copy is queued; the others wait their turn.
	waitFor(t, "the copy to fail", 2*time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed'") == 1
	})
	s.unread(t, key)
	stop()

	s.longAgo(t, key)
	idle := s.worker(t) // Nothing is queued unless a worker could take it.
	for range 3 {
		r.pass(t, preparer)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE prepare"); n != 1 {
		t.Errorf("%d copies were queued while the storage was away", n-1)
	}
	idle()
	if n := s.attempts(t); n != 0 {
		t.Errorf("the outage cost the copies %d attempts", n)
	}
	if n := r.count(t, "SELECT count(*) FROM media_sources WHERE unchecked OR missing OR state <> 'present'"); n != 0 {
		t.Errorf("the outage left %d files unchecked or not present", n)
	}

	s.onOpen.Store(nil)
	if mountPointStays {
		if err := os.Remove(s.root); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(away, s.root); err != nil {
		t.Fatal(err)
	}
	s.retryNow(t)
	s.worker(t)
	waitFor(t, "both copies to be made", 3*time.Minute, func() bool {
		r.pass(t, preparer)
		return r.count(t, "SELECT count(DISTINCT source_id) FROM prepared_renditions WHERE ready_at IS NOT NULL") >= 2
	})
	waitFor(t, "the subtitles to be extracted", 2*time.Minute, func() bool {
		return r.stringOf(t, "SELECT state FROM subtitle_jobs WHERE key = '"+key+"'") == "done"
	})
	if n := r.count(t, "SELECT count(*) FROM scans WHERE trigger <> 'start'"); n > 1 {
		t.Errorf("%d scans followed the outage", n)
	}
}

// A copy that fails for a reason of its own still counts.
func TestACopyOfAFilmThatCanBeReadStopsAfterThreeFailures(t *testing.T) {
	r := newRig(t, nil)
	const film = "Test Film (2001)/Test Film (2001).mkv"
	s := newShelf(t, r, film)
	s.claim4K(t, film)
	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, "ffmpeg"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", broken+string(os.PathListSeparator)+os.Getenv("PATH"))
	s.worker(t)
	preparer := s.preparer()
	waitFor(t, "three attempts", 2*time.Minute, func() bool {
		r.pass(t, preparer)
		return r.count(t, "SELECT count(*) FROM prepared_renditions WHERE attempts = $1", preparedAttempts) > 0
	})
}

// unreadable is a films store that says its files are there and does not give their bytes. Once a read has failed,
// stall has it not say either.
type unreadable struct {
	store.Store
	t     *testing.T
	stall bool
	cut   *atomic.Bool
}

func (u unreadable) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	u.cut.Store(true)
	return nil, store.Object{}, fmt.Errorf("%w: the test cuts the read", store.ErrUnreachable)
}

func (u unreadable) Stat(ctx context.Context, key string) (store.Object, error) {
	if !u.stall || !u.cut.Load() {
		return u.Store.Stat(ctx, key)
	}
	if by, bounded := ctx.Deadline(); !bounded || time.Until(by) > 3*time.Second {
		u.t.Errorf("a viewer waiting for a subtitle may wait %v for a store that does not answer", time.Until(by).Round(time.Second))
	}
	<-ctx.Done()
	return store.Object{}, ctx.Err()
}

// unreadableWorker runs a worker to which the location's files are unreadable.
func (s *shelf) unreadableWorker(t *testing.T, stall bool) (stop func()) {
	t.Helper()
	cut := new(atomic.Bool)
	return s.r.worker(t, func(w *Worker) {
		opened := w.Media
		w.Media = func(name string) (store.Store, error) {
			films, err := opened(name)
			if name == s.uri && err == nil {
				films = unreadable{films, t, stall, cut}
			}
			return films, err
		}
		w.Slots = 8
	})
}

// The job's read fails, and the store answers for the file by the time the job has ended.
func TestACopyWhoseReadFailedCostsNoAttemptThoughItsStoreAnswersAfterwards(t *testing.T) {
	r := newRig(t, nil)
	const film = "Test Film (2001)/Test Film (2001).mkv"
	s := newShelf(t, r, film)
	s.claim4K(t, film)
	stop := s.unreadableWorker(t, false)
	r.pass(t, s.preparer())
	waitFor(t, "the copy to fail", time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed'") == 1
	})
	stop()
	if n := s.attempts(t); n != 0 {
		t.Errorf("a read that failed cost the copy %d attempts", n)
	}
	if n := r.count(t, "SELECT count(*) FROM media_sources WHERE retry_at > clock_timestamp()"); n != 1 {
		t.Errorf("%d files are left alone after the failed read, want 1", n)
	}
}

func TestAViewersSubtitleDoesNotWaitLongForAStoreThatDoesNotAnswer(t *testing.T) {
	r := newRig(t, nil)
	const film = "Subtitled Film (2002)/Subtitled Film (2002).mkv"
	s := newShelf(t, r, film)
	key := s.subtitleJob(t, film)
	s.unreadableWorker(t, true)
	s.unread(t, key)
}

// unwritable is a made store that takes nothing.
type unwritable struct{ store.Store }

func (unwritable) Put(context.Context, string, io.Reader) error {
	return fmt.Errorf("%w: the test takes the made store away", store.ErrUnreachable)
}

func TestNoCopyIsTriedAgainAtOnceWhenTheMadeStoreIsAway(t *testing.T) {
	r := newRig(t, nil)
	const first, second = "Test Film (2001)/Test Film (2001).mkv", "Waiting Film (2003)/Waiting Film (2003).mkv"
	s := newShelf(t, r, first, second)
	s.claim4K(t, first)
	s.claim4K(t, second)
	stop := r.worker(t, func(w *Worker) {
		w.Segments, w.SegmentsURI, w.NoHelpers, w.Slots = unwritable{w.Segments}, "file://made", true, 8
	})
	preparer := s.preparer()
	preparer.SegmentsURI = "file://made"
	r.pass(t, preparer)
	waitFor(t, "the copy to fail", time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed'") == 1
	})
	r.pass(t, preparer)
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE prepare"); n != 1 {
		t.Fatalf("%d copies were tried at once with the made store away, want 1", n)
	}
	r.exec(t, "UPDATE transcode_jobs SET ended_at = now() - interval '2 minutes'")
	waitFor(t, "a copy to be tried again a while later", time.Minute, func() bool {
		r.pass(t, preparer)
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE prepare") > 1
	})
	stop()
	if n := s.attempts(t); n != 0 {
		t.Errorf("a made store that is away cost the copies %d attempts", n)
	}
}

// A film's own damage can read like a fault of its store: a track asking past the end of the file.
func TestADamagedTrackOfAFilmThatCanBeReadIsTheFilmsFault(t *testing.T) {
	r := newRig(t, nil)
	const film = "Test Film (2001)/Test Film (2001).mkv"
	s := newShelf(t, r, film)
	source, item := s.id(t, film), r.stringOf(t, "SELECT item_id::text FROM media_sources WHERE store_key = '"+film+"'")
	var w *Worker
	r.worker(t, func(x *Worker) { w = x })
	cut := fmt.Errorf("%w: short range read", store.ErrInterrupted)
	unread := func(failed error) bool {
		return w.filmUnread(context.Background(), time.Now().Add(time.Minute), item, source, "", failed)
	}
	if unread(filmsOwn(fmt.Errorf("%w: %w", library.ErrUnknownPicture, cut))) {
		t.Error("a damaged track was taken for a film that could not be read")
	}
	if !unread(cut) {
		t.Error("a cut read was not taken for a film that could not be read")
	}
}

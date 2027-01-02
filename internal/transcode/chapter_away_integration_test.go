//go:build integration

package transcode

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/store"
)

// What a film or a made store that is out of reach costs the film's chapter pictures: none of the three starts a
// file version has. The jobs, the queueing and the location are real, each job run to its end by the test.

// A film's fourth start gives up, so this many outages tell a counted one from one that is not.
const moreOutagesThanStarts = 4

const chaptersFilm = "Test Film (2001)/Test Film (2001).mkv"

// newChapterShelf is a films location of a film with one chapter, and a worker that makes its pictures.
func newChapterShelf(t *testing.T, r *rig) (*shelf, *Worker) {
	t.Helper()
	s := newShelf(t, r, chaptersFilm, otherFilm, lastFilm)
	r.exec(t, `UPDATE readings SET chapters = '[{"startMs":0,"name":"a"}]'
		WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`, s.id(t, chaptersFilm))
	w := newDirectSubtitleWorker(t, r, nil)
	w.ChapterLocations = []string{s.uri}
	return s, w
}

// due passes the hour a failed chapter job waits, and the while its film is left alone for.
func (s *shelf) due(t *testing.T) {
	t.Helper()
	s.retryNow(t)
	s.hourLater(t)
}

func (s *shelf) hourLater(t *testing.T) {
	t.Helper()
	s.r.exec(t, "UPDATE subtitle_jobs SET ended_at = now() - interval '2 hours' WHERE kind = 'chapters' AND state = 'failed'")
}

// queuedPictures has the worker queue what is due, and counts the chapter jobs that wait.
func (s *shelf) queuedPictures(t *testing.T, w *Worker) int {
	t.Helper()
	if err := w.queueChapterImages(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s.r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters' AND state = 'queued'")
}

func (s *shelf) chapterJob(t *testing.T, w *Worker) subtitleJob {
	t.Helper()
	s.due(t)
	s.queuedPictures(t, w)
	job, key := claimProactive(t, w)
	if key == "" {
		t.Fatalf("no chapter job to run: the row is %s", s.chapterRow(t))
	}
	return job
}

func (s *shelf) chapterRow(t *testing.T) string {
	t.Helper()
	return s.r.stringOf(t, `SELECT COALESCE((SELECT state || ', ' || attempts || ' starts, ' ||
		(SELECT count(*) FROM unnest(keys) k WHERE k <> '') || ' pictures' FROM chapter_images), 'none')`)
}

// run runs the job to its end and wants its chapter row as said.
func (s *shelf) run(t *testing.T, w *Worker, job subtitleJob, row string) {
	t.Helper()
	w.runSubtitle(context.Background(), context.Background(), job)
	if got := s.chapterRow(t); got != row {
		t.Errorf("after the job the row is %s, want %s", got, row)
	}
}

func (s *shelf) held(t *testing.T) int {
	t.Helper()
	return s.r.count(t, "SELECT count(*) FROM media_sources WHERE store_key = $1 AND retry_at > clock_timestamp()", chaptersFilm)
}

const startGivenBack, picturesMade = "making, 0 starts, 0 pictures", "done, 1 starts, 1 pictures"

func TestAStorageOutageCostsChapterPicturesNoStart(t *testing.T) {
	t.Run("its folder is gone", func(t *testing.T) { outageDuringChapterJobs(t, false) })
	t.Run("an empty mount point is left", func(t *testing.T) { outageDuringChapterJobs(t, true) })
}

func outageDuringChapterJobs(t *testing.T, mountPointStays bool) {
	r := newRig(t, nil)
	s, w := newChapterShelf(t, r)
	away := s.root + ".away"
	takeAway := func() {
		if err := os.Rename(s.root, away); err != nil {
			t.Fatal(err)
		}
		if mountPointStays {
			if err := os.Mkdir(s.root, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	bringBack := func() {
		if mountPointStays {
			if err := os.Remove(s.root); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Rename(away, s.root); err != nil {
			t.Fatal(err)
		}
	}

	for range moreOutagesThanStarts {
		job := s.chapterJob(t, w)
		takeAway()
		s.run(t, w, job, startGivenBack)
		if s.held(t) != 1 {
			t.Error("the film is not left alone after its job could not read it")
		}
		s.due(t)
		if n := s.queuedPictures(t, w); n != 0 {
			t.Errorf("%d chapter jobs queued for a location that is away", n)
		}
		bringBack()
	}
	s.run(t, w, s.chapterJob(t, w), picturesMade)

	takeAway()
	s.due(t)
	if n := s.queuedPictures(t, w); n != 0 || s.chapterRow(t) != picturesMade {
		t.Errorf("with the location away %d chapter jobs are queued and the row is %s, want the picture kept", n, s.chapterRow(t))
	}
}

// A film's copy is left alone for longer each time its store does not give it, and its pictures wait with it.
func TestChapterPicturesWaitWithAFilmThatIsLeftAlone(t *testing.T) {
	r := newRig(t, nil)
	s, w := newChapterShelf(t, r)
	s.r.exec(t, "UPDATE media_sources SET retry_at = clock_timestamp() + interval '1 hour' WHERE id = $1::uuid", s.id(t, chaptersFilm))
	if n := s.queuedPictures(t, w); n != 0 {
		t.Errorf("%d chapter jobs queued for a film that is left alone", n)
	}
	s.retryNow(t)
	if n := s.queuedPictures(t, w); n != 1 {
		t.Errorf("%d chapter jobs queued once the film's wait passed, want 1", n)
	}
}

func TestAMissingFilmCostsChapterPicturesNoStart(t *testing.T) {
	r := newRig(t, nil)
	s, w := newChapterShelf(t, r)
	film, gone := filepath.Join(s.root, chaptersFilm), filepath.Join(t.TempDir(), "gone.mkv")
	for range moreOutagesThanStarts {
		job := s.chapterJob(t, w)
		if err := os.Rename(film, gone); err != nil {
			t.Fatal(err)
		}
		s.run(t, w, job, startGivenBack)
		s.due(t)
		if n := s.queuedPictures(t, w); n != 0 {
			t.Errorf("%d chapter jobs queued for a missing film", n)
		}
		if err := os.Rename(gone, film); err != nil {
			t.Fatal(err)
		}
		r.exec(t, "INSERT INTO scans (trigger) VALUES ('request') ON CONFLICT DO NOTHING")
		waitFor(t, "a check of the film that is back", time.Minute, func() bool {
			s.retryNow(t)
			return r.count(t, "SELECT count(*) FROM checked_sources WHERE store_key = $1 AND state = 'present' AND reading_state = 'read'", chaptersFilm) == 1
		})
	}
	s.run(t, w, s.chapterJob(t, w), picturesMade)
}

// awayFor fails one kind of call, as a made store that is out of reach does.
type awayFor struct {
	store.Store
	call string
}

func (a awayFor) fail(call string) error {
	if a.call != call {
		return nil
	}
	return fmt.Errorf("%w: the test takes the made store away", store.ErrUnreachable)
}

func (a awayFor) List(ctx context.Context, prefix string) ([]store.Object, []store.Skipped, error) {
	if err := a.fail("list"); err != nil {
		return nil, nil, err
	}
	return a.Store.List(ctx, prefix)
}

func (a awayFor) Delete(ctx context.Context, key string) error {
	if err := a.fail("delete"); err != nil {
		return err
	}
	return a.Store.Delete(ctx, key)
}

func (a awayFor) Put(ctx context.Context, key string, body io.Reader) error {
	if err := a.fail("put"); err != nil {
		return err
	}
	return a.Store.Put(ctx, key, body)
}

func TestAMadeStoreThatIsAwayCostsChapterPicturesNoStart(t *testing.T) {
	for _, call := range []string{"list", "delete", "put"} {
		t.Run(call, func(t *testing.T) { madeStoreAwayDuringChapterJobs(t, call) })
	}
}

func madeStoreAwayDuringChapterJobs(t *testing.T, call string) {
	r := newRig(t, nil)
	s, w := newChapterShelf(t, r)
	var away atomic.Bool
	opened := w.Media
	w.Media = func(name string) (store.Store, error) {
		assets, err := opened(name)
		if name == r.sources.Made && err == nil && away.Load() {
			return awayFor{assets, call}, nil
		}
		return assets, err
	}
	// A picture nothing names, which a job removes before it makes any.
	made, err := opened(r.sources.Made)
	if err != nil {
		t.Fatal(err)
	}
	if err := made.Put(context.Background(), "chapters/"+s.id(t, chaptersFilm)+"/stale", strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	away.Store(true)
	for range moreOutagesThanStarts {
		s.run(t, w, s.chapterJob(t, w), startGivenBack)
	}
	away.Store(false)
	s.run(t, w, s.chapterJob(t, w), picturesMade)
}

// A file that can be read and still stops its job, as one that crashes ffmpeg does, has three starts and no more.
func TestAFilmThatStopsItsChapterJobEveryTimeIsGivenUp(t *testing.T) {
	r := newRig(t, nil)
	s, w := newChapterShelf(t, r)
	crashing := t.TempDir()
	if err := os.WriteFile(filepath.Join(crashing, "ffmpeg"), []byte("#!/bin/sh\nkill -9 $$\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", crashing+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, row := range []string{"making, 1 starts, 0 pictures", "making, 2 starts, 0 pictures", "making, 3 starts, 0 pictures", "done, 3 starts, 0 pictures"} {
		s.run(t, w, s.chapterJob(t, w), row)
	}
	s.due(t)
	if n := s.queuedPictures(t, w); n != 0 {
		t.Errorf("%d chapter jobs queued for a file that was given up", n)
	}
	if s.held(t) != 0 {
		t.Error("the film is left alone for its own damage")
	}
}

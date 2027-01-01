//go:build integration

package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/library/librarytest/storetest"

	"github.com/google/uuid"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/testenv"
)

// A worker queues the chapter jobs itself and makes one film's pictures at a
// time, and a viewer's subtitle is extracted at once, not after them.
func TestAWorkerMakesOnePictureAtATime(t *testing.T) {
	testenv.FFmpeg(t)
	r := newRig(t, nil)
	source, assets := r.track(t)
	const films = 3
	made := filmVersion(t)
	for range films {
		id := uuid.NewString()
		r.addFilm(t, id, made, media.Reading{Picture: &media.Picture{Index: 0}}, []byte(`[{"startMs":0,"name":"a"}]`))
	}

	// Every chapter job's ffmpeg waits for a file the test writes, so a job is
	// still running when the subtitle is asked for, whatever the machine.
	real := testenv.FFmpeg(t)
	dir := t.TempDir()
	gate := filepath.Join(dir, "go")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *image2pipe*) while [ ! -e %q ]; do sleep 0.1; done;; esac\nexec %q \"$@\"\n", gate, real)
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	open := func() {
		if err := os.WriteFile(gate, nil, 0o644); err != nil && !errors.Is(err, os.ErrExist) {
			t.Error(err)
		}
	}
	t.Cleanup(open)
	r.worker(t, nil)
	j := r.jobs(t)

	running := func() int {
		return r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters' AND state = 'running'")
	}
	queued := func() int {
		return r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters' AND state = 'queued'")
	}
	// The rig's own item has no chapters.
	waitFor(t, "one chapter job running and the rest queued", 20*time.Second, func() bool { return running() == 1 && queued() == films-1 })

	// A subtitle that waited behind the chapter pictures would wait for the gate,
	// which only this test opens: the minute only stops that hang.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := FetchSubtitle(ctx, r.pool, j.Hub, assets, r.spec.Item, source, 2); err != nil {
		t.Fatalf("the subtitle was not read while a chapter picture was being made: %v", err)
	}
	open()

	most := 0
	waitFor(t, "every chapter job to end", 60*time.Second, func() bool {
		most = max(most, running())
		return r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters' AND state = 'done'") == films
	})
	if most > 1 {
		t.Errorf("%d chapter jobs ran at once", most)
	}
	if n := r.count(t, "SELECT count(*) FROM chapter_images WHERE state = 'done' AND keys[1] <> ''"); n != films {
		t.Errorf("%d films have a picture, want %d", n, films)
	}
}

func (r *rig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// A chapter job that fails because a store does is logged as a chapter-image
// failure with the item's id, not as a subtitle extraction, and ends failed.
func TestChapterImageFailureIsLoggedAsOne(t *testing.T) {
	r := newRig(t, nil)
	var logged bytes.Buffer
	r.log = slog.New(slog.NewTextHandler(&logged, nil))
	item := r.spec.Item
	r.updateReadings(t, `tracks = '{"picture":{"index":0},"tracks":[],"attachments":[]}', chapters = '[{"startMs":0,"name":"a"}]'`)
	// A file where the pictures' directory should be: the asset store can't write.
	assets := strings.TrimPrefix(r.sources.Made, "file://")
	// The directory is shared with other tests: put it back as it was.
	blocker := filepath.Join(assets, "chapters")
	os.RemoveAll(blocker)
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(blocker) })
	r.worker(t, nil)
	if err := library.EnqueueChapterImages(context.Background(), r.pool, r.chapterSettings(t)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the chapter job to fail", 30*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters' AND state = 'failed'") == 1
	})
	text := logged.String()
	if !strings.Contains(text, "chapter image job failed") || !strings.Contains(text, "item="+r.stringOf(t, "SELECT id::text FROM items")) {
		t.Errorf("the failure was not logged as a chapter-image failure with the item id (%s):\n%s", item, text)
	}
	if strings.Contains(text, "subtitle extraction failed") {
		t.Errorf("logged as a subtitle failure:\n%s", text)
	}
}

func (r *rig) stringOf(t *testing.T, sql string) string {
	t.Helper()
	var value string
	if err := r.pool.QueryRow(context.Background(), sql).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

// A worker that is stopping does not give back the attempt of the chapter job
// it cut off, or restarts would make starts unbounded; the job is queued again.
func TestStoppingAWorkerKeepsTheChapterAttempt(t *testing.T) {
	r := newRig(t, nil)
	r.updateReadings(t, `tracks = '{"picture":{"index":0},"tracks":[],"attachments":[]}', chapters = '[{"startMs":0,"name":"a"}]'`)
	real := testenv.FFmpeg(t)
	dir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *image2pipe*) exec sleep 60;; esac\nexec %q \"$@\"\n", real)
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	stop := r.worker(t, nil)
	if err := library.EnqueueChapterImages(context.Background(), r.pool, r.chapterSettings(t)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to start making", 20*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM chapter_images WHERE state = 'making' AND attempts = 1") == 1
	})
	stop()
	if n := r.count(t, "SELECT attempts FROM chapter_images"); n != 1 {
		t.Errorf("%d attempts after the worker stopped, want 1", n)
	}
	if n := r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters' AND state = 'queued'"); n != 1 {
		t.Errorf("%d chapter jobs queued after the worker stopped, want 1", n)
	}
}

// The pictures of a source that is gone are deleted by a worker, which can't
// look the source up: the job reads the library from the row.
func TestAWorkerDeletesThePicturesOfARemovedSource(t *testing.T) {
	r := newRig(t, nil)
	ghost := uuid.NewString()
	assets, err := storetest.Open(r.sources.Made)
	if err != nil {
		t.Fatal(err)
	}
	key := "chapters/" + ghost + "/dir/0.jpg"
	if err := assets.Put(context.Background(), key, strings.NewReader("jpeg")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { assets.Delete(context.Background(), key) })
	r.exec(t, `INSERT INTO chapter_images (source_id, etag, state, attempts, keys) VALUES ($1, 'e', 'done', 1, ARRAY[$2])`, ghost, key)
	r.worker(t, nil)
	if err := library.EnqueueChapterImages(context.Background(), r.pool, r.chapterSettings(t)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to be done", 30*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters' AND state = 'done'") == 1
	})
	if found, _, _ := assets.List(context.Background(), "chapters/"+ghost+"/"); len(found) != 0 {
		t.Errorf("%d pictures left", len(found))
	}
	if n := r.count(t, "SELECT count(*) FROM chapter_images"); n != 0 {
		t.Errorf("%d rows left", n)
	}
}

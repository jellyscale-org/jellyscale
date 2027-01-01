//go:build integration

package transcode

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// pacedFilm is a film store that gives its bytes no faster than rate a second.
type pacedFilm struct {
	store.Store
	rate float64
}

func (f pacedFilm) Open(ctx context.Context, key string, offset int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := f.Store.Open(ctx, key, offset, version)
	if err != nil {
		return nil, object, err
	}
	return &pacedBody{ReadCloser: body, ctx: ctx, rate: f.rate}, object, nil
}

type pacedBody struct {
	io.ReadCloser
	ctx  context.Context
	rate float64
}

func (b *pacedBody) Read(p []byte) (int, error) {
	p = p[:min(len(p), 16<<10)]
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(time.Duration(float64(len(p)) / b.rate * float64(time.Second))):
	}
	return b.ReadCloser.Read(p)
}

// Which side a job waits on, with the real ffmpeg reading its film as a job does: only a slow film leaves the
// worker's read of it in flight, and a slow or paced ffmpeg leaves the worker waiting on ffmpeg instead. Each case
// makes the film at under half its speed, by construction: nothing here depends on how fast the machine is.
func TestOnlyASlowFilmIsCalledOne(t *testing.T) {
	ffmpeg := testenv.FFmpeg(t)
	const seconds = 40
	dir := t.TempDir()
	// Big enough that the sockets between the worker and ffmpeg never hold all of it.
	testenv.CachedFile(t, fixtureCache(t), []string{"film-read-wait-v1"}, ".mkv", filepath.Join(dir, "film.mkv"), func(out string) error {
		run(t, "ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=40",
			"-c:v", "mjpeg", "-q:v", "2", out)
		return nil
	})
	films := store.NewPosix(dir)
	object, err := films.Stat(context.Background(), "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name          string
		films         store.Store
		before, after []string // ffmpeg's arguments before and after its input.
		want          string
	}{
		{name: "slow film", films: pacedFilm{films, 0.4 * float64(object.Size) / seconds}, want: "film"},
		{name: "slow encoder", films: films, after: []string{"-vf", "realtime=speed=0.4"}},
		{name: "paced input", films: films, before: []string{"-readrate", "0.4"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			read := &readWatch{}
			job := &progress{now: time.Now, began: time.Now()}
			job.watch(read)
			input, closeInput, err := store.InputWatched(ctx, test.films, "film.mkv", object.Size, object.ETag, read.fail, read)
			if err != nil {
				t.Fatal(err)
			}
			defer closeInput()
			args := append([]string{"-nostdin", "-v", "error", "-progress", "pipe:1", "-probesize", "1M", "-analyzeduration", "1M"}, test.before...)
			args = append(append(append(args, "-i", input), test.after...), "-f", "null", "-")
			cmd := exec.CommandContext(ctx, ffmpeg, args...)
			cmd.Stdout, cmd.Stderr = job, os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				cancel()
				_ = cmd.Wait() // Killed by the cancel.
			}()
			var speed float64
			waitFor(t, "a whole window of the job's speed", 50*time.Second, func() bool {
				var ok bool
				speed, ok = job.speedOver(speedWindow)
				return ok
			})
			if speed >= 1 {
				t.Fatalf("the job makes the film at %.2f of its speed, so the case shows nothing", speed)
			}
			if got := newUploadWatch().slowCause(job); got != test.want {
				t.Errorf("slow cause %q, want %q", got, test.want)
			}
		})
	}
}

// A worker whose film store is slow says so on the job's row, and the spec's record then names the film.
func TestAWorkerHeldByASlowFilmRecordsIt(t *testing.T) {
	s := newRig(t, nil)
	films := store.NewPosix(film(t))
	slowFilm := pacedFilm{films, 0.4 * float64(filmVersion(t).Size) / 90}
	s.worker(t, func(w *Worker) {
		w.Media = func(uri string) (store.Store, error) {
			if uri == "file://"+film(t) {
				return slowFilm, nil
			}
			return storetest.Open(uri)
		}
	})
	j := s.jobs(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	asked := make(chan struct{})
	go func() {
		defer close(asked)
		_, _ = j.Segment(ctx, s.spec, s.hash, s.viewer("p"), 0, 0) // The ask only starts the job.
	}()
	defer func() { cancel(); <-asked }()
	waitFor(t, "the job to be called held by its film", time.Minute, func() bool {
		return s.count(t, `SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND slow_cause = 'film'`) == 1
	})
	cause, _, err := j.MakeSlow(context.Background(), s.hash, "")
	if err != nil || cause != "film" {
		t.Errorf("the spec's record names %q, %v; want film", cause, err)
	}
}

// The film is named only where no job of the spec says otherwise: a mixed case is the machine's.
func TestTheSpecRecordNamesTheFilmOnlyWhereNoJobSaysOtherwise(t *testing.T) {
	s := newRig(t, nil)
	type job struct{ state, cause string }
	for _, test := range []struct {
		name string
		jobs []job
		want string
	}{
		{"one job on a slow film", []job{{"running", "film"}}, "film"},
		{"both of a pair on a slow film", []job{{"running", "film"}, {"running", "film"}}, "film"},
		{"an ended job on a slow film", []job{{"done", "film"}}, "film"},
		{"a pair of which one says nothing", []job{{"running", "film"}, {"running", ""}}, "machine"},
		{"a job that failed for the machine", []job{{"running", "film"}, {"failed", "machine"}}, "machine"},
		{"the made location too", []job{{"running", "film"}, {"running", "store"}}, "store"},
		{"no evidence", []job{{"running", ""}}, "machine"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := s.pool.Exec(context.Background(), "TRUNCATE transcode_jobs, spec_generations CASCADE"); err != nil {
				t.Fatal(err)
			}
			for i, job := range test.jobs {
				// Each is a piece of its own, as a pair's jobs are.
				if _, err := s.pool.Exec(context.Background(), `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, slow_cause, helper, ended_at)
					VALUES ($1, '{}', 'a', $2, $2, $3, $4, $2 > 0, CASE WHEN $3 = 'running' THEN NULL ELSE now() END)`, s.hash, i*4, job.state, job.cause); err != nil {
					t.Fatal(err)
				}
			}
			cause, _, err := s.jobs(t).MakeSlow(context.Background(), s.hash, "")
			if err != nil || cause != test.want {
				t.Errorf("the spec's record names %q, %v; want %q", cause, err, test.want)
			}
		})
	}
}

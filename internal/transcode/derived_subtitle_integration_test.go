//go:build integration

package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// The text of the PGS track of imageFilm (stream 2) as ocrReader reads its two cues.
const derivedFilmText = `WEBVTT

00:00:06.000 --> 00:00:10.000
line 1

00:00:22.000 --> 00:00:30.000
line 2

`

// ocrReader is the picture reader of the workers of these tests. It names each
// picture of a read after its place in the read, counts the reads, and fails them
// while it is told to.
type ocrReader struct {
	mu      sync.Mutex
	reads   int
	failing error
}

func (o *ocrReader) Check(string) error { return nil }

func (o *ocrReader) Read(_ context.Context, _ string, pictures [][]byte) ([]string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reads++
	if o.failing != nil {
		return nil, o.failing
	}
	texts := make([]string, len(pictures))
	for i := range texts {
		texts[i] = fmt.Sprintf("line %d", i+1)
	}
	return texts, nil
}

func (o *ocrReader) fail(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failing = err
}

func (o *ocrReader) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.reads
}

// derivedFilm is a rig with a film whose PGS track is stream 2, and workers that
// read its pictures with reader.
type derivedFilm struct {
	r      *rig
	source media.Source
	assets store.Store
	reader *ocrReader
	jobs   *Jobs
}

func newDerivedFilm(t *testing.T, workers int) derivedFilm {
	t.Helper()
	r := newRig(t, nil)
	source, assets := r.useImageFilm(t, "copy")
	return r.deriving(t, source, assets, workers)
}

func (r *rig) deriving(t *testing.T, source media.Source, assets store.Store, workers int) derivedFilm {
	t.Helper()
	reader := &ocrReader{}
	for range workers {
		r.worker(t, func(w *Worker) { w.Pictures = reader })
	}
	jobs := r.jobs(t)
	jobs.Segments, jobs.SegmentsURI = assets, r.sources.Made
	return derivedFilm{r: r, source: source, assets: assets, reader: reader, jobs: jobs}
}

// ask opens the text of stream index as a viewer who selected it does.
func (d derivedFilm) ask(t *testing.T, index int) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	body, err := d.jobs.OpenDerivedWebVTT(ctx, ctx, d.r.spec.Item, d.source.ID, d.source.ETag, index)
	if err != nil {
		return "", err
	}
	defer body.Close()
	text, err := io.ReadAll(body)
	return string(text), err
}

// ended has the job of the track end the time ago, as the clock would after it.
func (d derivedFilm) ended(t *testing.T, ago time.Duration) {
	t.Helper()
	d.r.exec(t, "UPDATE subtitle_jobs SET ended_at = ended_at - $1::interval", fmt.Sprintf("%d seconds", int(ago.Seconds())))
}

// Many requests, on two replicas' worth of workers, read the track once, and the
// text they are given is the one that is stored for every ask after them.
func TestOneDerivationForManyRequests(t *testing.T) {
	d := newDerivedFilm(t, 2)
	var wg sync.WaitGroup
	texts := make([]string, 20)
	errs := make([]error, len(texts))
	for i := range texts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			texts[i], errs[i] = d.ask(t, 2)
		}()
	}
	wg.Wait()
	for i, text := range texts {
		if errs[i] != nil || text != derivedFilmText {
			t.Fatalf("request %d: %q, %v", i, text, errs[i])
		}
	}
	if n := d.reader.count(); n != 1 {
		t.Errorf("%d reads of the pictures, want 1", n)
	}
	if n := d.r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'track' AND state = 'done' AND key = $1", subtitles.DerivedKey(d.source, 2)); n != 1 {
		t.Errorf("%d finished jobs for the track", n)
	}
	// Stored: another ask is answered from the store, and queues nothing.
	if text, err := d.ask(t, 2); err != nil || text != derivedFilmText || d.reader.count() != 1 || d.r.count(t, "SELECT count(*) FROM subtitle_jobs") != 1 {
		t.Errorf("a stored track: %q, %v, %d reads", text, err, d.reader.count())
	}
}

// A stream that is not a picture track of the film, and a version of the film that
// is not its own, are refused without a job: nothing is read for them.
func TestNoDerivationForWhatIsNotAPictureTrack(t *testing.T) {
	d := newDerivedFilm(t, 1)
	// Stream 1 is the film's audio.
	if _, err := d.ask(t, 1); !errors.Is(err, ErrUnreadable) {
		t.Errorf("the audio stream: %v, want ErrUnreadable", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := d.jobs.OpenDerivedWebVTT(ctx, ctx, d.r.spec.Item, d.source.ID, "another version", 2); !errors.Is(err, ErrUnreadable) {
		t.Errorf("another version of the film: %v, want ErrUnreadable", err)
	}
	if n := d.r.count(t, "SELECT count(*) FROM subtitle_jobs"); n != 0 || d.reader.count() != 0 {
		t.Errorf("%d jobs and %d reads for what has no text to read", n, d.reader.count())
	}
}

// A failure that is not the film's is the job's alone: the asks that follow it
// within the failure memory are told so without a run, and the first after it runs
// the job again. The same for a result that was stored and is gone.
func TestAFailedDerivationIsRunAgainOnlyAfterTheFailureMemory(t *testing.T) {
	d := newDerivedFilm(t, 1)
	d.reader.fail(errors.New("the reader was killed"))
	if _, err := d.ask(t, 2); !errors.Is(err, ErrJobFailed) {
		t.Fatalf("a failed read: %v, want ErrJobFailed", err)
	}
	if state, _, permanent, _ := d.r.trackJob(t); state != "failed" || permanent {
		t.Errorf("the job is %s, permanent %v: a failure of the reader is not the film's", state, permanent)
	}
	d.reader.fail(nil)
	if _, err := d.ask(t, 2); !errors.Is(err, ErrJobFailed) || d.reader.count() != 1 {
		t.Fatalf("an ask within the failure memory: %v after %d reads, want ErrJobFailed and no read", err, d.reader.count())
	}
	d.ended(t, time.Minute)
	if text, err := d.ask(t, 2); err != nil || text != derivedFilmText || d.reader.count() != 2 {
		t.Fatalf("an ask after the failure memory: %q, %v after %d reads, want the text from a second read", text, err, d.reader.count())
	}

	// The text is lost from the store.
	if err := d.assets.Delete(context.Background(), subtitles.DerivedKey(d.source, 2)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ask(t, 2); !errors.Is(err, ErrJobFailed) || d.reader.count() != 2 {
		t.Fatalf("a lost text within the failure memory: %v after %d reads, want ErrJobFailed and no read", err, d.reader.count())
	}
	d.ended(t, time.Minute)
	if text, err := d.ask(t, 2); err != nil || text != derivedFilmText || d.reader.count() != 3 {
		t.Fatalf("a lost text after the failure memory: %q, %v after %d reads, want the text from a third read", text, err, d.reader.count())
	}
}

// A film that is cut short is refused for good: the PGS track stays listed and
// playable, and the film is not read again by each ask, whether or not the
// failure memory of a job that is not the film's has passed.
func TestAFilmCutShortIsRefusedForGood(t *testing.T) {
	r := newRig(t, nil)
	r.useImageFilm(t, "copy")
	whole, err := os.ReadFile(filepath.Join(film(t), "image.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(film(t), "cut.mkv"), whole[:len(whole)*6/10], 0o644); err != nil {
		t.Fatal(err)
	}
	r.useFile(t, "cut.mkv")
	source, found, err := r.sources.Source(context.Background(), r.spec.Item, "")
	if err != nil || !found {
		t.Fatalf("source: %v %v", found, err)
	}
	if _, ok := subtitles.OCRPack(source, 2); !ok {
		t.Fatalf("the cut film has no PGS track to read: %+v", source.Streams)
	}
	assets, err := storetest.Open(source.AssetStoreURI)
	if err != nil {
		t.Fatal(err)
	}
	d := r.deriving(t, source, assets, 1)
	if _, err := d.ask(t, 2); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("a film cut short: %v, want ErrUnreadable", err)
	}
	state, _, permanent, reason := r.trackJob(t)
	if state != "failed" || !permanent {
		t.Fatalf("the job is %s, permanent %v (%s), want a failure for good", state, permanent, reason)
	}
	d.ended(t, time.Hour)
	if _, err := d.ask(t, 2); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("an ask after the failure memory: %v, want ErrUnreadable", err)
	}
	// The job did not run again, which would have ended it just now.
	if n := r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'track' AND state = 'failed' AND permanent AND ended_at < now() - interval '30 minutes'"); n != 1 {
		t.Errorf("the film was tried again: its job ended just now")
	}
	// Not the track's doing, so it is still in the film's list: a viewer can have its pictures.
	listed, found, err := r.sources.Source(context.Background(), r.spec.Item, "")
	if err != nil || !found {
		t.Fatalf("source: %v %v", found, err)
	}
	for _, stream := range listed.Streams {
		if stream.Index == 2 && stream.Unreadable {
			t.Error("the PGS track of the film is marked unreadable by the failure of its text")
		}
	}
}

// The cues of a film whose clock starts late are at the times of the viewer's.
func TestTheDerivedCuesAreAtTheTimesOfTheFilmsStart(t *testing.T) {
	r := newRig(t, nil)
	source, assets := r.useImageFilm(t, "copy")
	r.updateReadings(t, "start_ms = $1", int64(2000))
	source, found, err := r.sources.Source(context.Background(), r.spec.Item, source.ID)
	if err != nil || !found || source.StartMs != 2000 {
		t.Fatalf("the film starts at %d ms: %v %v", source.StartMs, found, err)
	}
	d := r.deriving(t, source, assets, 1)
	text, err := d.ask(t, 2)
	want := "WEBVTT\n\n00:00:04.000 --> 00:00:08.000\nline 1\n\n00:00:20.000 --> 00:00:28.000\nline 2\n\n"
	if err != nil || text != want {
		t.Errorf("%q, %v, want %q", text, err, want)
	}
}

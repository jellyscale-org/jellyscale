//go:build integration

package transcode

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
)

var (
	cueOne   = shown{start: 5_000, end: 9_000, window: 0, x: 660, y: 100, width: 600, height: 120}
	cueTwo   = shown{start: 301_000, end: 305_000, window: 1, x: 660, y: 100, width: 600, height: 120}
	cueThree = shown{start: 610_000, end: 614_000, window: 2, x: 660, y: 860, width: 600, height: 120}
)

// Twenty asks for one track's cues meet two workers that could each read them: the track is read
// once, window by window in order, and each pack is stored before the manifest that lists it.
func TestOneReadOfTheCuesForManyAsks(t *testing.T) {
	b := newBitmapFilm(t, threeWindows)
	b.startWorker(t)
	b.startWorker(t)
	var asking sync.WaitGroup
	for range 20 {
		asking.Add(1)
		go func() {
			defer asking.Done()
			if _, err := b.manifest(); err != nil && !errors.Is(err, ErrNotYetRead) {
				t.Errorf("asking for the manifest: %v, want it or ErrNotYetRead", err)
			}
		}()
	}
	asking.Wait()
	b.waitRead(t)

	if got := b.puts.windows(t); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("the packs were stored in the order %v, want each of the three windows once, from the first", got)
	}
	if n := b.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'track'"); n != 1 {
		t.Errorf("%d jobs read the track, want 1", n)
	}
	if state, attempts, permanent, reason := b.trackJob(t); state != "done" || attempts != 1 || permanent || reason != "" {
		t.Errorf("the job is %s after %d attempts (permanent %v, %q), want done at the first", state, attempts, permanent, reason)
	}
	if unlisted := b.puts.unlistedPacks(); len(unlisted) != 0 {
		t.Errorf("a manifest listed a pack that was not stored: %v", unlisted)
	}
	manifest, err := b.manifest()
	if err != nil {
		t.Fatal(err)
	}
	checkShape(t, manifest, 3, []int{0, 1, 2}, true)
	b.checkCues(t, manifest, []shown{cueOne, cueTwo, cueThree})
}

// A viewer who asks for a pack moves its window to the front of the job's reading, whichever the job
// has read and however far it is into the film; the windows nobody asked for follow, from the first.
func TestAPackAskedForIsReadNext(t *testing.T) {
	t.Run("asked before the job runs", func(t *testing.T) {
		b := newBitmapFilm(t, threeWindows)
		// No worker yet, so what the asks say waits in the job's row. Window 1 is asked, then 2, then 1 again
		// (twice, which changes nothing the second time).
		for _, window := range []int{-1, 1, 2, 1, 1} {
			var err error
			if window < 0 {
				_, err = b.manifest()
			} else {
				_, err = b.pack(window)
			}
			if !errors.Is(err, ErrNoSubtitleWorker) {
				t.Fatalf("asking for window %d before it is read without a worker: %v, want ErrNoSubtitleWorker at once", window, err)
			}
		}
		if got := b.wanted(t); !slices.Equal(got, []int32{2, 1}) {
			t.Fatalf("the windows asked for, the last last, are %v, want [2 1]", got)
		}
		// An app asking for the window that is next already, as one that waits for it does every
		// second, writes nothing: the row is the same version of itself after the ask.
		const version = "SELECT xmin::text FROM subtitle_jobs WHERE kind = 'track'"
		before := b.stringOf(t, version)
		if _, err := b.pack(1); !errors.Is(err, ErrNoSubtitleWorker) {
			t.Fatalf("asking again for window 1 without a worker: %v, want ErrNoSubtitleWorker", err)
		}
		if after := b.stringOf(t, version); after != before {
			t.Errorf("asking again for the window that is next wrote the job's row (version %s, was %s)", after, before)
		}
		b.startWorker(t)
		b.waitRead(t)
		if got := b.puts.windows(t); !slices.Equal(got, []int{1, 2, 0}) {
			t.Errorf("the packs were stored in the order %v, want the one asked for last, the one before it, then the rest: [1 2 0]", got)
		}
		if got := b.wanted(t); len(got) != 0 {
			t.Errorf("the job is done and still wants windows %v", got)
		}
	})

	t.Run("asked while the job reads", func(t *testing.T) {
		b := newBitmapFilm(t, threeWindows)
		first, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		b.puts.before(func(ctx context.Context, key string) error {
			if key == subtitles.BitmapWindowKey(b.src, b.track, 0) {
				once.Do(func() { close(first) })
				select { // The job is in the middle of window 0.
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
		b.startWorker(t)
		if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
			t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
		}
		<-first
		if _, err := b.pack(2); !errors.Is(err, ErrNotYetRead) {
			t.Fatalf("asking for window 2 while the job reads window 0: %v, want ErrNotYetRead at once", err)
		}
		close(release)
		b.waitRead(t)
		if got := b.puts.windows(t); !slices.Equal(got, []int{0, 2, 1}) {
			t.Errorf("the packs were stored in the order %v, want the window being read, the one asked for, then the rest: [0 2 1]", got)
		}
	})
}

// A pack the store lost is read again when a viewer asks for it, but not at every ask: a track the store keeps
// losing costs a read in thirty seconds, as a failed text extraction does.
func TestALostPackIsReadAgainWhenAsked(t *testing.T) {
	b := newBitmapFilm(t, threeWindows)
	b.startWorker(t)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitRead(t)
	whole, err := b.manifest()
	if err != nil {
		t.Fatal(err)
	}
	pack, err := b.pack(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.NewPosix(b.assets).Delete(context.Background(), subtitles.BitmapWindowKey(b.src, b.track, 1)); err != nil {
		t.Fatal(err)
	}

	if _, err := b.pack(1); !errors.Is(err, ErrJobFailed) {
		t.Fatalf("asking for the lost pack: %v, want ErrJobFailed at once", err)
	}
	if state, attempts, _, _ := b.trackJob(t); state != "done" || attempts != 1 {
		t.Errorf("the job is %s after %d attempts straight after its last read, want it left alone", state, attempts)
	}
	b.forgetFailures(t)
	if _, err := b.pack(1); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("asking for the lost pack a while later: %v, want ErrNotYetRead at once", err)
	}
	b.waitRead(t)

	if got := b.puts.windows(t); !slices.Equal(got, []int{0, 1, 2, 1}) {
		t.Errorf("the packs were stored in the order %v, want only the lost one again: [0 1 2 1]", got)
	}
	if again, err := b.pack(1); err != nil || !slices.Equal(again, pack) {
		t.Errorf("the pack read again is %d bytes (%v), want the %d bytes it was", len(again), err, len(pack))
	}
	if again, err := b.manifest(); err != nil || !reflect.DeepEqual(again, whole) {
		t.Errorf("the manifest after the second read is %+v (%v), want the one before it %+v", again, err, whole)
	}
}

// A read that fails midway has stored the windows it read, and the manifest that lists them is served. Its next
// run, which an ask after thirty seconds starts, goes on from them and does not read them again.
func TestAFailedReadGoesOnFromTheManifestItLeft(t *testing.T) {
	b := newBitmapFilm(t, threeWindows)
	b.puts.before(func(_ context.Context, key string) error {
		if key == subtitles.BitmapWindowKey(b.src, b.track, 1) {
			return errors.New("the store went away")
		}
		return nil
	})
	b.startWorker(t)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitJob(t, "failed")
	state, attempts, permanent, reason := b.trackJob(t)
	if state != "failed" || attempts != 1 || permanent || !strings.Contains(reason, "the store went away") {
		t.Errorf("the job is %s after %d attempts (permanent %v, %q), want failed for the store's reason, not for good", state, attempts, permanent, reason)
	}
	partial, err := b.manifest()
	if err != nil {
		t.Fatalf("the manifest of the windows read before the failure: %v", err)
	}
	checkShape(t, partial, 3, []int{0}, false)
	b.checkCues(t, partial, []shown{cueOne})

	if _, err := b.pack(1); !errors.Is(err, ErrJobFailed) {
		t.Fatalf("asking for a window the failed read did not store: %v, want ErrJobFailed at once", err)
	}
	if state, attempts, _, _ := b.trackJob(t); state != "failed" || attempts != 1 {
		t.Errorf("the job is %s after %d attempts straight after its failure, want it left alone", state, attempts)
	}

	b.puts.before(nil)
	b.forgetFailures(t)
	if _, err := b.pack(1); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("asking again a while later: %v, want ErrNotYetRead at once", err)
	}
	b.waitRead(t)
	if got := b.puts.windows(t); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("the packs were stored in the order %v, want the first window once and the rest after the failure: [0 1 2]", got)
	}
	whole, err := b.manifest()
	if err != nil {
		t.Fatal(err)
	}
	checkShape(t, whole, 3, []int{0, 1, 2}, true)
	b.checkCues(t, whole, []shown{cueOne, cueTwo, cueThree})
}

// The cues are on the clock a viewer's player is set to by the file's start (cue time = time in the file less the
// start the playback gives), whichever window that puts them in: a cue 301 s into the file of a film that starts
// at 2 s is in the first window, and the second window, which nothing starts in, is a pack of nothing.
func TestTheCuesAreOnTheCueClock(t *testing.T) {
	b := newBitmapFilm(t, threeWindows)
	b.updateReadings(t, "start_ms = $1", int64(2000))
	b.startWorker(t)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitRead(t)
	manifest, err := b.manifest()
	if err != nil {
		t.Fatal(err)
	}
	checkShape(t, manifest, 3, []int{0, 1, 2}, true)
	b.checkCues(t, manifest, []shown{
		{start: 3_000, end: 7_000, window: 0, x: 660, y: 100, width: 600, height: 120},
		{start: 299_000, end: 303_000, window: 0, x: 660, y: 100, width: 600, height: 120},
		{start: 608_000, end: 612_000, window: 2, x: 660, y: 860, width: 600, height: 120},
	})
	if pack, err := b.pack(1); err != nil || len(pack) != 0 {
		t.Errorf("the pack of the window no cue starts in is %d bytes (%v), want an empty pack that answers", len(pack), err)
	}
}

// What is not one of the pinned copy's picture tracks, or is not the copy the playback was made for, or is
// not a window of the film, is refused, and costs the workers nothing.
func TestWhatIsNotAPictureTrackIsRefusedWithoutAJob(t *testing.T) {
	b := newBitmapFilm(t, threeWindows)
	ctx := context.Background()
	for _, index := range []int{0, 1, 3, 99} { // The film's video, its sound, and two that are none.
		if _, err := b.stream.OpenBitmapManifest(ctx, b.spec.Item, b.src.ID, b.src.ETag, index); !errors.Is(err, ErrUnreadable) {
			t.Errorf("the manifest of track %d: %v, want ErrUnreadable", index, err)
		}
		if _, _, err := b.stream.OpenBitmapWindow(ctx, b.spec.Item, b.src.ID, b.src.ETag, index, 0); !errors.Is(err, ErrUnreadable) {
			t.Errorf("a pack of track %d: %v, want ErrUnreadable", index, err)
		}
	}
	if _, err := b.stream.OpenBitmapManifest(ctx, b.spec.Item, b.src.ID, "another version", b.track); !errors.Is(err, ErrUnreadable) {
		t.Errorf("the manifest of a copy that is not the pinned one: %v, want ErrUnreadable", err)
	}
	for _, window := range []int{-1, 3, 1000} {
		if _, _, err := b.stream.OpenBitmapWindow(ctx, b.spec.Item, b.src.ID, b.src.ETag, b.track, window); !errors.Is(err, ErrNoSuchWindow) {
			t.Errorf("window %d of a film of three: %v, want ErrNoSuchWindow", window, err)
		}
	}
	if n := b.count(t, "SELECT count(*) FROM subtitle_jobs"); n != 0 {
		t.Errorf("%d jobs were queued by asks that were all refused", n)
	}
}

// A film with no length has no window: its manifest is complete at once with nothing listed, and every window
// asked for is refused.
func TestAFilmWithNoLengthHasNoWindow(t *testing.T) {
	b := newBitmapFilm(t, threeWindows)
	b.updateReadings(t, "length_ms = 0")
	b.startWorker(t)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitRead(t)
	body, err := b.stream.OpenBitmapManifest(context.Background(), b.spec.Item, b.src.ID, b.src.ETag, b.track)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("the manifest %s: %v", raw, err)
	}
	for field, want := range map[string]string{"windowCount": "0", "complete": "true", "readyWindows": "[]", "cues": "[]"} {
		if string(fields[field]) != want {
			t.Errorf("the manifest says %s %s, want %s: %s", field, fields[field], want, raw)
		}
	}
	var manifest subtitles.BitmapManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Canvas != (subtitles.BitmapCanvas{Width: 1920, Height: 1080}) {
		t.Errorf("the canvas is %+v, want the track's own: 1920x1080", manifest.Canvas)
	}
	if _, _, err := b.stream.OpenBitmapWindow(context.Background(), b.spec.Item, b.src.ID, b.src.ETag, b.track, 0); !errors.Is(err, ErrNoSuchWindow) {
		t.Errorf("window 0 of a film with none: %v, want ErrNoSuchWindow", err)
	}
}

// heavyCues are forty pictures of 1900x1000 in one window: more than a window may decode.
var heavyCues = func() []testenv.Cue {
	var cues []testenv.Cue
	for i := range 40 {
		start := 0.5 + 0.9*float64(i)
		cues = append(cues, testenv.Cue{Start: start, End: start + 0.5, X: 10, Y: 10, W: 1900, H: 1000})
	}
	return cues
}()

// A window that holds more picture than a worker's slot may decode ends the job for good, because no later try
// reads less: the viewer is told the track is unavailable, and the track is not read again.
func TestAWindowOverTheDecodedLimitIsRefusedForGood(t *testing.T) {
	b := newBitmapFilm(t, cueFilm{codec: "copy", seconds: 40, cues: heavyCues})
	b.startWorker(t)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitJob(t, "failed")
	state, attempts, permanent, reason := b.trackJob(t)
	if state != "failed" || attempts != 1 || !permanent || !strings.Contains(reason, subtitles.ErrDecodedBudgetExceeded.Error()) {
		t.Errorf("the job is %s after %d attempts (permanent %v, %q), want failed for good for the decoded limit", state, attempts, permanent, reason)
	}
	for _, forgotten := range []bool{false, true} {
		if forgotten {
			b.forgetFailures(t)
		}
		if _, err := b.manifest(); !errors.Is(err, ErrUnreadable) {
			t.Errorf("the manifest of a track over the limit (failure forgotten %v): %v, want ErrUnreadable", forgotten, err)
		}
		if _, err := b.pack(0); !errors.Is(err, ErrUnreadable) {
			t.Errorf("a pack of a track over the limit (failure forgotten %v): %v, want ErrUnreadable", forgotten, err)
		}
	}
	if state, attempts, _, _ := b.trackJob(t); state != "failed" || attempts != 1 {
		t.Errorf("the job is %s after %d attempts, want it not queued again by the asks", state, attempts)
	}
	if got := b.puts.windows(t); len(got) != 0 {
		t.Errorf("packs %v were stored for a window that could not be decoded", got)
	}
}

// A film that is not a Matroska file with cue points (here MPEG-TS) is read from the track the film's image
// job stores. The bitmap job does not hold a slot waiting for that job: it ends at once as a wait, which is no
// fault (not for good, nothing in the operator's log is an error), and the next run after the image job has
// stored the track reads it.
func TestATrackOfAFilmWithoutCuePointsWaitsForItsStoredTrack(t *testing.T) {
	b := newBitmapFilm(t, cueFilm{codec: "dvbsub", container: "ts", seconds: 40, cues: []testenv.Cue{top(12, 38)}})
	var logs logBuffer
	b.log = logs.logger()
	release := make(chan struct{})
	b.puts.before(func(ctx context.Context, key string) error {
		if key != subtitles.ImageKey(b.src, b.track) {
			return nil
		}
		select { // The image job has the track and has not stored it.
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	b.startWorker(t)

	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitJob(t, "failed")
	if state, attempts, permanent, reason := b.trackJob(t); permanent || attempts != 1 || !strings.Contains(reason, "image tracks are not stored yet") {
		t.Errorf("the job is %s after %d attempts (permanent %v, %q), want a wait that is not for good", state, attempts, permanent, reason)
	}
	if n := b.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'images' AND state IN ('queued', 'running')"); n != 1 {
		t.Errorf("%d image jobs are at work for the wait, want 1", n)
	}
	if text := logs.String(); !strings.Contains(text, "waits for the film's image tracks") || strings.Contains(text, "level=ERROR") {
		t.Errorf("the operator's log is not one line that says the track waits, and no error:\n%s", text)
	}

	close(release)
	b.waitStored(t, 1)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the ask after the track is stored: %v, want ErrNotYetRead", err)
	}
	b.waitRead(t)
	manifest, err := b.manifest()
	if err != nil {
		t.Fatal(err)
	}
	if manifest.WindowCount != 1 || !manifest.Complete || len(manifest.Cues) != 1 {
		t.Fatalf("the manifest is %+v, want one window, complete, with the film's cue", manifest)
	}
	// The film's own clock starts a little after zero: the cue is as far into the film as it was made.
	b.checkCues(t, manifest, []shown{{start: 12_000, end: 38_000, window: 0, x: 660, y: 100, width: 600, height: 120}})
}

// A film whose image track will not be stored, because the film cannot give it, is not waited for: the track
// is the film's fault, for good.
func TestATrackTheFilmCannotGiveIsRefusedForGood(t *testing.T) {
	b := newBitmapFilm(t, cueFilm{codec: "dvbsub", container: "ts", seconds: 40, cues: []testenv.Cue{top(12, 38)}})
	ctx := context.Background()
	worker := &Worker{ID: uuid.NewString(), Pool: b.pool, Sources: &library.Sources{Pool: b.pool, Made: b.sources.Made}, Log: b.log}
	job := subtitleJob{Key: subtitles.BitmapManifestKey(b.src, b.track), Kind: "track", Item: b.spec.Item, Source: b.src.ID, Index: b.track}
	read := func() error {
		return worker.storeBitmapCues(ctx, b.src, store.NewPosix(b.media), store.NewPosix(b.assets), job, b.log)
	}

	if err := read(); !errors.Is(err, errImagesPending) {
		t.Fatalf("a film whose image job has not run: %v, want it pending", err)
	}
	for name, change := range map[string]struct {
		set  string
		want error
	}{
		"image job running":         {"state = 'running', permanent = false", errImagesPending},
		"image job failed, retried": {"state = 'failed', permanent = false", errImagesPending},
		"image job failed for good": {"state = 'failed', permanent = true", subtitles.ErrBadFile},
		"image job left it out":     {"state = 'done', permanent = false, skipped = ARRAY[" + strconv.Itoa(b.track) + "]", subtitles.ErrBadFile},
	} {
		b.exec(t, "UPDATE subtitle_jobs SET "+change.set+" WHERE kind = 'images'")
		if err := read(); !errors.Is(err, change.want) {
			t.Errorf("%s: %v, want %v", name, err, change.want)
		}
	}
}

// A cue-less film whose images job has given up on the track is refused at
// once, without waiting out the failed track job's failure memory.
func TestACueLessFilmWhoseImagesJobGaveUpIsRefusedAtOnce(t *testing.T) {
	b := newBitmapFilm(t, cueFilm{codec: "dvbsub", container: "ts", seconds: 40, cues: []testenv.Cue{top(12, 38)}})
	release := make(chan struct{})
	b.puts.before(func(ctx context.Context, key string) error {
		if key != subtitles.ImageKey(b.src, b.track) {
			return nil
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	b.startWorker(t)

	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitJob(t, "failed")
	waitFor(t, "the images job to run", time.Minute, func() bool {
		return b.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'images' AND state = 'running'") == 1
	})
	if state, attempts, permanent, _ := b.trackJob(t); permanent || attempts != 1 || state != "failed" {
		t.Fatalf("the track job is %s after %d attempts (permanent %v), want one waiting failure", state, attempts, permanent)
	}
	for name, update := range map[string]string{
		"failed for good":    "state = 'failed', permanent = true, skipped = '{}'",
		"left the track out": "state = 'done', permanent = false, skipped = ARRAY[" + strconv.Itoa(b.track) + "]",
	} {
		b.exec(t, "UPDATE subtitle_jobs SET "+update+", worker = NULL, lease_expires_at = NULL, ended_at = now() WHERE kind = 'images'")
		if _, err := b.manifest(); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: the manifest: %v, want ErrUnreadable at once", name, err)
		}
		if _, err := b.pack(0); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: pack 0: %v, want ErrUnreadable at once", name, err)
		}
	}
	if state, attempts, _, _ := b.trackJob(t); state != "failed" || attempts != 1 {
		t.Errorf("the track job is %s after %d attempts, want it not queued again by the refused asks", state, attempts)
	}
}

// pgsWithoutOpeningBlank drops the .sup display set at zero PGS fixtures put in
// to keep ffmpeg's timestamps; a film copied with copyts then has no packets in
// its early windows.
func pgsWithoutOpeningBlank(t *testing.T, stream []byte) []byte {
	t.Helper()
	var out []byte
	for at := 0; at < len(stream); {
		if at+13 > len(stream) {
			t.Fatalf("the PGS stream ends inside a packet header at byte %d", at)
		}
		pts := binary.BigEndian.Uint32(stream[at+2 : at+6])
		size := int(binary.BigEndian.Uint16(stream[at+11 : at+13]))
		end := at + 13 + size
		if end > len(stream) {
			t.Fatalf("the PGS packet at byte %d ends at %d past %d bytes", at, end, len(stream))
		}
		if pts != 0 {
			out = append(out, stream[at:end]...)
		}
		at = end
	}
	return out
}

// The first window of a film can have no packet at all; its codec default
// canvas is not authoritative when a later window's packets give the real one.
func TestAnEmptyFirstWindowDoesNotLockTheCanvas(t *testing.T) {
	cues := []testenv.Cue{
		{Start: 305, End: 309, X: 100, Y: 100, W: 600, H: 120},
		{Start: 610, End: 614, X: 100, Y: 400, W: 600, H: 120},
	}
	sup := pgsWithoutOpeningBlank(t, testenv.PGS(1280, 720, cues...))
	b := newBitmapFilm(t, cueFilm{codec: "copy", seconds: 620, sup: sup, copyts: true})
	b.startWorker(t)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitRead(t)
	manifest, err := b.manifest()
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Canvas != (subtitles.BitmapCanvas{Width: 1280, Height: 720}) {
		t.Errorf("the manifest canvas is %+v, want the packet-signalled 1280x720", manifest.Canvas)
	}
	if manifest.WindowCount != 3 || !manifest.Complete || !slices.Equal(manifest.ReadyWindows, []int{0, 1, 2}) {
		t.Fatalf("the manifest has %d windows, ready %v, complete %v; want 3, [0 1 2], complete",
			manifest.WindowCount, manifest.ReadyWindows, manifest.Complete)
	}
	b.checkCues(t, manifest, []shown{
		{start: 305_000, end: 309_000, window: 1, x: 100, y: 100, width: 600, height: 120},
		{start: 610_000, end: 614_000, window: 2, x: 100, y: 400, width: 600, height: 120},
	})
}

// heavyLaterCues puts forty oversized pictures in window 1 after one small cue
// in window 0, so window 0 is stored and window 1 fails for good.
func heavyLaterCues() []testenv.Cue {
	cues := []testenv.Cue{top(5, 9)}
	for i := range 40 {
		start := 300.5 + 0.9*float64(i)
		cues = append(cues, testenv.Cue{Start: start, End: start + 0.5, X: 10, Y: 10, W: 1900, H: 1000})
	}
	return cues
}

// A stored partial manifest and the pack before it are refused when a later
// window failed for good: the track is unavailable, not an endless partial.
func TestAPartialManifestWithAForGoodFailureRefusesTheTrack(t *testing.T) {
	b := newBitmapFilm(t, cueFilm{codec: "copy", seconds: 340, cues: heavyLaterCues()})
	b.startWorker(t)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitJob(t, "failed")
	state, attempts, permanent, reason := b.trackJob(t)
	if state != "failed" || attempts != 1 || !permanent || !strings.Contains(reason, subtitles.ErrDecodedBudgetExceeded.Error()) {
		t.Fatalf("the job is %s after %d attempts (permanent %v, %q), want failed for good for the decoded limit", state, attempts, permanent, reason)
	}
	if got := b.puts.windows(t); !slices.Equal(got, []int{0}) {
		t.Fatalf("the packs stored before the failure are %v, want only window 0", got)
	}
	for _, forgotten := range []bool{false, true} {
		if forgotten {
			b.forgetFailures(t)
		}
		if _, err := b.manifest(); !errors.Is(err, ErrUnreadable) {
			t.Errorf("the partial manifest with its job failed for good (failure forgotten %v): %v, want ErrUnreadable", forgotten, err)
		}
		if _, err := b.pack(0); !errors.Is(err, ErrUnreadable) {
			t.Errorf("the stored pack of window 0 (failure forgotten %v): %v, want ErrUnreadable", forgotten, err)
		}
	}
	if state, attempts, _, _ := b.trackJob(t); state != "failed" || attempts != 1 {
		t.Errorf("the job is %s after %d attempts, want it not queued again by the asks", state, attempts)
	}
}

// Polling an incomplete manifest after a transient failure restarts the
// stopped read once its failure memory has passed, without asking a pack.
func TestAManifestPollRestartsAStoppedRead(t *testing.T) {
	b := newBitmapFilm(t, threeWindows)
	var failing atomic.Bool
	failing.Store(true)
	b.puts.before(func(_ context.Context, key string) error {
		if failing.Load() && key == subtitles.BitmapWindowKey(b.src, b.track, 1) {
			return errors.New("the store went away")
		}
		return nil
	})
	b.startWorker(t)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("the first ask: %v, want ErrNotYetRead", err)
	}
	b.waitJob(t, "failed")
	failing.Store(false)
	b.forgetFailures(t)
	partial, err := b.manifest()
	if err != nil {
		t.Fatalf("the partial manifest: %v", err)
	}
	checkShape(t, partial, 3, []int{0}, false)
	b.waitRead(t)
	whole, err := b.manifest()
	if err != nil {
		t.Fatal(err)
	}
	checkShape(t, whole, 3, []int{0, 1, 2}, true)
	if got := b.puts.windows(t); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("the packs were stored in the order %v, want the first once and the rest after the manifest poll: [0 1 2]", got)
	}
}

// OpenBitmapManifestAt seeds the job's wanted window from the playback's current
// position only when no manifest exists yet. Polling an incomplete manifest must
// never re-request a stored window or overtake a newer pack ask (seek), and
// polling an already-complete manifest leaves the finished job untouched.
func TestMidFilmManifestReadsCurrentWindowFirstWithoutOverridingSeeks(t *testing.T) {
	t.Run("manifest open at window 2", func(t *testing.T) {
		b := newBitmapFilm(t, threeWindows)
		if _, err := b.stream.OpenBitmapManifestAt(context.Background(), b.spec.Item, b.src.ID, b.src.ETag, b.track, 610_000); !errors.Is(err, ErrNoSubtitleWorker) {
			t.Fatalf("OpenBitmapManifestAt without a worker: %v, want ErrNoSubtitleWorker", err)
		}
		if got := b.wanted(t); !slices.Equal(got, []int32{2}) {
			t.Fatalf("wanted = %v, want [2]", got)
		}
		b.startWorker(t)
		b.waitRead(t)
		if got := b.puts.windows(t); !slices.Equal(got, []int{2, 0, 1}) {
			t.Errorf("packs stored in order %v, want [2 0 1]", got)
		}
		b.forgetFailures(t)
		if _, err := b.stream.OpenBitmapManifestAt(context.Background(), b.spec.Item, b.src.ID, b.src.ETag, b.track, 610_000); err != nil {
			t.Fatalf("OpenBitmapManifestAt on complete manifest: %v", err)
		}
		if state, attempts, _, _ := b.trackJob(t); state != "done" || attempts != 1 {
			t.Errorf("complete job state=%s attempts=%d, want done after 1 attempt", state, attempts)
		}
	})

	t.Run("incomplete manifest poll never re-reads stored window or overtakes seek", func(t *testing.T) {
		b := newBitmapFilm(t, threeWindows)
		// Store window 0 and fail on window 1 so an incomplete manifest exists.
		b.puts.before(func(_ context.Context, key string) error {
			if key == subtitles.BitmapWindowKey(b.src, b.track, 1) {
				return errors.New("the store went away")
			}
			return nil
		})
		stop := b.startWorker(t)
		if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
			t.Fatalf("initial manifest: %v, want ErrNotYetRead", err)
		}
		b.waitJob(t, "failed")
		stop()
		b.puts.before(nil)
		b.forgetFailures(t)

		// Polling the incomplete manifest at window 1 must not add window 1 to wanted.
		if _, err := b.stream.OpenBitmapManifestAt(context.Background(), b.spec.Item, b.src.ID, b.src.ETag, b.track, 301_000); err != nil {
			t.Fatalf("incomplete manifest poll: %v", err)
		}
		if got := b.wanted(t); len(got) != 0 {
			t.Fatalf("wanted after incomplete manifest poll = %v, want empty", got)
		}

		// Seek to window 2, then poll the incomplete manifest at window 0 and window 1:
		// neither poll may re-request stored window 0 or overtake window 2.
		if _, err := b.pack(2); !errors.Is(err, ErrNoSubtitleWorker) {
			t.Fatalf("pack(2) without a worker: %v, want ErrNoSubtitleWorker", err)
		}
		for _, pos := range []int64{5_000, 301_000} {
			if _, err := b.stream.OpenBitmapManifestAt(context.Background(), b.spec.Item, b.src.ID, b.src.ETag, b.track, pos); err != nil {
				t.Fatalf("poll at %d ms: %v", pos, err)
			}
		}
		if got := b.wanted(t); !slices.Equal(got, []int32{2}) {
			t.Fatalf("wanted after seek and polls = %v, want [2]", got)
		}
		b.startWorker(t)
		b.waitRead(t)
		if got := b.puts.windows(t); !slices.Equal(got, []int{0, 2, 1}) {
			t.Errorf("packs stored in order %v, want [0 2 1] (window 0 never re-read, seek window 2 first)", got)
		}
	})
}

// When an existing cue_state='read' reading lacks hasRelativePos or trackNumber,
// opening the track persists the verified metadata without altering track_list_id,
// and SaveImageCues refuses mismatched ETags or non-read cue states.
func TestLegacyImageCuesMetadataIsPersistedOnOpen(t *testing.T) {
	for _, tc := range []struct {
		name  string
		strip string
	}{
		{"missing hasRelativePos and trackNumber", "v - 'hasRelativePos' - 'trackNumber'"},
		{"hasRelativePos set but missing trackNumber", "v - 'trackNumber'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBitmapFilm(t, threeWindows)
			var readingID, trackListBefore string
			if err := b.pool.QueryRow(context.Background(),
				`SELECT r.id::text, r.track_list_id::text FROM media_sources m JOIN readings r ON r.id = m.reading_id WHERE m.id = $1::uuid`,
				b.src.ID).Scan(&readingID, &trackListBefore); err != nil {
				t.Fatal(err)
			}
			if _, err := b.pool.Exec(context.Background(),
				`UPDATE readings SET image_cues = (SELECT jsonb_object_agg(k, `+tc.strip+`) FROM jsonb_each(image_cues) AS t(k, v)) WHERE id = $1::uuid`,
				readingID); err != nil {
				t.Fatal(err)
			}
			b.startWorker(t)
			if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
				t.Fatalf("manifest: %v, want ErrNotYetRead", err)
			}
			b.waitRead(t)

			var trackListAfter string
			var cues library.ImageCues
			if err := b.pool.QueryRow(context.Background(),
				`SELECT track_list_id::text, image_cues FROM readings WHERE id = $1::uuid`, readingID).Scan(&trackListAfter, &cues); err != nil {
				t.Fatal(err)
			}
			if trackListAfter != trackListBefore {
				t.Errorf("track_list_id changed from %s to %s", trackListBefore, trackListAfter)
			}
			track := cues[b.track]
			if !track.HasRelativePos || track.TrackNumber == 0 {
				t.Errorf("persisted cue track = %+v, want hasRelativePos=true and trackNumber>0", track)
			}

			// Mismatched ETag or non-read cue_state must not update readings.image_cues.
			sources := library.Sources{Pool: b.pool}
			if updated, err := sources.SaveImageCues(context.Background(), b.src.ID, "wrong-etag", cues); err != nil || updated {
				t.Errorf("SaveImageCues wrong etag: updated=%v err=%v, want false, nil", updated, err)
			}
			if _, err := b.pool.Exec(context.Background(), `UPDATE readings SET cue_state = 'none' WHERE id = $1::uuid`, readingID); err != nil {
				t.Fatal(err)
			}
			if updated, err := sources.SaveImageCues(context.Background(), b.src.ID, b.src.ETag, cues); err != nil || updated {
				t.Errorf("SaveImageCues cue_state=none: updated=%v err=%v, want false, nil", updated, err)
			}
		})
	}
}

// While a cue-less film's images job is actively running and the track job has
// recorded errImagesPending, concurrent manifest and window polls must report
// ErrNotYetRead instead of ErrJobFailed; missing workers, permanent/skipped
// images jobs, and transient images failures still report their real errors.
func TestBitmapStatusWhileImagesJobIsPending(t *testing.T) {
	b := newBitmapFilm(t, threeWindows)
	b.updateReadings(t, "cue_state = 'none', image_cues = NULL")
	const workerID = "synthetic-images-worker"
	trackKey := subtitles.BitmapManifestKey(b.src, b.track)
	imagesKey := subtitles.ImagesKey(b.src)
	setWorker := func(alive bool) {
		t.Helper()
		if !alive {
			if _, err := b.pool.Exec(context.Background(), `DELETE FROM transcode_nodes WHERE id = $1`, workerID); err != nil {
				t.Fatal(err)
			}
			return
		}
		if _, err := b.pool.Exec(context.Background(), `INSERT INTO transcode_nodes (id, roles, seen_at, draining, slots)
			VALUES ($1, 'worker', now(), false, 1)
			ON CONFLICT (id) DO UPDATE SET roles = 'worker', seen_at = now(), draining = false`, workerID); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { setWorker(false) })
	setTrackPending := func() {
		t.Helper()
		if _, err := b.pool.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, error, permanent, ended_at)
			VALUES ($1, 'track', $2, $3, $4, 'failed', $5, false, now() - make_interval(secs => $6))
			ON CONFLICT (key) DO UPDATE SET state = 'failed', error = EXCLUDED.error, permanent = false, ended_at = EXCLUDED.ended_at`,
			trackKey, b.spec.Item, b.src.ID, b.track, errImagesPending.Error()+": waiting", (failureMemory + time.Second).Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	setImages := func(state, leaseExpr string, permanent bool, errText string, skipped []int32) {
		t.Helper()
		if leaseExpr == "" {
			leaseExpr = "NULL::timestamptz"
		}
		if skipped == nil {
			skipped = []int32{}
		}
		if _, err := b.pool.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, worker, lease_expires_at, error, permanent, skipped, ended_at)
			VALUES ($1, 'images', $2, $3, 0, $4, CASE WHEN $4 = 'running' THEN $5 ELSE NULL END,
				CASE WHEN $4 = 'running' THEN `+leaseExpr+` ELSE NULL::timestamptz END,
				NULLIF($6, ''), $7, $8, CASE WHEN $4 IN ('done', 'failed') THEN now() ELSE NULL END)
			ON CONFLICT (key) DO UPDATE SET state = EXCLUDED.state, worker = EXCLUDED.worker, lease_expires_at = EXCLUDED.lease_expires_at,
				error = EXCLUDED.error, permanent = EXCLUDED.permanent, skipped = EXCLUDED.skipped, ended_at = EXCLUDED.ended_at`,
			imagesKey, b.spec.Item, b.src.ID, state, workerID, errText, permanent, skipped); err != nil {
			t.Fatal(err)
		}
	}

	// Active images job with errImagesPending on the track job: concurrent manifest
	// and window polls all observe ErrNotYetRead rather than ErrJobFailed.
	setWorker(true)
	setImages("running", "now() + interval '1 minute'", false, "", nil)
	setTrackPending()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Reset errImagesPending right before each poll so we directly exercise the race window.
			if _, err := b.pool.Exec(context.Background(), `UPDATE subtitle_jobs SET state = 'failed', error = $2, permanent = false, ended_at = now() - make_interval(secs => $3) WHERE key = $1`,
				trackKey, errImagesPending.Error()+": waiting", (failureMemory + time.Second).Seconds()); err != nil {
				errs <- err
				return
			}
			var err error
			if i%2 == 0 {
				err = b.stream.bitmapJobStatus(context.Background(), b.src, b.track, trackKey, trackKey)
			} else {
				err = b.stream.bitmapJobStatus(context.Background(), b.src, b.track, trackKey, subtitles.BitmapWindowKey(b.src, b.track, 0))
			}
			if !errors.Is(err, ErrNotYetRead) {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent poll during active images job got %v, want ErrNotYetRead", err)
	}

	// Queued images job older than queueTimeout still reports ErrNotYetRead while
	// another images job is actively running.
	if _, err := b.pool.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, worker, lease_expires_at)
		VALUES ('other-images-job', 'images', $1, $2, 0, 'running', $3, now() + interval '1 minute')
		ON CONFLICT (key) DO UPDATE SET state = 'running', worker = $3, lease_expires_at = now() + interval '1 minute'`,
		b.spec.Item, b.src.ID, workerID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = b.pool.Exec(context.Background(), `DELETE FROM subtitle_jobs WHERE key = 'other-images-job'`)
	})
	setImages("queued", "", false, "", nil)
	if _, err := b.pool.Exec(context.Background(), `UPDATE subtitle_jobs SET created_at = now() - make_interval(secs => $2) WHERE key = $1`, imagesKey, (queueTimeout + time.Second).Seconds()); err != nil {
		t.Fatal(err)
	}
	if err := b.stream.bitmapJobStatus(context.Background(), b.src, b.track, trackKey, trackKey); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("queued images job behind active images job got %v, want ErrNotYetRead", err)
	}

	// Missing worker with errImagesPending reports ErrNoSubtitleWorker.
	setWorker(false)
	setImages("running", "now() + interval '1 minute'", false, "", nil)
	if err := b.stream.bitmapJobStatus(context.Background(), b.src, b.track, trackKey, trackKey); !errors.Is(err, ErrNoSubtitleWorker) {
		t.Fatalf("errImagesPending without live worker got %v, want ErrNoSubtitleWorker", err)
	}

	// Transient failure on the images job reports ErrJobFailed.
	setWorker(true)
	setImages("failed", "", false, "store blip", nil)
	if err := b.stream.bitmapJobStatus(context.Background(), b.src, b.track, trackKey, trackKey); !errors.Is(err, ErrJobFailed) {
		t.Fatalf("errImagesPending with transient images failure got %v, want ErrJobFailed", err)
	}

	// Permanent failure or skipped track on the images job reports ErrUnreadable.
	setImages("failed", "", true, "too slow", nil)
	if err := b.stream.bitmapJobStatus(context.Background(), b.src, b.track, trackKey, trackKey); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("errImagesPending with permanent images failure got %v, want ErrUnreadable", err)
	}
	setImages("done", "", false, "", []int32{int32(b.track)})
	if err := b.stream.bitmapJobStatus(context.Background(), b.src, b.track, trackKey, trackKey); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("errImagesPending with skipped track got %v, want ErrUnreadable", err)
	}
}

// Graceful requeue on worker shutdown refreshes created_at so bitmapJobStatus
// does not report a stale queue past queueTimeout during rolling worker handoff.
func TestGracefulRequeueRefreshesCreatedAt(t *testing.T) {
	b := newBitmapFilm(t, threeWindows)
	trackKey := subtitles.BitmapManifestKey(b.src, b.track)
	started := make(chan struct{})
	var once sync.Once
	b.puts.before(func(ctx context.Context, key string) error {
		if key == subtitles.BitmapWindowKey(b.src, b.track, 0) {
			once.Do(func() { close(started) })
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	stop := b.startWorker(t)
	if _, err := b.manifest(); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("initial manifest: %v, want ErrNotYetRead", err)
	}
	<-started
	if _, err := b.pool.Exec(context.Background(), `UPDATE subtitle_jobs SET created_at = now() - make_interval(secs => $2) WHERE key = $1`,
		trackKey, (queueTimeout + time.Second).Seconds()); err != nil {
		t.Fatal(err)
	}
	stop()
	b.waitJob(t, "queued")

	const newWorker = "synthetic-replacement-worker"
	if _, err := b.pool.Exec(context.Background(), `INSERT INTO transcode_nodes (id, roles, seen_at, draining, slots)
		VALUES ($1, 'worker', now(), false, 1)
		ON CONFLICT (id) DO UPDATE SET roles = 'worker', seen_at = now(), draining = false`, newWorker); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = b.pool.Exec(context.Background(), `DELETE FROM transcode_nodes WHERE id = $1`, newWorker)
	})

	if err := b.stream.bitmapJobStatus(context.Background(), b.src, b.track, trackKey, trackKey); !errors.Is(err, ErrNotYetRead) {
		t.Fatalf("after graceful requeue bitmapJobStatus = %v, want ErrNotYetRead", err)
	}
}

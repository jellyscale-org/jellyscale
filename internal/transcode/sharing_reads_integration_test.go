//go:build integration

package transcode

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/metrics"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// Deciding whether a segment or a chunk is already made reads the made store and nothing of the film, and a chunk
// check makes at most four opens, each asked once and counted where the check is. A shared play writes one Put per
// segment and one init Put per job that stored one.

// refusingFilms is a film's location that answers no read: a build that probes the film to decide what is made fails
// where it is used.
type refusingFilms struct{ store.Store }

var errFilmRead = errors.New("the film must not be read to decide what is made")

func (refusingFilms) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return nil, store.Object{}, errFilmRead
}

func (refusingFilms) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	return nil, errFilmRead
}

func (refusingFilms) Stat(context.Context, string) (store.Object, error) {
	return store.Object{}, errFilmRead
}

// namedStore is a made store with the location's name, as a refusal's words and the counters give it.
func namedStore(t *testing.T) *store.Posix {
	t.Helper()
	segments := store.NewPosix(t.TempDir())
	segments.Name = "made"
	return segments
}

// storedPlay has segments 0 to count-1 of the rig's spec made and in the made store, by a worker that has then stopped.
func (r *rig) storedPlay(t *testing.T, count int) {
	t.Helper()
	stop := r.worker(t, func(w *Worker) { w.Lead = time.Duration(count) * 4 * time.Second })
	j := r.jobs(t)
	for n := 0; n < count; n++ {
		if _, err := r.fetch(t, j, psid(0), n); err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
	}
	stop()
	waitFor(t, "the worker's job and ffmpeg to be gone", 20*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'running'") == 0 && len(r.ffmpegProcesses()) == 0
	})
}

// Requesting segments that are stored answers 200 without reading the film, and deciding the chunk they fill reads
// nothing of it either.
func TestSegmentsAndChunksAlreadyMadeAreDecidedWithoutReadingTheFilm(t *testing.T) {
	r := newRig(t, namedStore(t))
	r.storedPlay(t, 4)
	for n := 0; n < 4; n++ {
		if !r.stored(n) {
			t.Fatalf("segment %d was not made", n)
		}
	}

	j := r.jobs(t)
	for n := 0; n < 4; n++ {
		if _, err := r.fetch(t, j, psid(1), n); err != nil {
			t.Errorf("stored segment %d: %v", n, err)
		}
	}
	var reads atomic.Int64
	decider := &Worker{Pool: r.pool, Segments: r.segments, SegmentsURI: "made",
		Media: func(string) (store.Store, error) { reads.Add(1); return refusingFilms{}, nil }}
	if start, missing := decider.firstMissing(context.Background(), r.hash, 0, 0, 4); missing || start != 0 {
		t.Errorf("the complete chunk was judged missing at %d", start)
	}
	if reads.Load() != 0 {
		t.Errorf("deciding a complete chunk asked the film's location %d times", reads.Load())
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE helper"); n != 0 {
		t.Errorf("%d helper rows were queued for a complete chunk", n)
	}
}

// A chunk check opens the chunk's first and last segment and then each missing one, each asked once: four opens for a
// four-segment chunk whose last segment is missing. They are counted as the check's own opens.
func TestAChunkCheckMakesAtMostFourOpensCountedWhereTheCheckIs(t *testing.T) {
	r := newRig(t, namedStore(t))
	r.storedPlay(t, 4)
	// A dead helper's chunk leaves a gap at its end: the first three are stored, the fourth is not.
	if err := r.segments.Delete(context.Background(), SegmentKey(r.hash, 3)); err != nil {
		t.Fatal(err)
	}
	okBefore, missingBefore := checkOpenCount(t, "made", "ok"), checkOpenCount(t, "made", "not_found")
	decider := &Worker{Pool: r.pool, Segments: r.segments, SegmentsURI: "made"}
	start, missing := decider.firstMissing(context.Background(), r.hash, 0, 0, 4)
	if !missing || start != 3 {
		t.Fatalf("the chunk with its last segment missing was judged %v at %d, want missing at 3", missing, start)
	}
	opens := (checkOpenCount(t, "made", "ok") - okBefore) + (checkOpenCount(t, "made", "not_found") - missingBefore)
	if opens != 4 {
		t.Errorf("the check made %v opens, want the first and last and each missing one, four", opens)
	}
	if got := checkOpenCount(t, "made", "not_found") - missingBefore; got != 1 {
		t.Errorf("%v opens found nothing, want one", got)
	}
}

// checkOpenCount is the check's opens by location and result, as the package serves them. A series no check has made
// yet has made none.
func checkOpenCount(t *testing.T, location, result string) float64 {
	t.Helper()
	recorder := httptest.NewRecorder()
	metrics.Handler(Collectors()...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	if recorder.Code != 200 {
		t.Fatalf("/metrics answered %d", recorder.Code)
	}
	return max(value(recorder.Body.String(), `jellyscale_transcode_check_opens_total{location="`+location+`",result="`+result+`"}`), 0)
}

// storeRequestCount is a store's calls by location, operation and result, as the store serves them. A series no call has
// made yet is none.
func storeRequestCount(t *testing.T, location, operation, result string) float64 {
	t.Helper()
	recorder := httptest.NewRecorder()
	metrics.Handler(store.Collectors()...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	if recorder.Code != 200 {
		t.Fatalf("/metrics answered %d", recorder.Code)
	}
	return max(value(recorder.Body.String(), `jellyscale_store_requests_total{location="`+location+`",operation="`+operation+`",result="`+result+`"}`), 0)
}

// A shared play's made store gets one Put for each segment it stored and one init Put for each job that stored one,
// counted by the store's own request counter and never derived from the keys that are there.
func TestASharedPlayPutsOneInitAndOnePieceForEachStoredSegment(t *testing.T) {
	slow(t) // Below real time, so the two workers share the film in chunks.
	r := newRig(t, namedStore(t))
	start := func() func() {
		return r.worker(t, func(w *Worker) {
			w.Cores, w.Slots, w.ChunkSegments, w.Lead = sharedCapacity, 2, 4, time.Hour
			w.SegmentsURI = "made"
		})
	}
	stopA, stopB := start(), start()
	j := r.jobs(t)
	before := storeRequestCount(t, "made", "put", "ok")
	for n := 0; n < 8; n++ {
		if _, err := r.fetch(t, j, psid(0), n); err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
	}
	stopA()
	stopB()
	waitFor(t, "every job to end and every ffmpeg to be gone", 30*time.Second, func() bool {
		return len(running(r.jobsOf(t, r.hash))) == 0 && len(r.ffmpegProcesses()) == 0
	})
	stored := r.count(t, "SELECT COALESCE(sum(next_segment - start_segment), 0) FROM transcode_jobs WHERE spec_hash = $1 AND next_segment > start_segment", r.hash)
	jobs := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND next_segment > start_segment", r.hash)
	puts := storeRequestCount(t, "made", "put", "ok") - before
	if want := float64(stored + jobs); puts != want {
		t.Errorf("the made store was put to %.0f times, want one for each of %d stored segments and one init for each of %d jobs: %.0f", puts, stored, jobs, want)
	}
	if stored < 8 {
		t.Errorf("%d segments stored, want at least the eight asked for", stored)
	}
}

// Asking a helper's chunk check reads no film: after a play has made its segments and stopped, ten checks leave the
// film's location untouched and start no job.
func TestManyChunkChecksReadNoFilmAndStartNoJob(t *testing.T) {
	cache := storetest.Cache{}
	var reads atomic.Int64
	var refuse atomic.Bool
	r := newRig(t, nil)
	stop := r.worker(t, func(w *Worker) {
		w.Lead = 12 * time.Second
		w.Media = func(uri string) (store.Store, error) {
			if refuse.Load() {
				reads.Add(1)
				return refusingFilms{}, nil
			}
			return cache.Open(uri)
		}
	})
	j := r.jobs(t)
	for n := 0; n < 4; n++ {
		if _, err := r.fetch(t, j, psid(0), n); err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
	}
	stop()
	waitFor(t, "the worker's job and ffmpeg to be gone", 20*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'running'") == 0 && len(r.ffmpegProcesses()) == 0
	})
	refuse.Store(true)
	before := r.count(t, "SELECT count(*) FROM transcode_jobs")
	decider := &Worker{Pool: r.pool, Segments: r.segments, SegmentsURI: "made",
		Media: func(string) (store.Store, error) { reads.Add(1); return refusingFilms{}, nil }}
	for i := 0; i < 10; i++ {
		decider.firstMissing(context.Background(), r.hash, 0, 0, 4)
	}
	if reads.Load() != 0 {
		t.Errorf("the checks asked the film's location %d times", reads.Load())
	}
	if after := r.count(t, "SELECT count(*) FROM transcode_jobs"); after != before {
		t.Errorf("the checks queued %d jobs", after-before)
	}
}

// A helper row is of the output version the play was planned on, not the running build's, so a worker of another
// version does not claim it. A worker's claim reports the version of the row it took.
func TestAHelperCarriesTheVersionItsPlanWasMadeFor(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
	r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
	spec, watching := r.running(t, "hdr4k", "a")
	r.watchedBy(t, spec, "device-1")
	old := playback.OutputVersion - 1
	worker := &Worker{Pool: r.pool, ID: "a", Cores: sharedCapacity}
	if done, err := worker.insertHelper(context.Background(), claimed{ID: watching, Hash: spec.Hash(), Spec: spec, Version: old}, 1, 4); err != nil || !done {
		t.Fatalf("the helper was not queued: %v, %v", done, err)
	}
	if got := mustScalar(t, r, "SELECT output_version::text FROM transcode_jobs WHERE helper ORDER BY id DESC LIMIT 1"); got != strconv.Itoa(old) {
		t.Errorf("the helper is output version %s, want the plan's %d", got, old)
	}
	// The worker of the running build asks for a job of its own version, so it does not take this one.
	if id, ok := r.claimAs(t, &Worker{Pool: r.pool, ID: "b", Cores: sharedCapacity}); ok {
		t.Errorf("a worker of output version %d claimed job %d of the plan's older output", playback.OutputVersion, id)
	}
	if got := mustScalar(t, r, "SELECT state FROM transcode_jobs WHERE helper ORDER BY id DESC LIMIT 1"); got != "queued" {
		t.Errorf("the old plan's helper is %s, want queued for a worker of its own version", got)
	}

	// The claim reports the version of the row it took.
	easy := r.costSpec(t, "sdr1080")
	queued := r.addJob(t, easy, "queued", "", false, 0)
	claimedJob, ok, err := (&Worker{Pool: r.pool, ID: "b", Cores: sharedCapacity}).claim(context.Background())
	if err != nil || !ok || claimedJob.ID != queued {
		t.Fatalf("claim: %d, %v, %v; want the queued job %d", claimedJob.ID, ok, err, queued)
	}
	if claimedJob.Version != playback.OutputVersion {
		t.Errorf("the claim reports output version %d, want %d", claimedJob.Version, playback.OutputVersion)
	}
}

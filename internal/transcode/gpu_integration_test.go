//go:build integration

package transcode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/library"
	"jellyscale/internal/library/librarytest/storetest"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// highFilm gives the rig a film in the one H.264 shape the probe proved: the
// rig's own film is made with ultrafast, which is Constrained Baseline and so
// would never be decoded on a GPU. The test asserts the stored profile before
// relying on it.
func highFilm(t *testing.T, r *rig) {
	t.Helper()
	const name = "gpu-high.mkv"
	path := filepath.Join(film(t), name)
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-crf", "28", "-g", "240",
		"-c:a", "aac", path)
	source := r.useFile(t, name)
	found := ""
	for _, stream := range source.Streams {
		if stream.Codec == "h264" {
			found = stream.Profile
		}
	}
	if found != "High" {
		t.Fatalf("the fixture's stored profile is %q, want High", found)
	}
	r.spec.SourceCodec = "h264"
	r.spec.GPUDecode = playback.DecodeH264
	r.spec.Level = 40
	r.spec.SourceHeight = 720
	r.hash = r.spec.Hash()
}

// A rig job whose worker believes it has a render device proves two things at
// once: the device reaches the ffmpeg command through encode, and a job that
// fails with GPU decode on is retried on the CPU and still serves its segment.
// The device does not exist, so the first decode always fails; the profile is
// then disabled and the retry makes the segment in software. Removing the
// decode at the call in encode leaves no device in the log, and removing the
// retry leaves no segment to fetch; each fails this test.
func TestRigGPUJobRetriesOnCPU(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	var logged lockedBuffer
	r.worker(t, func(w *Worker) {
		w.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		w.GPU = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	})
	j := r.jobs(t)
	if _, err := r.fetch(t, j, psid(11), 0); err != nil {
		t.Fatalf("the retried job made no segment: %v", err)
	}
	log := logged.String()
	if !strings.Contains(log, "/dev/dri/renderD999") || !strings.Contains(log, "GPU decode failed; retrying this job on the CPU") {
		t.Fatalf("the device never reached a gpu job, or the job was not retried on the CPU: %s", log)
	}
}

// Two jobs that start concurrently on the same GPU decode profile and both fail
// at the device must each retry on the CPU and serve their segments, while
// disabling the profile for subsequent jobs. A FIFO barrier keeps both GPU
// ffmpeg calls active together before either exits, so the second failure
// always happens after the first could already have disabled the profile.
func TestRigConcurrentGPUJobsEachRetryOnCPU(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	realFFmpeg := testenv.FFmpeg(t)
	bin := t.TempDir()
	gate := filepath.Join(bin, "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *"-hwaccel_device"*)
    if mkdir %s 2>/dev/null; then
      read _ < %s
    else
      echo go > %s
    fi
    echo "Failed to initialise VAAPI connection: -1 (unknown libva error)." >&2
    exit 1
    ;;
esac
exec %s "$@"
`, shellQuote(gate+".first"), shellQuote(gate), shellQuote(gate), shellQuote(realFFmpeg))
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var logged lockedBuffer
	var gpu *GPUDecode
	r.worker(t, func(w *Worker) {
		w.Slots = 4
		w.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		gpu = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
		w.GPU = gpu
	})
	j := r.jobs(t)

	specA := r.spec
	specA.AudioBitrate = 96_000
	specB := r.spec
	specB.AudioBitrate = 128_000
	reqs := []struct {
		psid string
		spec playback.Spec
	}{
		{psid(21), specA},
		{psid(22), specB},
	}
	errs := make([]error, len(reqs))
	var wg sync.WaitGroup
	for i, req := range reqs {
		wg.Add(1)
		go func(i int, psid string, s playback.Spec) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			hash := s.Hash()
			if err := j.Watch(ctx, r.viewer(psid), hash, 0); err != nil {
				errs[i] = err
				return
			}
			body, err := bytesOf(j.Segment(ctx, s, hash, r.viewer(psid), 0, 0))
			if err == nil && len(body) == 0 {
				err = errors.New("empty segment")
			}
			errs[i] = err
		}(i, req.psid, req.spec)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("viewer %d failed after concurrent GPU decode failure: %v", i+1, err)
		}
	}
	if names := gpu.ProfileNames(); len(names) != 0 {
		t.Errorf("profiles left enabled after GPU failures: %v", names)
	}
	if got := strings.Count(logged.String(), "GPU decode failed; retrying this job on the CPU"); got != len(reqs) {
		t.Errorf("logged %d CPU retries, want %d: %s", got, len(reqs), logged.String())
	}
}

// When a GPU-decoded run fails after BeginDrain has already started on its
// worker, the job must return errDraining (state = 'cancelled') instead of the
// raw GPU error, leaving the peer worker to finish the viewer's playback with
// no failed job and no spurious CPU retry on the draining worker.
func TestRigGPUFailureDuringDrainHandsOffToPeer(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	ctx := context.Background()
	realFFmpeg := testenv.FFmpeg(t)
	bin := t.TempDir()
	entered := filepath.Join(bin, "entered")
	release := filepath.Join(bin, "release")
	if err := syscall.Mkfifo(release, 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *"-hwaccel_device"*)
    : > %s
    read _ < %s
    exit 1
    ;;
esac
exec %s "$@"
`, shellQuote(entered), shellQuote(release), shellQuote(realFFmpeg))
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	makeWorker := func(id string, gpu *GPUDecode, logged *lockedBuffer) (*Worker, context.CancelFunc, context.CancelFunc, chan struct{}) {
		acceptCtx, cancelAccept := context.WithCancel(ctx)
		liveCtx, stopLive := context.WithCancel(ctx)
		var media storetest.Cache
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		if logged != nil {
			log = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		}
		w := &Worker{
			ID:            id,
			Pool:          r.pool,
			Sources:       &library.Sources{Pool: r.pool, Made: r.sources.Made},
			Segments:      r.segments,
			SegmentsURI:   r.storeURI,
			Scratch:       t.TempDir(),
			Kernel:        &fakeKernel{cpus: 64},
			Log:           log,
			Media:         media.Open,
			GPU:           gpu,
			Slots:         4,
			Idle:          time.Minute,
			Lead:          time.Hour,
			MemoryBudget:  64 << 30,
			ScratchBudget: 1 << 40,
			Lease:         10 * time.Second,
			Heartbeat:     200 * time.Millisecond,
			NoSweep:       true,
		}
		w.Hub = &Hub{Pool: r.pool, Log: w.Log}
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); w.Hub.Run(liveCtx) }()
		go func() { defer wg.Done(); w.Present(liveCtx, "worker", r.storeURI, 200*time.Millisecond) }()
		go func() { defer wg.Done(); w.Run(acceptCtx) }()
		go func() { wg.Wait(); close(done) }()
		return w, cancelAccept, stopLive, done
	}

	var logged lockedBuffer
	gpu1 := &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	w1, cancelW1Accept, stopW1Live, w1Done := makeWorker("gpu-drain-w1", gpu1, &logged)
	t.Cleanup(func() {
		cancelW1Accept()
		stopW1Live()
		<-w1Done
	})
	waitFor(t, "worker 1 ready", 10*time.Second, func() bool {
		return r.locked(w1.ID)
	})

	j := r.jobs(t)
	viewerErr := make(chan error, 1)
	go func() {
		body, err := r.fetch(t, j, psid(23), 0)
		if err == nil && len(body) == 0 {
			err = errors.New("empty segment")
		}
		viewerErr <- err
	}()

	waitFor(t, "worker 1 GPU ffmpeg active", 15*time.Second, func() bool {
		_, err := os.Stat(entered)
		return err == nil
	})

	// Start peer worker 2 before draining worker 1.
	w2, cancelW2Accept, stopW2Live, w2Done := makeWorker("gpu-drain-w2", nil, nil)
	t.Cleanup(func() {
		cancelW2Accept()
		stopW2Live()
		<-w2Done
	})
	waitFor(t, "worker 2 ready", 10*time.Second, func() bool {
		return r.locked(w2.ID)
	})

	// Begin drain on worker 1, then release its failing GPU ffmpeg.
	cancelW1Accept()
	if err := w1.BeginDrain(ctx); err != nil {
		t.Fatalf("w1 BeginDrain: %v", err)
	}
	f, err := os.OpenFile(release, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("go\n")
	f.Close()

	select {
	case err := <-viewerErr:
		if err != nil {
			t.Fatalf("viewer failed during GPU decode failure on draining worker: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("viewer timed out waiting for peer handoff")
	}

	drainCtx, cancelDrain := context.WithTimeout(ctx, 20*time.Second)
	defer cancelDrain()
	w1.WaitDrain(drainCtx)
	if drainCtx.Err() != nil {
		t.Fatal("worker 1 did not finish draining")
	}

	if failed := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state = 'failed'", r.hash); failed != 0 {
		t.Errorf("found %d failed jobs during drain handoff, want 0", failed)
	}
	if cancelled := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND worker = $2 AND state = 'cancelled' AND error LIKE '%worker is draining%'", r.hash, w1.ID); cancelled != 1 {
		t.Errorf("found %d draining-cancelled jobs for worker 1, want 1", cancelled)
	}
	if strings.Contains(logged.String(), "GPU decode failed; retrying this job on the CPU") {
		t.Errorf("draining worker spuriously retried on CPU: %s", logged.String())
	}
	if names := gpu1.ProfileNames(); len(names) != 1 || names[0] != string(DecodeH264) {
		t.Errorf("draining worker disabled healthy profile during drain: %v", names)
	}
}

// A stall on a GPU job is the device's, not the film's. The worker's own
// evidence is seeded so that the same stall with the CPU decode would be
// counted: passing gpuDecode{} at the stallEvidence call in encode then puts
// a row in conversion_stalls and fails this test.
func TestRigGPUStallIsNotCountedAgainstTheFilm(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	bin := t.TempDir()
	// Hangs only the GPU ffmpeg, so a job that reaches decode stalls and one
	// that does not runs to the end. Real ffmpeg answers the CPU retry.
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *"-hwaccel_device"*) exec sleep 60 ;;
esac
exec %s "$@"
`, shellQuote(testenv.FFmpeg(t)))
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r.worker(t, func(w *Worker) {
		w.Stall = time.Second
		w.GPU = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
		w.made = map[string]map[int]time.Time{r.spec.Hash(): {1: time.Now()}}
	})
	j := r.jobs(t)
	if _, err := r.fetch(t, j, psid(12), 0); err != nil {
		t.Fatalf("the job retried after the GPU stall made no segment: %v", err)
	}
	if n := r.count(t, "SELECT count(*) FROM conversion_stalls"); n != 0 {
		t.Fatalf("%d stalls counted against the film; a GPU stall is the device's", n)
	}
}

// A GPU job that stood still is run again on the CPU, and one that stands still there at the segment the GPU run did has
// failed at it twice. It ends as nobody's, as a fresh job's second stall does, and none is made for the viewer who
// waited, which would stand still at it a third time. Every ffmpeg here hangs, so both runs of the one job stand still at
// the start; without the rule the job ends as the worker's fault to be made again, and a second one makes the third stall.
func TestRigAGPUJobThatStandsStillAtTheSameSegmentOnItsCPURetryGetsNoFreshJob(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var logged lockedBuffer
	r.worker(t, func(w *Worker) {
		w.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		w.Stall = time.Second
		w.GPU = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	})
	j := r.jobs(t)
	_, err := r.fetch(t, j, psid(13), 0)
	var failed FailedError
	if !errors.As(err, &failed) || !strings.Contains(failed.Reason, "no segment") {
		t.Fatalf("got %v", err)
	}
	if got := strings.Count(logged.String(), "GPU decode failed; retrying this job on the CPU"); got != 1 {
		t.Errorf("the job was retried on the CPU %d times, want its GPU stall retried once: %s", got, logged.String())
	}
	if jobs := r.count(t, "SELECT count(*) FROM transcode_jobs"); jobs != 1 {
		t.Errorf("%d jobs ran, want the one whose GPU run and CPU retry both stood still", jobs)
	}
	if ended := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed' AND fault IS NULL AND NOT again"); ended != 1 {
		t.Errorf("%d jobs ended as nobody's fault with no fresh job, want the one that stood still twice", ended)
	}
}

func TestGPUProbeSamplesDecodeWithFFmpeg(t *testing.T) {
	ffmpeg := testenv.FFmpeg(t)
	dir := t.TempDir()
	want := map[DecodeProfile]struct{ codec, profile, pixFmt string }{
		DecodeH264:   {"h264", "High", "yuv420p"},
		DecodeHEVC:   {"hevc", "Main", "yuv420p"},
		DecodeHEVC10: {"hevc", "Main 10", "yuv420p10le"},
	}
	for _, shape := range decodeProfiles {
		t.Run(string(shape.name), func(t *testing.T) {
			raw, err := base64.StdEncoding.DecodeString(shape.sample)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, string(shape.name)+"."+shape.format)
			if err := os.WriteFile(file, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-select_streams", "v:0",
				"-show_entries", "stream=codec_name,profile,pix_fmt,width,height",
				"-of", "json", "-f", shape.format, file).Output()
			if err != nil {
				t.Fatalf("ffprobe failed: %v", err)
			}
			var parsed struct {
				Streams []struct {
					CodecName string `json:"codec_name"`
					Profile   string `json:"profile"`
					PixFmt    string `json:"pix_fmt"`
					Width     int    `json:"width"`
					Height    int    `json:"height"`
				} `json:"streams"`
			}
			if err := json.Unmarshal(out, &parsed); err != nil {
				t.Fatalf("unmarshal ffprobe output %q: %v", string(out), err)
			}
			if len(parsed.Streams) != 1 {
				t.Fatalf("got %d streams, want 1: %s", len(parsed.Streams), out)
			}
			st := parsed.Streams[0]
			exp := want[shape.name]
			if st.CodecName != exp.codec || st.Profile != exp.profile || st.PixFmt != exp.pixFmt {
				t.Fatalf("got %+v, want %+v", st, exp)
			}
			if st.Width < 256 || st.Height < 256 {
				t.Fatalf("probe sample %s is %dx%d, want at least 256x256", shape.name, st.Width, st.Height)
			}
			if out, err := exec.CommandContext(t.Context(), ffmpeg, "-nostdin", "-v", "error",
				"-f", shape.format, "-i", file, "-frames:v", "1", "-f", "null", "-").CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg decode failed: %v: %s", err, out)
			}
		})
	}
}

// A genuine GPU fault disables the profile in transcode_nodes only for the
// bounded cooldown; once the cooldown elapses, refreshRow automatically
// republishes the profile without restarting the worker.
func TestRigGPUCooldownRecoversInWorkerRow(t *testing.T) {
	r := newRig(t, nil)
	const id = "gpu-cooldown"
	r.addNode(t, id, 2, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{h264}' WHERE id = $1`, id)

	var clockMu sync.Mutex
	current := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		current = current.Add(d)
		clockMu.Unlock()
	}

	const cooldown = 3 * time.Minute
	gpu := &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true},
		Cooldown: cooldown,
		Now:      now,
	}
	w := &Worker{ID: id, Pool: r.pool, GPU: gpu}
	look := &lookConn{w: w}
	defer look.close()

	rowProfiles := func() []string {
		t.Helper()
		var got []string
		if err := r.pool.QueryRow(context.Background(), "SELECT gpu_decode_profiles FROM transcode_nodes WHERE id = $1", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	metricProfiles := func() []string {
		t.Helper()
		ch := make(chan prometheus.Metric, 64)
		go func() {
			defer close(ch)
			w.Collect(ch)
		}()
		var got []string
		for m := range ch {
			if !strings.Contains(m.Desc().String(), "jellyscale_worker_gpu_decode_profile") {
				continue
			}
			var pb dto.Metric
			if err := m.Write(&pb); err != nil {
				t.Fatal(err)
			}
			for _, label := range pb.GetLabel() {
				if label.GetName() == "profile" && pb.GetGauge().GetValue() == 1 {
					got = append(got, label.GetValue())
				}
			}
		}
		return got
	}
	if got := metricProfiles(); len(got) != 1 || got[0] != string(playback.DecodeH264) {
		t.Fatalf("metric before fault = %v, want [h264]", got)
	}
	if !gpu.disable(DecodeH264) {
		t.Fatal("genuine fault did not disable h264")
	}
	seen := time.Time{}
	w.refreshRow(context.Background(), look, &seen)
	if got := rowProfiles(); len(got) != 0 {
		t.Fatalf("row during cooldown = %v, want empty", got)
	}
	if got := metricProfiles(); len(got) != 0 {
		t.Fatalf("metric during cooldown = %v, want empty", got)
	}
	advance(cooldown - time.Second)
	w.refreshRow(context.Background(), look, &seen)
	if got := rowProfiles(); len(got) != 0 {
		t.Fatalf("row just before cooldown expired = %v, want empty", got)
	}
	if got := metricProfiles(); len(got) != 0 {
		t.Fatalf("metric just before cooldown expired = %v, want empty", got)
	}
	advance(time.Second)
	w.refreshRow(context.Background(), look, &seen)
	if got := rowProfiles(); len(got) != 1 || got[0] != string(playback.DecodeH264) {
		t.Fatalf("row after cooldown expired = %v, want [h264]", got)
	}
	if got := metricProfiles(); len(got) != 1 || got[0] != string(playback.DecodeH264) {
		t.Fatalf("metric after cooldown expired = %v, want [h264]", got)
	}
}

// A store read failure during a GPU-decoded job must never disable the GPU
// profile or trigger a spurious CPU retry on the failing read.
func TestRigStoreReadFailureDoesNotDisableGPU(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	mediaURI := "file://" + film(t)
	var logged lockedBuffer
	var gpu *GPUDecode
	base, err := storetest.Open(mediaURI)
	if err != nil {
		t.Fatal(err)
	}
	cut := &seekCutStore{Store: base}
	cut.refuses.Store(1000)
	r.worker(t, func(w *Worker) {
		w.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		gpu = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
		w.GPU = gpu
		w.Media = func(uri string) (store.Store, error) {
			if uri == mediaURI {
				return cut, nil
			}
			return storetest.Open(uri)
		}
	})
	j := r.jobs(t)
	_, fetchErr := r.fetch(t, j, psid(24), 0)
	if fetchErr == nil {
		t.Fatal("expected fetch to fail when store refuses every read")
	}
	if names := gpu.ProfileNames(); len(names) != 1 || names[0] != string(DecodeH264) {
		t.Fatalf("store read failure disabled healthy GPU profile: %v", names)
	}
	if strings.Contains(logged.String(), "GPU decode failed; retrying this job on the CPU") {
		t.Fatalf("store read failure triggered a CPU retry: %s", logged.String())
	}
}

type hungReadStore struct {
	store.Store
	release <-chan struct{}
}

func (s *hungReadStore) Open(ctx context.Context, key string, offset int64, version string) (io.ReadCloser, store.Object, error) {
	body, obj, err := s.Store.Open(ctx, key, offset, version)
	if err != nil {
		return nil, store.Object{}, err
	}
	return &hungReadBody{ReadCloser: body, ctx: ctx, release: s.release}, obj, nil
}

type hungReadBody struct {
	io.ReadCloser
	ctx     context.Context
	release <-chan struct{}
}

func (b *hungReadBody) Read([]byte) (int, error) {
	select {
	case <-b.release:
		return 0, io.EOF
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
}

// A stall caused by a hung source read is not a GPU fault: the GPU profile
// stays enabled and the worker does not waste a CPU retry.
func TestRigGPUStallFromHungReadDoesNotDisableGPU(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	mediaURI := "file://" + film(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	base, err := storetest.Open(mediaURI)
	if err != nil {
		t.Fatal(err)
	}
	hung := &hungReadStore{Store: base, release: release}
	var logged lockedBuffer
	var gpu *GPUDecode
	r.worker(t, func(w *Worker) {
		w.Stall = time.Second
		w.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		gpu = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
		w.GPU = gpu
		w.Media = func(uri string) (store.Store, error) {
			if uri == mediaURI {
				return hung, nil
			}
			return storetest.Open(uri)
		}
	})
	j := r.jobs(t)
	fetchDone := make(chan struct{})
	go func() {
		defer close(fetchDone)
		_, _ = r.fetch(t, j, psid(25), 0)
	}()
	waitFor(t, "stalled GPU job logged and failed", 15*time.Second, func() bool {
		return strings.Contains(logged.String(), "a re-encode made no progress and was stopped") &&
			r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state = 'failed'", r.hash) >= 1
	})
	releaseOnce.Do(func() { close(release) })
	<-fetchDone
	if names := gpu.ProfileNames(); len(names) != 1 || names[0] != string(DecodeH264) {
		t.Fatalf("hung source read stall disabled healthy GPU profile: %v (log: %s)", names, logged.String())
	}
	if strings.Contains(logged.String(), "GPU decode failed; retrying this job on the CPU") {
		t.Fatalf("hung source read stall triggered a CPU retry: %s", logged.String())
	}
	if !strings.Contains(logged.String(), "input_waiting=true") {
		t.Fatalf("expected input_waiting=true in stall log: %s", logged.String())
	}
}

// A stall on a prepared-rendition job is not attributed to the GPU device: the
// GPU profile stays enabled and no CPU retry runs.
func TestRigGPUPrepareJobStallDoesNotDisableGPU(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	prepSpec := r.spec
	prepSpec.Prepared = true
	prepHash := prepSpec.Hash()
	raw, err := json.Marshal(prepSpec)
	if err != nil {
		t.Fatal(err)
	}
	var jobID int64
	if err := r.pool.QueryRow(context.Background(), `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, helper, prepare, cost)
		VALUES ($1, $2, 'prepare', 0, 0, $3, true, true, 1) RETURNING id`, prepHash, raw, playback.OutputVersion).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(context.Background(), `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, attempts)
		VALUES ($1, $2, 1, 3, 0, 0)`, prepHash, prepSpec.Source); err != nil {
		t.Fatal(err)
	}

	var logged lockedBuffer
	var gpu *GPUDecode
	r.worker(t, func(w *Worker) {
		w.Stall = time.Second
		w.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		gpu = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
		w.GPU = gpu
	})
	waitFor(t, "prepare job stalled and ended", 15*time.Second, func() bool {
		var state string
		if err := r.pool.QueryRow(context.Background(), "SELECT state FROM transcode_jobs WHERE id = $1", jobID).Scan(&state); err != nil {
			return false
		}
		return (state == "failed" || state == "cancelled") &&
			strings.Contains(logged.String(), "a re-encode made no progress and was stopped")
	})
	if names := gpu.ProfileNames(); len(names) != 1 || names[0] != string(DecodeH264) {
		t.Fatalf("prepare job stall disabled healthy GPU profile: %v (log: %s)", names, logged.String())
	}
	if strings.Contains(logged.String(), "GPU decode failed; retrying this job on the CPU") {
		t.Fatalf("prepare job stall triggered a CPU retry: %s", logged.String())
	}
}

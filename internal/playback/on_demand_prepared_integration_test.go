//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

// optInOnDemand makes only the API believe the films location prepares. The worker in these rigs declares no prepare
// location, so no background rendition is made before Play: whatever is built is what the viewer's on-demand job
// builds.
func optInOnDemand(deploy *rig) {
	deploy.apiService.Prepare = []string{"films"}
}

func onDemandOptions(cores float64) []rigOption {
	return []rigOption{withOptions(rigOptions{silence: playbacks.Silence, workerCores: cores, maxProcs: 4, sweepEvery: time.Hour})}
}

// preparedPlan says whether a playback's stored plan asks for the prepared spec.
func (deploy *rig) preparedPlan(id string) bool {
	return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid
		AND COALESCE(plan->'streams'->'v'->>'hash', plan->'streams'->'p'->>'hash') IN (SELECT spec_hash FROM prepared_renditions)
		AND `+preparedStreamSQL, id) == 1
}

// A 4K film with no prepared rendition is made on demand at the prepared spec: the job is an ordinary viewer job, the
// viewer is served while it is made, and its whole output becomes the prepared rendition, which the next Play selects
// from stored segments with no new job and a fresh keep.
func TestPlayMakesAndPromotesAPreparedRendition(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Quiet Harbour (2004).mp4": uhd(t, "teal", 9, false),
	}, onDemandOptions(2)...)
	optInOnDemand(deploy)

	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": mp4Browser()})
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND NOT helper
		AND (spec->>'Prepared')::boolean`); n != 1 {
		t.Fatalf("%d on-demand prepared jobs, want one", n)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND helper`); n != 0 {
		t.Fatalf("on-demand rendition ran as a helper: %d", n)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE ready_at IS NULL AND kept_at > now() - interval '1 minute'`); n != 1 {
		t.Fatal("Play did not start an unready rendition row")
	}

	// Streams while the job runs: the player gets a whole 1080p SDR H.264 picture, not a promise of one.
	whole := deploy.whole(playing)
	if got := probed(t, whole, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Errorf("the rendition's picture is %q, want h264,1920,1080", got)
	}
	if got := probed(t, whole, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
		t.Errorf("the rendition is still in PQ: %q", got)
	}

	servertest.WaitUntil(t, "the completed rendition to be promoted", func() bool {
		return deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") == 1
	})
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE made = segments AND generation = 0
		AND evicted_at IS NULL AND attempts = 0 AND kept_at > now() - interval '1 minute'`); n != 1 {
		t.Fatal("the completed output was not promoted with a fresh keep")
	}

	jobs := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare")
	second := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": mp4Browser()})
	if !deploy.preparedPlan(second.ID) {
		t.Fatal("the next Play did not select the promoted rendition")
	}
	if got := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare"); got != jobs {
		t.Fatalf("the next Play asked for %d jobs where the rendition was already made", got-jobs)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE kept_at > now() - interval '10 seconds'`); n != 1 {
		t.Fatal("the next Play did not refresh the rendition's keep")
	}
}

// firstOf is a stream's init segment and its first segment, as a player that has just read its playlist gets them.
func (deploy *rig) firstOf(playing converted, uri string) []byte {
	deploy.t.Helper()
	listed := fetch(deploy.t, deploy.base, playing.in(uri), nil)
	var content []byte
	segments := 0
	for _, line := range strings.Split(string(listed.body), "\n") {
		name, isInit := strings.CutPrefix(line, `#EXT-X-MAP:URI="`)
		if !isInit && (line == "" || strings.HasPrefix(line, "#")) {
			continue
		}
		got := deploy.segment(playing, path.Dir(uri)+"/"+strings.TrimSuffix(name, `"`))
		if got.status != http.StatusOK {
			deploy.t.Fatalf("%s %s: %d %s", uri, name, got.status, got.body)
		}
		content = append(content, got.body...)
		if segments++; segments == 2 {
			break
		}
	}
	return content
}

// minuteOfUHD is a 4K film of about a minute: nine seconds encoded, then repeated by copy. Encoding the whole minute
// outlasts the fixture's hang limit on a busy runner.
func minuteOfUHD(t *testing.T, color string) []byte {
	t.Helper()
	short := filepath.Join(t.TempDir(), "short.mp4")
	if err := os.WriteFile(short, uhd(t, color, 9, false), 0o600); err != nil {
		t.Fatal(err)
	}
	return made(t, ".mp4", "-stream_loop", "6", "-i", short, "-c", "copy", "-tag:v", "hvc1")
}

// A prepared picture with its sound as a separate stream takes a hair more cores than the picture alone. On a worker
// the picture all but fills, Play still makes it on demand, and that worker makes the sound while the picture is still
// being made. The encoder reads at real time, so the minute of picture is running throughout.
func TestPlayMakesAPreparedPictureAndItsSoundOnASmallWorker(t *testing.T) {
	deploy := started(t, map[string][]byte{"Quiet Harbour (2004).mp4": minuteOfUHD(t, "teal")},
		withOptions(rigOptions{silence: playbacks.Silence, workerCores: 2, maxProcs: 4, sweepEvery: time.Hour, ffmpegRate: "1"}))
	optInOnDemand(deploy)

	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": separate(mp4Browser())})
	if !deploy.preparedPlan(playing.ID) {
		t.Fatal("Play did not make the prepared rendition")
	}

	master := fetch(t, deploy.base, playing.Link, nil)
	video, sounds := parseMediaURIs(string(master.body))
	if len(sounds) != 1 {
		t.Fatalf("want the sound as a separate stream:\n%s", master.body)
	}

	// The picture first, so that its job has already taken the cores when the sound is asked for.
	if got := probed(t, deploy.firstOf(playing, video), "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Errorf("the rendition's picture is %q, want h264,1920,1080", got)
	}
	for _, uri := range sounds {
		if got := probed(t, deploy.firstOf(playing, uri), "a:0", "stream=codec_name"); got != "aac" {
			t.Errorf("the sound stream is %q, want aac", got)
		}
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'running'`); n != 2 {
		t.Fatalf("%d jobs running, want the picture and its sound side by side", n)
	}
}

// pressedCPU is a worker with a CPU request and no limit, on a node whose CPU pressure the test sets.
type pressedCPU struct {
	transcode.Kernel
	pressure *atomic.Int64
}

func (pressedCPU) Bound() string                  { return "" }
func (k pressedCPU) CPUPressure() (float64, bool) { return float64(k.pressure.Load()), true }

// A worker with only a CPU request takes no new job while its CPUs are wanted. The sound of the picture it is already
// making is not new work, since Play admitted the two together: it is taken at once, and the viewer is not moved to a
// combined stream for want of it.
func TestAPressedWorkerTakesTheSoundOfThePictureItMakes(t *testing.T) {
	t.Setenv("JELLYSCALE_CPU_REQUEST", "2000") // As the reference manifest declares a worker's request.
	var pressure atomic.Int64
	deploy := started(t, map[string][]byte{"Quiet Harbour (2004).mp4": minuteOfUHD(t, "teal")},
		withOptions(rigOptions{silence: playbacks.Silence, workerCores: 2, maxProcs: 4, sweepEvery: time.Hour, ffmpegRate: "1",
			kernel: pressedCPU{referenceCPU{transcode.SystemKernel()}, &pressure}}))
	optInOnDemand(deploy)

	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": separate(mp4Browser())})
	master := fetch(t, deploy.base, playing.Link, nil)
	video, sounds := parseMediaURIs(string(master.body))
	if len(sounds) != 1 {
		t.Fatalf("want the sound as a separate stream:\n%s", master.body)
	}
	deploy.firstOf(playing, video)
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE kind = 'audio' AND state = 'queued' AND reserved`); n != 1 {
		t.Fatalf("%d sound jobs still unasked for once the picture runs, want one", n)
	}

	pressure.Store(50)
	for _, uri := range sounds {
		asked := time.Now()
		sound := deploy.firstOf(playing, uri)
		t.Logf("the sound's first segment came %s after it was asked for", time.Since(asked).Round(time.Millisecond))
		if got := probed(t, sound, "a:0", "stream=codec_name"); got != "aac" {
			t.Errorf("the sound stream is %q, want aac", got)
		}
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'running'`); n != 2 {
		t.Fatalf("%d jobs running, want the picture and its sound side by side", n)
	}
}

// On a worker that holds the ordinary 1080p conversion but not the prepared one, Play streams the live conversion and
// leaves preparation to the background. Its segments are never promoted and nothing says prepared to the viewer.
func TestPlayOnASlowWorkerStreamsTheOrdinaryConversion(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Quiet Harbour (2004).mp4": uhd(t, "teal", 9, false),
	}, onDemandOptions(1.8)...)
	optInOnDemand(deploy)

	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": mp4Browser()})
	if deploy.preparedPlan(playing.ID) {
		t.Fatal("a slow worker was promised a prepared rendition")
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean`); n != 0 {
		t.Fatalf("a slow worker started %d prepared jobs", n)
	}
	whole := deploy.whole(playing)
	if got := probed(t, whole, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Errorf("the live conversion's picture is %q, want h264,1920,1080", got)
	}
	if n := deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL"); n != 0 {
		t.Fatal("ordinary live segments were promoted as a prepared rendition")
	}
}

// Once a prepared rendition has expired and the sweep has tombstoned it, an eligible Play with a saved position starts
// the prepared spec again from that position, serves segments of the current generation while it is made, and clears
// the tombstone. Work of the removed generation is never selected.
func TestExpiredPreparedRenditionResumesOnDemand(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Quiet Harbour (2004).mp4": uhd(t, "teal", 9, false),
	}, onDemandOptions(2)...)
	optInOnDemand(deploy)

	// Make a whole rendition first, then age it out and tombstone it as the sweep does, moving the spec on a generation.
	first := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": mp4Browser()})
	_ = deploy.whole(first)
	servertest.WaitUntil(t, "the first rendition to be promoted", func() bool {
		return deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") == 1
	})
	deploy.sql(`UPDATE prepared_renditions SET made = 0, ready_at = NULL, evicted_at = now(), kept_at = now() - interval '31 days'`)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation)
		SELECT spec_hash, 1 FROM prepared_renditions`)
	deploy.sql("DELETE FROM transcode_jobs")

	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "startMs": 4000, "device": mp4Browser()})
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean
		AND start_segment = 1 AND generation = 1`); n != 1 {
		t.Fatalf("resume did not start a prepared job at segment 1 of the current generation: %d", n)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE evicted_at IS NULL AND kept_at > now() - interval '1 minute'`); n != 1 {
		t.Fatal("demand did not clear the expired rendition's tombstone")
	}
	// Request only the init and the segment the resume starts on, so the job stays the current generation's partial
	// run from segment 1 rather than making a separate run from segment 0.
	names := deploy.segmentNames(playing)
	init := deploy.segment(playing, names[0])
	seg := deploy.segment(playing, names[2])
	if init.status != http.StatusOK || seg.status != http.StatusOK {
		t.Fatalf("the resumed rendition's first requested pieces: init %d %s, segment %d %s", init.status, init.body, seg.status, seg.body)
	}
	if got := probed(t, append(append([]byte{}, init.body...), seg.body...), "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Errorf("the resumed rendition's picture is %q, want h264,1920,1080", got)
	}
	servertest.WaitUntil(t, "the resumed generation's job to finish", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean
			AND start_segment = 1 AND generation = 1 AND state = 'done'`) == 1
	})
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 1 AND made = 0
		AND ready_at IS NULL AND evicted_at IS NULL`); n != 1 {
		t.Fatal("a partial resume promoted or altered the unready current-generation rendition")
	}

	// A ready rendition of an earlier generation is not served: the current generation starts its own job and the
	// old row is reset to unready current-generation work. The generation moves on so the new job's segments are not
	// the previous job's stored ones.
	deploy.sql(`UPDATE prepared_renditions SET generation = 0, made = segments, ready_at = now(), evicted_at = NULL, kept_at = now()`)
	deploy.sql(`UPDATE spec_generations SET generation = 2`)
	deploy.sql("DELETE FROM transcode_jobs")
	again := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "startMs": 4000, "device": mp4Browser()})
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean
		AND start_segment = 1 AND generation = 2`); n != 1 {
		t.Fatalf("a ready old-generation rendition was served instead of starting current-generation work: %d", n)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 2 AND made = 0
		AND ready_at IS NULL AND evicted_at IS NULL`); n != 1 {
		t.Fatal("demand did not reset the old-generation rendition row to unready current-generation work")
	}
	againNames := deploy.segmentNames(again)
	againInit := deploy.segment(again, againNames[0])
	againSeg := deploy.segment(again, againNames[2])
	if againInit.status != http.StatusOK || againSeg.status != http.StatusOK {
		t.Fatalf("the current generation's first requested pieces: init %d %s, segment %d %s", againInit.status, againInit.body, againSeg.status, againSeg.body)
	}
	servertest.WaitUntil(t, "the current generation's job to finish", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean
			AND start_segment = 1 AND generation = 2 AND state = 'done'`) == 1
	})
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 2 AND made = 0
		AND ready_at IS NULL AND evicted_at IS NULL`); n != 1 {
		t.Fatal("the partial current-generation job promoted the rendition")
	}
}

// The shared made budget is enforced by the sweep and the background preparer, not at Play: even with the last
// sweep's stored size far over budget, Play still offers the on-demand prepared rendition and promotes it when made.
func TestPlayOffersOnDemandPreparedWhenStoredBudgetIsFull(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Quiet Harbour (2004).mp4": uhd(t, "teal", 9, false),
	}, onDemandOptions(2)...)
	optInOnDemand(deploy)
	servertest.WaitUntil(t, "the first sweep to record the stored size", func() bool {
		return deploy.count("SELECT count(*) FROM sweeps WHERE name = 'segments' AND store_bytes IS NOT NULL") == 1
	})
	deploy.sql(`UPDATE sweeps SET store_bytes = 1000000000000 WHERE name = 'segments'`)

	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": mp4Browser()})
	if !deploy.preparedPlan(playing.ID) {
		t.Fatal("Play did not offer the prepared rendition while the stored size was over budget")
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean`); n != 1 {
		t.Fatalf("%d on-demand prepared jobs, want one", n)
	}
	_ = deploy.whole(playing)
	servertest.WaitUntil(t, "the on-demand rendition to be promoted", func() bool {
		return deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") == 1
	})
}

// A capacity refusal is still told with the published reason: a worker that can hold neither spec answers
// machines-too-slow, writes no playback, and starts no prepared row.
func TestPlayRefusalWithNoPreparedPromise(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Quiet Harbour (2004).mp4": uhd(t, "teal", 9, false),
	}, onDemandOptions(0.5)...)
	optInOnDemand(deploy)

	got := deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": mp4Browser()})
	if got.status != http.StatusUnprocessableEntity || !strings.Contains(string(got.body), "machines-too-slow") {
		t.Fatalf("a Play no worker can hold: %d %s, want 422 machines-too-slow", got.status, got.body)
	}
	if n := deploy.count("SELECT count(*) FROM playbacks"); n != 0 {
		t.Fatalf("%d playbacks were written for a refused Play", n)
	}
	if n := deploy.count("SELECT count(*) FROM prepared_renditions"); n != 0 {
		t.Fatal("a refused Play wrote a prepared row")
	}
}

//go:build integration

package playback_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

// optInOnDemand makes only the API believe the films location prepares with a shared budget. The worker in these
// rigs declares no prepare location, so no background rendition is made before Play: whatever is built is what the
// viewer's on-demand job builds.
func optInOnDemand(deploy *rig) {
	deploy.apiService.Prepare = []string{"films"}
	deploy.apiService.Budget = 20 << 30
}

func onDemandOptions(cores float64) []rigOption {
	return []rigOption{withOptions(rigOptions{silence: playbacks.Silence, workerCores: cores, maxProcs: 4, sweepEvery: time.Hour})}
}

// preparedPlan says whether a playback's stored plan asks for the prepared spec.
func (deploy *rig) preparedPlan(id string) bool {
	return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid
		AND (plan->'streams'->'p'->>'hash') = (SELECT spec_hash FROM prepared_renditions LIMIT 1)
		AND (plan->'streams'->'p'->'spec'->>'Prepared')::boolean`, id) == 1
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
	if got := probed(t, deploy.whole(playing), "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Errorf("the resumed rendition's picture is %q, want h264,1920,1080", got)
	}
}

// With no room in the shared made budget, Play does not start a prepared job: it streams the ordinary conversion.
func TestPlayFallsBackToLiveWhenTheSharedBudgetHasNoRoom(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Quiet Harbour (2004).mp4": uhd(t, "teal", 9, false),
	}, onDemandOptions(2)...)
	deploy.apiService.Prepare = []string{"films"}
	deploy.apiService.Budget = 1

	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": mp4Browser()})
	if deploy.preparedPlan(playing.ID) {
		t.Fatal("a rendition was offered with no budget room")
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean`); n != 0 {
		t.Fatal("a prepared job was started with no budget room")
	}
	_ = deploy.whole(playing)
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

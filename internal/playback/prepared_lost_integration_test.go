//go:build integration

package playback_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// When the made store loses a ready prepared rendition's segments (before or
// after a sweep runs), viewers still play the title cleanly, the stale ready
// row is cleared so it stops reading as ready, and the preparer rebuilds it to
// ready without manual database edits.
func TestLostPreparedRenditionPlaysCleanlyBeforeAndAfterSweep(t *testing.T) {
	// 4 cores holds the live 1080p conversion of 4K HDR (3.6 cores) while staying
	// below the prepared preset's viewer-job cost (4.5 cores), exercising both
	// reconciliation and the live-conversion fallback without manual DB edits.
	deploy := started(t, map[string][]byte{
		"Amber Wharf (2006).mp4": uhd(t, "navy", 9, true),
	}, withOptions(rigOptions{workerCores: 4, sweepEvery: 400 * time.Millisecond}), preparing)
	deploy.waitForPrepared(1)

	titleID := deploy.filmID("Amber Wharf")
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())

	wipeMade := func() {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(deploy.madePath(), "segments")); err != nil {
			t.Fatal(err)
		}
	}

	// Scenario A: wipe the made store and play BEFORE the next sweep runs.
	// Replacing the worker with a 1-hour sweep interval ensures claimSweep skips
	// sweeping on startup (sweeps.at is fresh from the run above), while the worker
	// can still serve the live transcode job started by Play / segment access.
	deploy.worker.Terminate()
	deploy.waitForNoWorker()
	wipeMade()
	preSweepWorker := deploy.anotherWorker(workerOptions{cores: 4, sweepEvery: time.Hour})
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 0 AND ready_at IS NOT NULL AND evicted_at IS NULL`); n != 1 {
		t.Fatalf("expected stale ready row in generation 0 before pre-sweep Play, got %d", n)
	}

	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	whole := deploy.whole(playing)
	if got := probed(t, whole, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Fatalf("pre-sweep playback picture is %q, want h264,1920,1080", got)
	}
	if got := probed(t, whole, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
		t.Fatalf("pre-sweep playback is still in PQ: %q", got)
	}
	// The stale ready row must have been cleared and moved to generation 1,
	// and a follow-up Play must no longer offer it as prepared.
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 1 AND ready_at IS NULL AND evicted_at IS NULL`); n != 1 {
		t.Fatalf("expected pre-sweep playback to clear ready row to generation 1, got %d", n)
	}
	followUp := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	if n := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND COALESCE((plan->'streams'->'p'->'spec'->>'Prepared')::boolean, false)`, followUp.ID); n != 0 {
		t.Fatalf("follow-up Play still offered the lost rendition as prepared")
	}
	if got := probed(t, deploy.whole(followUp), "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Fatalf("follow-up Play picture is %q, want h264,1920,1080", got)
	}

	// Scenario B: restart a worker with a fast sweep interval so the preparer rebuilds
	// generation 1 to ready; then stop the worker, wipe the made store again, start a
	// worker with a fast sweep interval, confirm Sweep reconciles the lost rendition
	// to generation 2, confirm Play still streams cleanly, and confirm it rebuilds to ready.
	preSweepWorker.Terminate()
	deploy.waitForNoWorker()
	rebuilder := deploy.anotherWorker(workerOptions{cores: 4, sweepEvery: 400 * time.Millisecond})
	servertest.WaitUntil(t, "lost rendition from Scenario A to be rebuilt to ready", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 1 AND ready_at IS NOT NULL AND evicted_at IS NULL`) == 1
	})

	var genBefore int
	if err := conn.QueryRow(context.Background(), `SELECT generation FROM prepared_renditions`).Scan(&genBefore); err != nil {
		t.Fatal(err)
	}
	rebuilder.Terminate()
	deploy.waitForNoWorker()
	wipeMade()
	postSweepWorker := deploy.anotherWorker(workerOptions{cores: 4, sweepEvery: 400 * time.Millisecond})

	servertest.WaitUntil(t, "sweep to advance lost ready prepared rendition generation", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation > $1 AND evicted_at IS NULL`, genBefore) == 1
	})

	// Play and stream every segment after sweep reconciled the stale row.
	afterSweep := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	wholeAfter := deploy.whole(afterSweep)
	if got := probed(t, wholeAfter, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Fatalf("post-sweep playback picture is %q, want h264,1920,1080", got)
	}
	if got := probed(t, wholeAfter, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
		t.Fatalf("post-sweep playback is still in PQ: %q", got)
	}

	// Preparer / worker rebuilds it back to ready with no manual DB edits.
	servertest.WaitUntil(t, "lost rendition to be rebuilt to ready after sweep", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation > $1 AND ready_at IS NOT NULL AND evicted_at IS NULL`, genBefore) == 1
	})

	// Scenario C: delete only segment 2 (init.mp4 and 0.mp4 remain intact so api's
	// CheckPrepared passes) before sweep runs. stream must detect the missing segment,
	// clear ready, fall back to the live conversion (4 cores < 4.5 prepared viewer cost),
	// and play cleanly; the preparer then rebuilds it to ready.
	var hash string
	if err := conn.QueryRow(context.Background(), `SELECT spec_hash, generation FROM prepared_renditions`).Scan(&hash, &genBefore); err != nil {
		t.Fatal(err)
	}
	postSweepWorker.Terminate()
	deploy.waitForNoWorker()
	seg2 := filepath.Join(deploy.madePath(), "segments", hash, strconv.Itoa(genBefore), "2.mp4")
	if err := os.Remove(seg2); err != nil {
		t.Fatal(err)
	}
	partialWorker := deploy.anotherWorker(workerOptions{cores: 4, sweepEvery: time.Hour})
	partialPlay := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	wholePartial := deploy.whole(partialPlay)
	if got := probed(t, wholePartial, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Fatalf("partial-loss playback picture is %q, want h264,1920,1080", got)
	}
	if got := probed(t, wholePartial, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
		t.Fatalf("partial-loss playback is still in PQ: %q", got)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation > $1 AND ready_at IS NULL AND evicted_at IS NULL`, genBefore); n != 1 {
		t.Fatalf("expected stream segment access to clear ready row past generation %d, got %d", genBefore, n)
	}
	partialWorker.Terminate()
	deploy.waitForNoWorker()
	deploy.anotherWorker(workerOptions{cores: 4, sweepEvery: 400 * time.Millisecond})
	servertest.WaitUntil(t, "partial-loss rendition to be rebuilt to ready", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation > $1 AND ready_at IS NOT NULL AND evicted_at IS NULL`, genBefore) == 1
	})
}

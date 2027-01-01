//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/collection"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

type blockingStatStore struct {
	store.Store
}

func (b blockingStatStore) Stat(ctx context.Context, _ string) (store.Object, error) {
	<-ctx.Done()
	return store.Object{}, ctx.Err()
}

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
	}, withOptions(rigOptions{workerCores: 4, maxProcs: 8, sweepEvery: 400 * time.Millisecond}), preparing)
	deploy.waitForPrepared(2)

	titleID := deploy.filmID("Amber Wharf")
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())

	var videoHash string
	if err := conn.QueryRow(context.Background(), `SELECT spec_hash FROM transcode_jobs WHERE prepare AND kind = 'muxed' LIMIT 1`).Scan(&videoHash); err != nil {
		t.Fatal(err)
	}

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
	preSweepWorker := deploy.anotherWorker(workerOptions{cores: 4, maxProcs: 8, sweepEvery: time.Hour})
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 0 AND ready_at IS NOT NULL AND evicted_at IS NULL`); n != 2 {
		t.Fatalf("expected stale ready rows in generation 0 before pre-sweep Play, got %d", n)
	}

	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	// With made mounted on api, the very first Play must clear the stale ready video row
	// and plan Prepared=false before any segment request hits stream.
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 1 AND ready_at IS NULL AND evicted_at IS NULL`); n != 1 {
		t.Fatalf("expected api Play to clear stale ready video row to generation 1 before hitting stream, got %d", n)
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND `+preparedStreamSQL, playing.ID); n != 0 {
		t.Fatalf("expected first api Play to plan Prepared=false before hitting stream")
	}
	whole := deploy.whole(playing)
	if got := probed(t, whole, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Fatalf("pre-sweep playback picture is %q, want h264,1920,1080", got)
	}
	if got := probed(t, whole, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
		t.Fatalf("pre-sweep playback is still in PQ: %q", got)
	}
	// A follow-up Play must also not offer it as prepared.
	followUp := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	if n := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND `+preparedStreamSQL, followUp.ID); n != 0 {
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
	rebuilder := deploy.anotherWorker(workerOptions{cores: 4, maxProcs: 8, sweepEvery: 400 * time.Millisecond})
	servertest.WaitUntil(t, "lost rendition from Scenario A to be rebuilt to ready", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND generation = 1 AND ready_at IS NOT NULL AND evicted_at IS NULL`, videoHash) == 1
	})

	var genBefore int
	if err := conn.QueryRow(context.Background(), `SELECT generation FROM prepared_renditions WHERE spec_hash = $1`, videoHash).Scan(&genBefore); err != nil {
		t.Fatal(err)
	}
	rebuilder.Terminate()
	deploy.waitForNoWorker()
	wipeMade()
	postSweepWorker := deploy.anotherWorker(workerOptions{cores: 4, maxProcs: 8, sweepEvery: 400 * time.Millisecond})

	servertest.WaitUntil(t, "sweep to advance lost ready prepared rendition generation", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND generation > $2 AND evicted_at IS NULL`, videoHash, genBefore) == 1
	})

	// Play and stream every segment after sweep reconciled the stale row.
	afterSweep := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	wholeAfter := deploy.whole(afterSweep)
	deploy.end(deploy.credential, afterSweep.ID)
	if got := probed(t, wholeAfter, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Fatalf("post-sweep playback picture is %q, want h264,1920,1080", got)
	}
	if got := probed(t, wholeAfter, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
		t.Fatalf("post-sweep playback is still in PQ: %q", got)
	}

	// Preparer / worker rebuilds it back to ready with no manual DB edits.
	servertest.WaitUntil(t, "lost rendition to be rebuilt to ready after sweep", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND generation > $2 AND ready_at IS NOT NULL AND evicted_at IS NULL`, videoHash, genBefore) == 1
	})

	// Scenario C: delete only segment 2 (init.mp4 and 0.mp4 remain intact so api's
	// CheckPrepared passes) before sweep runs. stream must detect the missing segment,
	// clear ready, fall back to the live conversion (4 cores < 4.5 prepared viewer cost),
	// and play cleanly; the preparer then rebuilds it to ready.
	if err := conn.QueryRow(context.Background(), `SELECT generation FROM prepared_renditions WHERE spec_hash = $1`, videoHash).Scan(&genBefore); err != nil {
		t.Fatal(err)
	}
	postSweepWorker.Terminate()
	deploy.waitForNoWorker()
	seg2 := filepath.Join(deploy.madePath(), "segments", videoHash, strconv.Itoa(genBefore), "2.mp4")
	if err := os.Remove(seg2); err != nil {
		t.Fatal(err)
	}
	partialWorker := deploy.anotherWorker(workerOptions{cores: 4, maxProcs: 8, sweepEvery: time.Hour})
	partialPlay := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	wholePartial := deploy.whole(partialPlay)
	deploy.end(deploy.credential, partialPlay.ID)
	if got := probed(t, wholePartial, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Fatalf("partial-loss playback picture is %q, want h264,1920,1080", got)
	}
	if got := probed(t, wholePartial, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
		t.Fatalf("partial-loss playback is still in PQ: %q", got)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND generation > $2 AND ready_at IS NULL AND evicted_at IS NULL`, videoHash, genBefore); n != 1 {
		t.Fatalf("expected stream segment access to clear ready row past generation %d, got %d", genBefore, n)
	}
	partialWorker.Terminate()
	deploy.waitForNoWorker()
	deploy.anotherWorker(workerOptions{cores: 4, maxProcs: 8, sweepEvery: 400 * time.Millisecond})
	servertest.WaitUntil(t, "partial-loss rendition to be rebuilt to ready", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND generation > $2 AND ready_at IS NOT NULL AND evicted_at IS NULL`, videoHash, genBefore) == 1
	})
}

// Exercises api with Making.Segments == nil (no made store mounted on api):
//   - Simulate never mutates prepared_renditions or spec_generations even when made is wiped.
//   - A hanging Stat on api's CheckPrepared fails open without failing Play.
//   - Pre-sweep Play + segment access on stream clears ready, pins plan.streams.p
//     to the live fallback hash (preparedFallback = true, spec.Prepared = false)
//     so fallBehind and future segment requests stay on liveHash without mixing
//     raw prepared fragments after a live init even after generation 1 prepared
//     segments appear mid-stream.
func TestLostPreparedRenditionWithoutAPIMadeStorePinsLiveFallbackAndKeepsSimulatePure(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Silver Pier (2007).mp4": uhd(t, "navy", 9, true),
	}, withOptions(rigOptions{
		silence:     playbacks.Silence,
		workerCores: 4,
		maxProcs:    8,
		sweepEvery:  400 * time.Millisecond,
	}), preparing)
	deploy.waitForPrepared(2)

	titleID := deploy.filmID("Silver Pier")
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())

	var dev playbacks.Device
	rawDev, err := json.Marshal(mp4Browser())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawDev, &dev); err != nil {
		t.Fatal(err)
	}

	// Stop worker and wipe made store before any sweep runs.
	deploy.worker.Terminate()
	deploy.waitForNoWorker()
	if err := os.RemoveAll(filepath.Join(deploy.madePath(), "segments")); err != nil {
		t.Fatal(err)
	}

	// 1. Simulate with api's Segments wired to a wiped store must enter prepared()
	//    via isDryRun(), return the read-only prepared delivery, and never mutate DB state.
	versions, err := collection.Versions(context.Background(), deploy.apiService.Pool, titleID)
	if err != nil || len(versions) == 0 {
		t.Fatalf("collection.Versions: %v (len %d)", err, len(versions))
	}
	origSeg := deploy.apiService.Making.Segments
	deploy.apiService.Making.Segments = store.NewPosix(deploy.madePath())
	exp, err := deploy.apiService.Simulate(context.Background(), playbacks.Request{
		TitleID:  titleID,
		Versions: versions,
		Device:   dev,
	})
	if err != nil {
		t.Fatalf("Simulate failed: %v", err)
	}
	if exp.Delivery == nil || exp.Delivery.Way != "prepared" {
		t.Fatalf("Simulate delivery = %+v, want non-nil prepared delivery", exp.Delivery)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 0 AND ready_at IS NOT NULL AND evicted_at IS NULL`); n != 2 {
		t.Fatalf("Simulate mutated prepared_renditions: got %d ready gen-0 rows, want 2", n)
	}
	if n := deploy.count(`SELECT count(*) FROM spec_generations WHERE generation <> 0`); n != 0 {
		t.Fatalf("Simulate mutated spec_generations: got %d non-zero rows, want 0", n)
	}

	// 2. Hanging Stat on api's CheckPrepared fails open within its sub-context timeout
	//    instead of exhausting Play's databaseWait.
	deploy.apiService.Making.Segments = blockingStatStore{Store: store.NewPosix(deploy.madePath())}
	hungPlay := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE generation = 0 AND ready_at IS NOT NULL AND evicted_at IS NULL`); n != 2 {
		t.Fatalf("hanging Stat cleared healthy ready rows: got %d ready gen-0 rows, want 2", n)
	}
	deploy.end(deploy.credential, hungPlay.ID)

	// 3. api with Making.Segments == nil: Play offers the stale prepared row;
	//    stream detects missing init.mp4, clears ready, and pins plan.streams.v
	//    to the live fallback hash (preparedFallback = true, spec.Prepared = false).
	deploy.apiService.Making.Segments = origSeg // nil in in-process api
	preSweepWorker := deploy.anotherWorker(workerOptions{cores: 4, maxProcs: 8, sweepEvery: time.Hour})
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	names := deploy.segmentNames(playing)
	// For separate-audio delivery, fetch v/init.m4s and v/0.m4s directly.
	var vInit, vSeg0, vSeg1, vSeg2 string
	for _, n := range names {
		if strings.HasPrefix(n, "v/") || !strings.Contains(n, "/") {
			switch {
			case vInit == "":
				vInit = n
			case vSeg0 == "":
				vSeg0 = n
			case vSeg1 == "":
				vSeg1 = n
			case vSeg2 == "":
				vSeg2 = n
			}
		}
	}
	if vInit == "" {
		vInit, vSeg0, vSeg1, vSeg2 = names[0], names[1], names[2], names[3]
	}
	if got := deploy.segment(playing, vInit); got.status != 200 {
		t.Fatalf("init segment failed: %d %s", got.status, got.body)
	}
	if got := deploy.segment(playing, vSeg0); got.status != 200 {
		t.Fatalf("segment 0 failed: %d %s", got.status, got.body)
	}

	var preparedHash, liveHash string
	var isPrepared, pinnedFallback bool
	if err := conn.QueryRow(context.Background(), `SELECT
			r.spec_hash,
			COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->>'hash',
			COALESCE((COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->'spec'->>'Prepared')::boolean, false),
			COALESCE((COALESCE(p.plan->'streams'->'v', p.plan->'streams'->'p')->>'preparedFallback')::boolean, false)
		FROM playbacks p JOIN prepared_renditions r ON r.generation = 1 AND r.ready_at IS NULL AND r.evicted_at IS NULL
		WHERE p.id = $1::uuid`, playing.ID).Scan(&preparedHash, &liveHash, &isPrepared, &pinnedFallback); err != nil {
		t.Fatal(err)
	}
	if isPrepared || !pinnedFallback || liveHash == "" || liveHash == preparedHash {
		t.Fatalf("expected playback pinned to live fallback: preparedHash=%q liveHash=%q isPrepared=%v pinnedFallback=%v",
			preparedHash, liveHash, isPrepared, pinnedFallback)
	}

	// 4. Simulate prepared generation 1 segments reappearing mid-stream: the pinned
	//    playback must keep serving from liveHash (with init prepended) and never
	//    mix raw prepared fragments into the decoder initialized with liveInit.
	gen1Dir := filepath.Join(deploy.madePath(), "segments", preparedHash, "1")
	if err := os.MkdirAll(gen1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen1Dir, "1.mp4"), []byte("NOT-A-VALID-LIVE-SEGMENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen1Dir, "2.mp4"), []byte("NOT-A-VALID-LIVE-SEGMENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	seg1 := deploy.segment(playing, vSeg1)
	seg2 := deploy.segment(playing, vSeg2)
	if seg1.status != 200 || seg2.status != 200 {
		t.Fatalf("segments after gen-1 prepared appeared: seg1=%d seg2=%d", seg1.status, seg2.status)
	}
	if strings.Contains(string(seg1.body), "NOT-A-VALID-LIVE-SEGMENT") || strings.Contains(string(seg2.body), "NOT-A-VALID-LIVE-SEGMENT") {
		t.Fatalf("pinned live-fallback playback mixed prepared gen-1 bytes into the stream")
	}
	if !strings.Contains(string(seg1.body), "ftyp") || !strings.Contains(string(seg1.body), "moov") {
		t.Fatalf("pinned live-fallback segment 1 did not prepend init")
	}
	// fallBehind reads plan.streams.p.hash == liveHash (and spec.Prepared == false).
	// Verify report stays live and does not end the playback.
	deploy.reportedLive(playing.ID, 0)
	if got := deploy.report(deploy.credential, playing.ID, 4_000); got.status != 204 || endsSoon(got) != "" {
		t.Fatalf("report during pinned live fallback: %d %q %s, want live", got.status, endsSoon(got), got.body)
	}

	preSweepWorker.Terminate()
	deploy.waitForNoWorker()
}

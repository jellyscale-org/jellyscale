//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// hdr360 is a compact 640x360 HEVC HDR10 film (cost 2.0, shared share 1.30)
// that exercises tone-mapped shared admission without saturating 2-CPU runners.
func hdr360(t *testing.T, color string, seconds int) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=640x360:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-c:a", "aac")
}

// sdr360 is a compact 640x360 HEVC SDR film (cost 1.4, fits alone on a 1.65-core worker).
func sdr360(t *testing.T, color string, seconds int) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=640x360:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds),
		"-map", "0:v", "-map", "1:a",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error", "-c:a", "aac")
}

// withMadeS3Proxy puts location.made in SeaweedFS behind an HTTP reverse proxy
// so a test can trickle or fail PUTs on the real wire without any production seam.
func withMadeS3Proxy(t *testing.T, onPut func(http.ResponseWriter, *http.Request, *httputil.ReverseProxy)) rigOption {
	t.Helper()
	return func(deploy *rig) {
		var target objectStore
		for _, entry := range testenv.S3(t) {
			name, uri, _ := strings.Cut(entry, "=")
			if target.bucket == "" || name == "seaweedfs" {
				target = parseObjectStore(t, uri)
			}
		}
		if target.bucket == "" {
			t.Fatal("the integration tier started no S3 object store")
		}
		upstream, err := url.Parse(target.endpoint)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(upstream)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && onPut != nil {
				onPut(w, r, proxy)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)

		prefix := "made-" + servertest.RandomHex(t, 6)
		remote, err := store.NewS3(store.S3Location{
			Name: "made", Endpoint: target.endpoint, Bucket: target.bucket, Region: target.region,
			Prefix: prefix, AccessKeyID: target.key, SecretAccessKey: target.secret,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { emptyStore(t, remote) })

		deploy.lines = withoutPrefix(deploy.lines, "location.made.")
		deploy.lines = append(deploy.lines,
			"location.made.kind = s3",
			"location.made.endpoint = "+srv.URL,
			"location.made.bucket = "+target.bucket,
			"location.made.region = "+target.region,
			"location.made.prefix = "+prefix)
		deploy.env = append(deploy.env,
			"JELLYSCALE_LOCATION_MADE_ACCESS_KEY_ID="+target.key,
			"JELLYSCALE_LOCATION_MADE_SECRET_ACCESS_KEY="+target.secret)
	}
}

// tricklePut reads r.Body slowly over duration while keeping bytes moving, then
// forwards the whole body to the real S3 store.
func tricklePut(duration time.Duration) func(http.ResponseWriter, *http.Request, *httputil.ReverseProxy) {
	return func(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		const steps = 25
		step := duration / steps
		for range steps {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(step):
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.ContentLength = int64(len(raw))
		proxy.ServeHTTP(w, r)
	}
}

// keyShape returns the recursive sorted key structure of a decoded JSON value
// so Play responses can be checked for schema equality without comparing dynamic values.
func keyShape(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = keyShape(val)
		}
		return out
	case []any:
		if len(x) == 0 {
			return []any{}
		}
		return []any{keyShape(x[0])}
	default:
		return fmt.Sprintf("%T", v)
	}
}

func (deploy *rig) reportPaused(credential, playbackID string, positionMs int64, paused bool) answer {
	deploy.t.Helper()
	return deploy.send(http.MethodPost, "/api/v1/playbacks/"+playbackID+"/reports", credential,
		map[string]any{"positionMs": positionMs, "paused": paused})
}

func (deploy *rig) waitForSegments(playing converted, names []string, upTo int) {
	deploy.t.Helper()
	// A player asks for the sound beside the picture, and no film is made ahead until it does.
	sound := deploy.defaultSound(playing)
	for i := 0; i <= upTo; i++ {
		for _, listed := range [][]string{names, sound} {
			if i >= len(listed) {
				continue
			}
			if got := deploy.segment(playing, listed[i]); got.status != http.StatusOK {
				deploy.t.Fatalf("segment %s: %d %s", listed[i], got.status, got.body)
			}
		}
	}
}

func (deploy *rig) countLog(needle string) int {
	return strings.Count(deploy.logs(), needle)
}

func (deploy *rig) madeMsOf(playbackID string) int64 {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	var got int64
	if err := conn.QueryRow(context.Background(),
		`SELECT COALESCE(made_ms, 0) FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&got); err != nil {
		deploy.t.Fatal(err)
	}
	return got
}

func (deploy *rig) slowCauseOf() string {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	var cause string
	_ = conn.QueryRow(context.Background(),
		`SELECT COALESCE(slow_cause, '') FROM spec_generations WHERE slow_cause <> '' ORDER BY slow_at DESC LIMIT 1`).Scan(&cause)
	return cause
}

func (deploy *rig) slowAtOf(cause string) time.Time {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	var at time.Time
	if err := conn.QueryRow(context.Background(),
		`SELECT slow_at FROM spec_generations WHERE slow_cause = $1 ORDER BY slow_at DESC LIMIT 1`, cause).Scan(&at); err != nil {
		deploy.t.Fatal(err)
	}
	return at
}

func (deploy *rig) playedConvertedAs(credential string, request map[string]any) converted {
	deploy.t.Helper()
	var got converted
	deploy.decode(deploy.play(credential, request), http.StatusCreated, &got)
	if got.Delivery != "hls" || !hlsLink.MatchString(got.Link) || got.StreamStartMs == nil {
		deploy.t.Fatalf("played %+v, want an HLS stream with its start", got)
	}
	return got
}

// Two 2.72-core workers admit a 4K HDR re-encode (cost 3.6) as shared, answer
// the exact same Play JSON shape as a single-worker re-encode, log the shared
// decision and capacities, survive a forward seek past the made end, and play
// all the way through the last 20 seconds without a false fall-behind end.
func TestSharedPlayAdmitsPairAndSeekPastMadeEndDoesNotEndIt(t *testing.T) {
	film := hdr4k(t, "pq", 40)

	// Reference Play JSON key shape from a single-worker re-encode.
	soloRig := started(t, map[string][]byte{"Shared Tide (2004).mp4": film},
		withOptions(rigOptions{maxProcs: 8, workerCores: 4}))
	soloAns := soloRig.play(soloRig.credential, map[string]any{"titleId": soloRig.filmID("Shared Tide"), "device": mp4Browser()})
	if soloAns.status != http.StatusCreated {
		t.Fatalf("solo play: %d %s", soloAns.status, soloAns.body)
	}
	var soloJSON any
	if err := json.Unmarshal(soloAns.body, &soloJSON); err != nil {
		t.Fatal(err)
	}

	// Shared pair: two 2.72-core workers (each below 3.6 alone, each above the 2.34 share).
	deploy := started(t, map[string][]byte{"Shared Tide (2004).mp4": film},
		withOptions(rigOptions{maxProcs: 8, workerCores: 2.72}))
	deploy.anotherWorker(workerOptions{maxProcs: 8, cores: 2.72})
	titleID := deploy.filmID("Shared Tide")

	sharedAns := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()})
	if sharedAns.status != http.StatusCreated {
		t.Fatalf("shared play: %d %s", sharedAns.status, sharedAns.body)
	}
	var sharedJSON any
	if err := json.Unmarshal(sharedAns.body, &sharedJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keyShape(soloJSON), keyShape(sharedJSON)) {
		t.Errorf("shared Play JSON shape differs from single-worker Play:\nsolo:   %#v\nshared: %#v", keyShape(soloJSON), keyShape(sharedJSON))
	}
	var playing converted
	if err := json.Unmarshal(sharedAns.body, &playing); err != nil {
		t.Fatal(err)
	}
	if logs := deploy.logs(); !strings.Contains(logs, "a conversion was admitted") || !strings.Contains(logs, `"how":"shared"`) {
		t.Errorf("operator log does not record shared admission with capacities:\n%s", logs)
	}

	names := deploy.segmentNames(playing)
	deploy.waitForSegments(playing, names, 1) // init + segment 0

	// Report at 0, then seek >20 s forward past the made end (e.g. 28 s): must not end conversion-stopped.
	if got := deploy.report(deploy.credential, playing.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("report at 0: %d %s", got.status, got.body)
	}
	if got := deploy.report(deploy.credential, playing.ID, 28000); got.status != http.StatusNoContent {
		t.Fatalf("report after forward seek past made end: %d %s", got.status, got.body)
	}

	// Stream through the final segment and send real reports in the last 20 s of the film:
	// the end-of-film guard must keep playback live once every segment is made.
	deploy.waitForSegments(playing, names, len(names)-1)
	if got := deploy.report(deploy.credential, playing.ID, 24000); got.status != http.StatusNoContent {
		t.Fatalf("report at 24s with full film made: %d %s", got.status, got.body)
	}
	time.Sleep(10 * time.Second)
	if got := deploy.report(deploy.credential, playing.ID, 34000); got.status != http.StatusNoContent {
		t.Fatalf("report at 34s in last 20s of finished film: %d %s", got.status, got.body)
	}
}

// A pair that cannot keep up plays on while the film it made ahead lasts, and
// ends playback by the report that finds that film still spent a piece's time
// after the one that first did, via reports a report interval apart on the row's
// clock. It writes one operator warning with cause=machine,
// cancels the live jobs, ignores a duplicate post-end report, refuses Play with
// machines-too-slow (and falls back to a playable sibling with chosen.because),
// and admits again as soon as a third worker joins. When a capable pair has one
// worker busy, Play answers machines-busy with Retry-After, never machines-too-slow.
func TestSlowPairEndsOnceItsFilmAheadIsSpentAndRefusesMachinesTooSlowUntilAnotherWorkerJoins(t *testing.T) {
	sdClip := clip(t, ".mp4", "blue", 480)
	deploy := started(t, map[string][]byte{
		"Slow Pair (2004)/Slow Pair (2004) - 360p.mp4": hdr360(t, "navy", 80),
	}, withOptions(rigOptions{workerCores: 1.65, ffmpegRate: "0.25"}))
	deploy.anotherWorker(workerOptions{cores: 1.65, ffmpegRate: "0.25"})

	titleID := deploy.filmID("Slow Pair")
	uhd := deploy.versionOfHeight(titleID, 360)
	uhdOnly := map[string]any{"titleId": titleID, "versionId": uhd, "device": mp4Browser()}

	playing := deploy.playedConverted(uhdOnly)
	deploy.wantSeparateStreams(playing)
	names := deploy.segmentNames(playing)
	// Build 24 s of contiguous made buffer (init + segments 0..5) before real-time reporting starts.
	deploy.waitForSegments(playing, names, 6)

	// The first report anchors the span at the frontier of the film made. The
	// viewer plays on through that film and then waits in the first piece the pair
	// has not made, so a piece it makes meanwhile still leaves under a piece ahead.
	deploy.stillLive(playing.ID, 0)
	waiting := deploy.madeMsOf(playing.ID) + 2_000
	var stoppedPos int64
	var stopped bool
	for pos := int64(10_000); pos <= 60_000; pos += 10_000 {
		// The span is aged a report interval in place of the wait between a
		// player's reports, so the judgement never waits on the machine's speed.
		deploy.ageSpan(playing.ID)
		position := min(pos, waiting)
		ans := deploy.report(deploy.credential, playing.ID, position)
		if ans.status == http.StatusGone {
			wantRefused(t, "report when slow pair fell behind", ans, http.StatusGone, "conversion-stopped", "play-again")
			stoppedPos = position
			stopped = true
			break
		}
		if ans.status != http.StatusNoContent {
			t.Fatalf("report at %dms: %d %s", position, ans.status, ans.body)
		}
	}
	if !stopped {
		t.Fatal("slow pair never ended playback via reports a report interval apart")
	}
	// The 24 s made first still held 4 s of film at 20 s, so the pair plays on
	// there and ends only once less than a piece is left ahead of the viewer and
	// the report before it found it so.
	if ahead := max(deploy.madeMsOf(playing.ID)-stoppedPos, 0); ahead >= 4_000 {
		t.Errorf("ended at position %dms with %dms of film made ahead; want it spent, under 4000", stoppedPos, ahead)
	}
	const warnMsg = "a conversion fell behind real time and its playback ended"
	if got := deploy.countLog(warnMsg); got != 1 {
		t.Errorf("fall-behind warning lines = %d, want 1", got)
	}
	if cause := deploy.slowCauseOf(); cause != "machine" {
		t.Errorf("spec_generations.slow_cause = %q, want machine", cause)
	}
	servertest.WaitUntil(t, "ended playback jobs to be cancelled", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`) == 0
	})

	// Duplicate report after fall-behind end changes nothing and leaves one operator warning.
	slowAtBefore := deploy.slowAtOf("machine")
	wantRefused(t, "duplicate post-end report", deploy.report(deploy.credential, playing.ID, stoppedPos),
		http.StatusGone, "conversion-stopped", "play-again")
	if got := deploy.countLog(warnMsg); got != 1 {
		t.Errorf("duplicate post-end report wrote extra warning line (count=%d, want 1)", got)
	}
	slowAtAfter := deploy.slowAtOf("machine")
	if !slowAtAfter.Equal(slowAtBefore) {
		t.Errorf("duplicate post-end report refreshed slow_at: %v -> %v", slowAtBefore, slowAtAfter)
	}

	// Unchanged slow pair refuses standalone 4K with machines-too-slow.
	wantRefused(t, "Play again on unchanged slow pair", deploy.play(deploy.credential, uhdOnly),
		http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
	// Its failure record counts the two workers and says the refusal is the pair's record,
	// not their cores, which the operator would otherwise read as a fault in the counting.
	servertest.WaitUntil(t, "the slow pair's failure record", func() bool {
		return deploy.count(`SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid AND reason = 'machines-too-slow'
			AND inputs->>'slowPair' = 'true' AND jsonb_array_length(inputs->'workers') = 2`, titleID) == 1
	})

	// A failed conversion of the same picture, remembered beside the slow record, still leaves nothing to try as one
	// combined stream: that conversion has neither record and would be admitted on the same slow pair.
	deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, error, ended_at, output_version)
		SELECT spec_hash, '{}', 'old-owner', 0, 0, 'failed', 'boom', now(), output_version FROM transcode_jobs
		WHERE spec_hash = (SELECT spec_hash FROM spec_generations WHERE slow_cause = 'machine') LIMIT 1`)
	wantRefused(t, "Play again on unchanged slow pair after a failed conversion", deploy.play(deploy.credential, uhdOnly),
		http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")
	if got := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`); got != 0 {
		t.Errorf("the refused Play left %d jobs queued or running, want none", got)
	}
	deploy.sql(`DELETE FROM transcode_jobs WHERE owner = 'old-owner'`)

	// Adding a playable 480p sibling falls back to it with chosen.because = machines-too-slow.
	deploy.put("Slow Pair (2004)/Slow Pair (2004) - 480p.mp4", sdClip)
	deploy.rescan()
	sd := deploy.versionOfHeight(titleID, 480)
	var fellBack struct {
		VersionID string `json:"versionId"`
		Chosen    any    `json:"chosen"`
	}
	deploy.decode(deploy.play(deploy.credential, uhdOnly), http.StatusCreated, &fellBack)
	if fellBack.VersionID != sd {
		t.Errorf("sibling choice played %s, want %s", fellBack.VersionID, sd)
	}
	same(t, "sibling chosen", fellBack.Chosen, `{"asked":"`+uhd+`","because":"machines-too-slow"}`)

	// A third worker joins: wait until all 3 are registered, then Play admits the HDR film again.
	deploy.anotherWorker(workerOptions{cores: 1.65})
	servertest.WaitUntil(t, "third worker to register", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_nodes WHERE roles = 'worker' AND locked`) == 3
	})
	admitted := deploy.playedConverted(uhdOnly)
	if admitted.VersionID != uhd {
		t.Errorf("after 3rd worker joined, played %s, want %s", admitted.VersionID, uhd)
	}
}

// A slow made store — completing slow Puts (8 s per 4 s segment, on shared
// workers paced at 0.85x so neither worker runs >= 1x alone) — ends playback
// once the film made ahead is spent, at the 10 s report cadence, names the made
// location and cause=store in operator logs, and causes Play to answer
// cannot-convert-now rather than machines-too-slow.
// A refused PUT also ends conversion and answers cannot-convert-now.
func TestSlowMadeLocationEndsWithStoreCauseAndAnswersCannotConvertNow(t *testing.T) {
	var mode atomic.Int32 // 0 = fast, 1 = completing 8s Put, 2 = refuse PUT with 500
	trickle := tricklePut(8 * time.Second)
	onPut := func(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy) {
		switch mode.Load() {
		case 1:
			trickle(w, r, proxy)
		case 2:
			http.Error(w, "made store refusing writes", http.StatusInternalServerError)
		default:
			proxy.ServeHTTP(w, r)
		}
	}

	deploy := started(t, map[string][]byte{"Store Tide (2004).mp4": hdr360(t, "navy", 80)},
		withMadeS3Proxy(t, onPut),
		withOptions(rigOptions{workerCores: 1.65, ffmpegRate: "0.85"}))
	deploy.anotherWorker(workerOptions{cores: 1.65, ffmpegRate: "0.85"})
	request := map[string]any{"titleId": deploy.filmID("Store Tide"), "device": mp4Browser()}

	playing := deploy.playedConverted(request)
	deploy.wantSeparateStreams(playing)
	names := deploy.segmentNames(playing)
	// Build 24 s of contiguous buffer at fast store speed (init + segments 0..5).
	deploy.waitForSegments(playing, names, 6)

	// Switch the made S3 proxy to slow trickle and wait until a job has found its
	// Puts slow; the viewer then plays through the film made ahead, reporting a
	// report interval apart.
	mode.Store(1)
	servertest.WaitUntil(t, "a job to find the made location slow", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND slow_cause = 'store' AND kind <> 'audio'`) > 0
	})
	// The first report anchors the span at the frontier of the film made; the
	// viewer then waits in the first piece the store has not taken, so a piece it
	// takes meanwhile still leaves under a piece ahead.
	deploy.stillLive(playing.ID, 0)
	waiting := deploy.madeMsOf(playing.ID) + 2_000
	var stoppedPos int64
	var stopped bool
	for pos := int64(10_000); pos <= 60_000; pos += 10_000 {
		// The span is aged a report interval in place of the wait between a
		// player's reports, so the judgement never waits on the machine's speed.
		deploy.ageSpan(playing.ID)
		position := min(pos, waiting)
		ans := deploy.report(deploy.credential, playing.ID, position)
		if ans.status == http.StatusGone {
			wantRefused(t, "report when made store fell behind", ans, http.StatusGone, "conversion-stopped", "play-again")
			stoppedPos = position
			stopped = true
			break
		}
		if ans.status != http.StatusNoContent {
			t.Fatalf("report at %dms: %d %s", position, ans.status, ans.body)
		}
	}
	if !stopped {
		t.Fatal("slow made store never ended playback via reports a report interval apart")
	}
	if ahead := max(deploy.madeMsOf(playing.ID)-stoppedPos, 0); ahead >= 4_000 {
		t.Errorf("ended at %dms with %dms of film made ahead; want it spent, under 4000", stoppedPos, ahead)
	}
	if logs := deploy.logs(); !strings.Contains(logs, `"cause":"store"`) || !strings.Contains(logs, `"made_location":"made"`) {
		t.Errorf("operator log does not name cause=store and made_location=made:\n%s", logs)
	}
	if cause := deploy.slowCauseOf(); cause != "store" {
		t.Errorf("spec_generations.slow_cause = %q, want store", cause)
	}
	titleID := request["titleId"]
	versionID := deploy.onlyVersion(deploy.filmID("Store Tide")).ID
	device := deploy.text(`SELECT device_id::text FROM playbacks WHERE id = $1::uuid`, playing.ID)
	deploy.wantFix(deploy.wantLogged("a playback ended mid-film", map[string]any{"playback": playing.ID, "title": titleID, "version": versionID,
		"device": device, "app": "android-mobile", "reason": "conversion-stopped", "position_ms": stoppedPos,
		"cause": "the conversion fell behind real time: the made location could not keep up"}))
	// Immediate Play answers cannot-convert-now, NEVER machines-too-slow.
	wantRefused(t, "Play while made store is slow", deploy.play(deploy.credential, request),
		http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")
	deploy.wantFix(deploy.wantLogged("a Play was refused", map[string]any{"title": titleID, "version": versionID,
		"reason": "cannot-convert-now", "cause": "the made location could not keep up"}))

	// Once the made store recovers and the store slow window passes, Play admits again.
	mode.Store(0)
	deploy.sql(`UPDATE spec_generations SET slow_at = now() - interval '2 minutes'`)
	again := deploy.playedConverted(request)
	if got := deploy.segment(again, names[1]); got.status != http.StatusOK {
		t.Fatalf("segment after store recovery: %d %s", got.status, got.body)
	}
	// A refused PUT on an unmade segment also ends playback and makes Play answer cannot-convert-now.
	mode.Store(2)
	lastSeg := deploy.segment(again, names[len(names)-1])
	wantRefused(t, "segment whose made-store PUT was refused", lastSeg, http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "report after refused PUT", deploy.report(deploy.credential, again.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
	deploy.wantFix(deploy.wantLogged("a playback ended mid-film", map[string]any{"playback": again.ID, "title": titleID, "reason": "conversion-stopped"}))
	wantRefused(t, "Play after refused made-store PUT", deploy.play(deploy.credential, request),
		http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")
}

// A report sent after a playback has silently ended answers playback-ended
// (never conversion-stopped), leaves ended_because='silent', and writes no
// fall-behind warning line or slow spec record even past the 20 s window.
func TestReportAfterSilentEndAnswersPlaybackEndedAndWritesNoFallBehindRecord(t *testing.T) {
	deploy := started(t, map[string][]byte{"Silent Tide (2004).mp4": sdr360(t, "navy", 60)},
		withOptions(rigOptions{maxProcs: 4, workerCores: 2, silence: 3 * time.Second}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Silent Tide"), "device": mp4Browser()})
	names := deploy.segmentNames(playing)
	// Keep the playback live while segment 0 encodes on slow runners, then stop reporting.
	stopKeepalive := make(chan struct{})
	keepaliveDone := make(chan struct{})
	go func() {
		defer close(keepaliveDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopKeepalive:
				return
			case <-ticker.C:
				_ = deploy.report(deploy.credential, playing.ID, 0)
			}
		}
	}()
	deploy.waitForSegments(playing, names, 1)
	close(stopKeepalive)
	<-keepaliveDone

	if got := deploy.report(deploy.credential, playing.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("initial report: %d %s", got.status, got.body)
	}
	// Stop ffmpeg so no further segments are made, then age the last report
	// past the 3 s silence and the made anchor past the 20 s fall-behind
	// window, so both ends are already reached when the late report is
	// judged and the absence checks below cannot run before the window.
	pids := childFFmpegPIDs(deploy.worker.PID())
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGSTOP)
	}
	t.Cleanup(func() {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGCONT)
		}
	})
	deploy.sql(`UPDATE playbacks SET reported_at = now() - interval '1 minute',
		made_at = now() - interval '1 minute', made_ms = COALESCE(made_ms, 0)
		WHERE id = $1::uuid`, playing.ID)

	wantRefused(t, "report after silent end", deploy.report(deploy.credential, playing.ID, 0),
		http.StatusGone, "playback-ended", "play-again")
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_because = 'silent'`, playing.ID); got != 1 {
		t.Errorf("playback ended_because is not 'silent'")
	}
	if got := deploy.countLog("a conversion fell behind real time"); got != 0 {
		t.Errorf("silent end wrote %d fall-behind warning lines, want 0", got)
	}
	if cause := deploy.slowCauseOf(); cause != "" {
		t.Errorf("silent end wrote spec_generations.slow_cause = %q, want empty", cause)
	}
}

// Paused playback does not accumulate shortfall across reports, and a brief
// slowdown that recovers before the shortfall bound keeps the film playing.
func TestBriefDipAndPausedPlaybackDoNotEndFilm(t *testing.T) {
	deploy := started(t, map[string][]byte{"Pause Tide (2004).mp4": sdr360(t, "maroon", 60)},
		withOptions(rigOptions{maxProcs: 4, workerCores: 2}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Pause Tide"), "device": mp4Browser()})
	names := deploy.segmentNames(playing)
	deploy.waitForSegments(playing, names, 2) // init + segments 0, 1

	// Pause ffmpeg via SIGSTOP on the worker's child processes and send paused reports past 20 s.
	pids := childFFmpegPIDs(deploy.worker.PID())
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGSTOP)
	}
	t.Cleanup(func() {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGCONT)
		}
	})
	for i := range 3 {
		if got := deploy.reportPaused(deploy.credential, playing.ID, 4000, true); got.status != http.StatusNoContent {
			t.Fatalf("paused report %d: %d %s", i, got.status, got.body)
		}
		if i < 2 {
			time.Sleep(10 * time.Second)
		}
	}
	// Unpause ffmpeg and resume playback: brief dip recovers and next segment returns 200.
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGCONT)
	}
	if got := deploy.report(deploy.credential, playing.ID, 4000); got.status != http.StatusNoContent {
		t.Fatalf("report on resume: %d %s", got.status, got.body)
	}
	if got := deploy.segment(playing, names[3]); got.status != http.StatusOK {
		t.Fatalf("segment after recovery: %d %s", got.status, got.body)
	}
}

// Two 1.65-core workers at 0.60x each keep an HDR film (cost 2.0, share 1.30)
// up together (1.20x). Film A alone on W1 (0.60x) would fall behind, so its
// helper on W2 is what its next 20 s depend on: a newcomer (SDR cost 1.4 <= 1.65)
// is refused machines-busy rather than given that room, Film A plays on with its
// helper, and once Film A ends the newcomer plays.
func TestANewcomerIsRefusedWhileAPlayDependsOnItsHelper(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Giveup Film (2004).mp4":   hdr360(t, "navy", 80),
		"Newcomer Film (2004).mp4": sdr360(t, "olive", 80),
	}, withOptions(rigOptions{workerCores: 1.65, ffmpegRate: "0.60"}))
	deploy.anotherWorker(workerOptions{cores: 1.65, ffmpegRate: "0.60"})

	filmA := deploy.filmID("Giveup Film")
	filmB := deploy.filmID("Newcomer Film")
	reqA := map[string]any{"titleId": filmA, "device": mp4Browser()}
	reqB := map[string]any{"titleId": filmB, "device": mp4Browser()}

	playingA := deploy.playedConverted(reqA)
	names := deploy.segmentNames(playingA)
	// Fetching init.mp4 triggers job 1 (and its eager shared helper job 2 at
	// start_number 4). Pause the helper's ffmpeg until after the newcomer
	// refusal assertion so it cannot advance past the 20 s kept window before
	// waitForSegments finishes on slower runners.
	if got := deploy.segment(playingA, names[0]); got.status != http.StatusOK {
		t.Fatalf("segment %s: %d %s", names[0], got.status, got.body)
	}
	var helperPID int
	servertest.WaitUntil(t, "Film A's helper ffmpeg to start", func() bool {
		helperPID = childFFmpegPIDWithArg(os.Getpid(), "-start_number", "4")
		return helperPID > 0
	})
	resumed := false
	resumeHelper := func() {
		if !resumed && helperPID > 0 {
			resumed = true
			_ = syscall.Kill(helperPID, syscall.SIGCONT)
		}
	}
	t.Cleanup(resumeHelper)
	if err := syscall.Kill(helperPID, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP helper ffmpeg %d: %v", helperPID, err)
	}
	deploy.waitForSegments(playingA, names, 2) // init + segments 0, 1
	servertest.WaitUntil(t, "Film A's helper to run beside its own job", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND COALESCE(spec->>'ToneMap', '') <> ''`) >= 2
	})

	secondUser := deploy.signInSecondPerson()
	refused := deploy.play(secondUser, reqB)
	wantRefused(t, "newcomer while Film A depends on its helper", refused, http.StatusServiceUnavailable, "machines-busy", "retry")
	if cancelled := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'cancelled'`); cancelled != 0 {
		t.Errorf("the newcomer's refusal cancelled %d of Film A's jobs, want 0", cancelled)
	}

	// Film A plays on with its helper: its report is answered as playing, and both its jobs run.
	if ans := deploy.report(deploy.credential, playingA.ID, 0); ans.status != http.StatusNoContent {
		t.Fatalf("Film A report: %d %s", ans.status, ans.body)
	}
	if running := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND COALESCE(spec->>'ToneMap', '') <> ''`); running < 2 {
		t.Errorf("Film A runs %d jobs after the newcomer's refusal, want its own job and its helper", running)
	}
	resumeHelper()

	// Film A ends: room returns and the newcomer plays.
	if got := deploy.end(deploy.credential, playingA.ID); got.status != http.StatusNoContent {
		t.Fatalf("end Film A: %d %s", got.status, got.body)
	}
	servertest.WaitUntil(t, "Film A's jobs to finish stopping", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`) == 0
	})
	playingB := deploy.playedConvertedAs(secondUser, reqB)
	if got := deploy.segment(playingB, deploy.segmentNames(playingB)[1]); got.status != http.StatusOK {
		t.Fatalf("newcomer first segment once Film A ended: %d %s", got.status, got.body)
	}
}

// A playback that fell behind and ended (its worker gone, its span aged in its
// row, as the other fall-behind checks force it) is played again from the last
// place it reported, and the pieces made before the end are still there.
func TestPlayResumesAtTheLastPlaceAfterAFallBehindEnd(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Resume Film (2004).mp4": sdr360(t, "teal", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	request := map[string]any{"titleId": deploy.filmID("Resume Film"), "device": mp4Browser()}
	playing := deploy.playedConverted(request)
	deploy.waitForSegments(playing, deploy.segmentNames(playing), 2)
	deploy.worker.Terminate()

	deploy.reportedLive(playing.ID, 0)
	streamStart := int64(0)
	if playing.StreamStartMs != nil {
		streamStart = *playing.StreamStartMs
	}
	// Under a piece of film is left ahead of the viewer, so its next piece is what the viewer waits for.
	stoppedPos := streamStart + max(deploy.madeMsOf(playing.ID)-2_000, 0)
	// The span is aged; the report's own move from 0 records the place, as a player's would.
	// That report finds the film spent and the playback goes on; the next ends it.
	deploy.sql(`UPDATE playbacks SET made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID)
	deploy.stillLive(playing.ID, stoppedPos)
	deploy.ageSpan(playing.ID)
	wantRefused(t, "report of a playback fallen behind", deploy.report(deploy.credential, playing.ID, stoppedPos), http.StatusGone, "conversion-stopped", "play-again")
	before := storedSegmentNames(t, deploy.madePath())

	deploy.anotherWorker()
	resumed := deploy.playedConverted(request)
	if resumed.StartMs != stoppedPos {
		t.Errorf("played again from %d ms, want the last reported place %d", resumed.StartMs, stoppedPos)
	}
	after := storedSegmentNames(t, deploy.madePath())
	for _, name := range before {
		if !slices.Contains(after, name) {
			t.Errorf("stored piece %s disappeared across the end and the replay", name)
		}
	}
}

// storedSegmentNames are the pieces kept under the made location's root, sorted.
func storedSegmentNames(t *testing.T, root string) []string {
	t.Helper()
	var names []string
	_ = filepath.WalkDir(filepath.Join(root, "segments"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".mp4") {
			rel, _ := filepath.Rel(root, p)
			names = append(names, rel)
		}
		return nil
	})
	slices.Sort(names)
	return names
}

func childFFmpegPIDWithArg(parentPID int, flag, value string) int {
	want := "\x00" + flag + "\x00" + value + "\x00"
	for _, pid := range childFFmpegPIDs(parentPID) {
		cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
		if err == nil && strings.Contains(string(cmdline), want) {
			return pid
		}
	}
	return 0
}

func childFFmpegPIDs(parentPID int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		var pid int
		if _, err := fmt.Sscanf(entry.Name(), "%d", &pid); err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		raw := string(stat)
		closeParen := strings.LastIndex(raw, ")")
		if closeParen < 0 || !strings.Contains(raw[:closeParen], "ffmpeg") {
			continue
		}
		var state string
		var ppid int
		if _, err := fmt.Sscanf(raw[closeParen+2:], "%s %d", &state, &ppid); err == nil && ppid == parentPID {
			pids = append(pids, pid)
		}
	}
	return pids
}

// wantSeparateStreams fails the test unless the playback's picture and sound are
// separate streams, so a combined one is something a refusal could fall back to.
func (deploy *rig) wantSeparateStreams(playing converted) {
	deploy.t.Helper()
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND (plan->>'separateAudio')::boolean`, playing.ID) != 1 {
		deploy.t.Fatal("the playback is on one combined stream")
	}
}

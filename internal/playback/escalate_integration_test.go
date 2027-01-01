//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

func openRigPool(t *testing.T, deploy *rig) *pgxpool.Pool {
	t.Helper()
	parsed, err := url.Parse(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + deploy.db.Name
	pool, err := pgxpool.New(context.Background(), parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func readStoredPlan(t *testing.T, pool *pgxpool.Pool, playbackID string) playbacks.Plan {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(context.Background(), `SELECT plan FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&raw); err != nil {
		t.Fatalf("reading plan: %v", err)
	}
	var plan playbacks.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("decoding plan: %v", err)
	}
	return plan
}

func hlsStreamMoveDevice(codecs ...map[string]any) map[string]any {
	d := hlsHDRDevice(codecs...)
	d["subtitles"] = map[string]any{"externalText": []string{"webvtt"}}
	return d
}

func seedWholePrepared(t *testing.T, deploy *rig, hash string, s spec.Spec, segments int) {
	t.Helper()
	dir := filepath.Join(deploy.madePath(), "segments", hash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"init.mp4", "0.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("prepared"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 0) ON CONFLICT DO NOTHING`, hash)
	deploy.sql(`INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, $3, now(), now())
		ON CONFLICT (spec_hash) DO UPDATE SET ready_at = now(), evicted_at = NULL, made = $3, segments = $3, generation = 0`,
		hash, s.Source, segments)
}

func seedReadySDRPreparedForVersion(t *testing.T, pool *pgxpool.Pool, deploy *rig, titleID, versionID string, plan playbacks.Plan) spec.Spec {
	t.Helper()
	copies, _, err := collection.Copies(context.Background(), pool, titleID)
	if err != nil {
		t.Fatal(err)
	}
	var found *collection.Copy
	for i := range copies {
		if copies[i].VersionID == versionID && !copies[i].Held {
			found = &copies[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("no present copy found for version %s", versionID)
	}
	initial := storedPicture(plan)
	prepSpec, ok := transcode.PreparedSpec(versionID, *found, initial.LengthMs*10_000, !initial.Estimated)
	if !ok {
		t.Fatalf("PreparedSpec returned !ok for version %s", versionID)
	}
	seedWholePrepared(t, deploy, prepSpec.Hash(), prepSpec, max(2, int((initial.LengthMs+3999)/4000)))
	return prepSpec
}

// storedPicture is the plan's picture stream, whether or not the sound is apart from it.
func storedPicture(plan playbacks.Plan) playbacks.PlanStream {
	if picture, ok := plan.Streams["v"]; ok {
		return picture
	}
	return plan.Streams["p"]
}

func streamURL(playing converted, stream, segment string) string {
	return strings.TrimSuffix(playing.Link, "/main.m3u8") + "/" + stream + "/" + path.Base(segment)
}

// An explicit audio pick is held by one version only, so a playback that picked
// one is never moved to another version's sound of the same language: when its
// version can't go on, it ends. Without a pick it moves.
func TestAPickedSoundKeepsAMoveOnItsVersion(t *testing.T) {
	english := func(size string) []byte {
		return made(t, ".mkv", "-f", "lavfi", "-i", "color=c=navy:size="+size+":rate=24:duration=6",
			"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
			"-keyint_min", "48", "-sc_threshold", "0", "-c:a", "aac", "-metadata:s:a:0", "language=eng")
	}
	const played = "Twin Tide (2004)/Twin Tide (2004) - 180p.mkv"
	for name, picked := range map[string]bool{"picked": true, "not picked": false} {
		t.Run(name, func(t *testing.T) {
			deploy := started(t, map[string][]byte{
				played: english("320x180"),
				"Twin Tide (2004)/Twin Tide (2004) - 120p.mkv": english("214x120"),
			})
			titleID := deploy.filmID("Twin Tide")
			larger, smaller := deploy.versionOfHeight(titleID, 180), deploy.versionOfHeight(titleID, 120)
			request := map[string]any{"titleId": titleID, "device": mp4Browser()}
			if picked {
				for _, each := range deploy.versions(titleID) {
					for _, track := range each.Tracks {
						if each.ID == larger && track.Kind == "audio" {
							request["audioTrackId"] = track.ID
						}
					}
				}
				if request["audioTrackId"] == nil {
					t.Fatal("the larger version has no audio track")
				}
			}
			playing := deploy.playedConverted(request)
			if playing.VersionID != larger {
				t.Fatalf("Play started on version %s, want %s", playing.VersionID, larger)
			}
			if err := os.Rename(filepath.Join(deploy.films, played), filepath.Join(t.TempDir(), "away.mkv")); err != nil {
				t.Fatal(err)
			}

			if picked {
				// Its own version may still be tried another way before the playback ends.
				got := deploy.segmentAfterMoves(playing, "init.mp4")
				wantRefused(t, "the picked version's segment", got, http.StatusGone, "playback-ended", "play-again")
				wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
				if on := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND version_id = $2::uuid`, playing.ID, larger); on != 1 {
					t.Error("the playback left the version that holds the pick")
				}
				return
			}
			got := deploy.segment(playing, "p/init.mp4")
			wantRefused(t, "the first version's segment", got, http.StatusConflict, "stream-moved", "reload-playlist")
			if got := deploy.segment(playing, "p1/init.mp4"); got.status != http.StatusOK {
				t.Fatalf("a segment of the other version: %d %s", got.status, got.body)
			}
			if delivery, _ := fetchDeliveryJSON(t, deploy, playing.ID); delivery.VersionID != smaller {
				t.Errorf("moved to version %s, want %s", delivery.VersionID, smaller)
			}
		})
	}
}

// An app may send a device.hls field this server does not know, such as one
// from a later release or one the server has since dropped; Play ignores it.
func TestPlayIgnoresAnUnknownFieldInDeviceHLS(t *testing.T) {
	deploy := started(t, map[string][]byte{"Extra Tide (2020).mkv": surround(t, ".mkv", "navy", 4)})

	device := mp4Browser()
	device["hls"] = map[string]any{"streamMove": true, "notAKnownField": map[string]any{"any": []int{1}}}
	deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Extra Tide"), "device": device})
}

// Second distinct starvation incident within the 40 s healthy reset window
// escalates a playback cleanly to p1 with 409 stream-moved /
// reload-playlist, returns 409 on retired stream playlist/init/segment, serves
// segments requested before and after the last reported position on p1, resets
// incident_count after 40 s healthy playback, and retains failed_configs.
func TestRepeatedStarvationEscalatesCleanlyWithoutSplicingOrOscillation(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Starved Tide (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 40}),
	}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  time.Second,
		queueTimeout: 200 * time.Millisecond,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	device := hlsStreamMoveDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	titleID := deploy.filmID("Starved Tide")
	versionID := deploy.onlyVersion(titleID).ID
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first segment: %d %s", got.status, got.body)
	}
	if got := deploy.report(deploy.credential, playing.ID, 20_000); got.status != http.StatusNoContent {
		t.Fatalf("report at 20s: %d %s", got.status, got.body)
	}
	if got := deploy.report(deploy.credential, playing.ID, 20_000).header.Get("Jellyscale-Delivery-Revision"); got != "" {
		t.Fatalf("before escalation Jellyscale-Delivery-Revision = %q, want absent", got)
	}

	plan := readStoredPlan(t, pool, playing.ID)
	initialHash := storedPicture(plan).Hash
	prepSpec := seedReadySDRPreparedForVersion(t, pool, deploy, titleID, versionID, plan)

	// Saturate the worker so unmade segments hit ErrBusy (not ErrNoWorker).
	var workerID string
	if err := pool.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE roles = 'worker' LIMIT 1`).Scan(&workerID); err != nil {
		t.Fatal(err)
	}
	deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, state, worker, start_segment, next_segment, output_version, cost, memory, scratch, lease_expires_at, kind)
		VALUES ('blocker-spec', '{}'::jsonb, 'blocker', 'running', $1, 0, 0, $2, 100, 0, 0, now() + interval '10 minutes', 'muxed')`,
		workerID, spec.OutputVersion)

	last := names[len(names)-1]
	// Incident 1 waits without escalating.
	wantRefused(t, "incident 1 waits", fetch(t, deploy.base, playing.in(last), nil), http.StatusServiceUnavailable, "unavailable", "retry")
	if count := deploy.count(`SELECT incident_count FROM playbacks WHERE id = $1::uuid`, playing.ID); count != 1 {
		t.Fatalf("after incident 1 incident_count=%d, want 1", count)
	}
	// Retry inside open incident 1 must NOT increment incident_count or escalate.
	wantRefused(t, "retry inside incident 1", fetch(t, deploy.base, playing.in(last), nil), http.StatusServiceUnavailable, "unavailable", "retry")
	if count := deploy.count(`SELECT incident_count FROM playbacks WHERE id = $1::uuid`, playing.ID); count != 1 {
		t.Fatalf("after retry inside incident 1 incident_count=%d, want 1", count)
	}
	if rev := deploy.count(`SELECT delivery_revision FROM playbacks WHERE id = $1::uuid`, playing.ID); rev != 0 {
		t.Fatalf("incident 1 escalated prematurely (delivery_revision=%d)", rev)
	}

	// Move incident 1 past the open window (within 40 s reset window) -> incident 2 escalates with 409 stream-moved.
	deploy.sql(`UPDATE playbacks SET incident_at = clock_timestamp() - interval '25 seconds' WHERE id = $1::uuid`, playing.ID)
	wantRefused(t, "incident 2 moves stream", fetch(t, deploy.base, playing.in(last), nil), http.StatusConflict, "stream-moved", "reload-playlist")

	var activeStream, fallbackReason string
	var deliveryRev, incCount int
	var failedConfigs []string
	var startMs int64
	if err := pool.QueryRow(context.Background(),
		`SELECT plan->>'activeStream', delivery_revision, incident_count, COALESCE(fallback_reason, ''), failed_configs, (plan->>'startMs')::bigint
		FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, playing.ID).
		Scan(&activeStream, &deliveryRev, &incCount, &fallbackReason, &failedConfigs, &startMs); err != nil {
		t.Fatalf("reading escalated playback row: %v", err)
	}
	if activeStream != "p1" || deliveryRev != 1 || incCount != 0 || fallbackReason != "starvation-escalated" || startMs != 20_000 {
		t.Fatalf("escalated row: active=%q rev=%d count=%d reason=%q startMs=%d, want p1 1 0 starvation-escalated 20000",
			activeStream, deliveryRev, incCount, fallbackReason, startMs)
	}
	if len(failedConfigs) == 0 || failedConfigs[0] != "hls:"+initialHash {
		t.Fatalf("failed_configs = %v, want [%s]", failedConfigs, "hls:"+initialHash)
	}

	// Retired stream p returns 409 stream-moved / reload-playlist for index.m3u8, init.mp4, and unstored segment.
	jobsBefore := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, initialHash)
	wantRefused(t, "retired v playlist", fetch(t, deploy.base, streamURL(playing, "v", "index.m3u8"), nil), http.StatusConflict, "stream-moved", "reload-playlist")
	wantRefused(t, "retired v init", fetch(t, deploy.base, streamURL(playing, "v", "init.mp4"), nil), http.StatusConflict, "stream-moved", "reload-playlist")
	wantRefused(t, "retired v unstored segment", fetch(t, deploy.base, streamURL(playing, "v", last), nil), http.StatusConflict, "stream-moved", "reload-playlist")
	if got := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, initialHash); got != jobsBefore {
		t.Fatalf("retired stream queued %d new jobs, want 0", got-jobsBefore)
	}

	// Unknown stream name still returns 404 not-offered.
	wantRefused(t, "unknown stream playlist", fetch(t, deploy.base, streamURL(playing, "unknown", "index.m3u8"), nil), http.StatusNotFound, "not-offered", "ask-operator")

	// main.m3u8 switches cleanly to p1/index.m3u8 starting at viewer position (20 s).
	playlist := fetch(t, deploy.base, playing.Link, nil)
	if playlist.status != http.StatusOK || !strings.Contains(string(playlist.body), "p1/index.m3u8") || !strings.Contains(string(playlist.body), "TIME-OFFSET=20.000") {
		t.Fatalf("escalated main.m3u8: %d %s", playlist.status, playlist.body)
	}

	// Clear blocker so p1 can encode and serve segments requested slightly BEFORE (seg 3 = 12s) and AFTER (seg 6 = 24s) last reported 20s.
	deploy.sql(`DELETE FROM transcode_jobs WHERE spec_hash = 'blocker-spec'`)
	deploy.sql(`UPDATE prepared_renditions SET ready_at = NULL, evicted_at = NULL WHERE spec_hash = $1`, prepSpec.Hash())
	if got := fetch(t, deploy.base, streamURL(playing, "p1", "index.m3u8"), nil); got.status != http.StatusOK {
		t.Fatalf("p1/index.m3u8: %d %s", got.status, got.body)
	}
	for _, seg := range []string{"3.mp4", "6.mp4"} {
		deadline := time.Now().Add(hangBound)
		var got answer
		for {
			got = fetch(t, deploy.base, streamURL(playing, "p1", seg), nil)
			if got.status != http.StatusServiceUnavailable || time.Now().After(deadline) {
				break
			}
		}
		if got.status != http.StatusOK {
			t.Fatalf("p1/%s (flexible resume around 20s): %d %s", seg, got.status, got.body)
		}
	}

	// reportPlayback emits Jellyscale-Delivery-Revision: 1 and getPlaybackDelivery reports the SDR rendition.
	rep := deploy.report(deploy.credential, playing.ID, 20_000)
	if rep.status != http.StatusNoContent || rep.header.Get("Jellyscale-Delivery-Revision") != "1" {
		t.Fatalf("report after escalation: %d rev=%q", rep.status, rep.header.Get("Jellyscale-Delivery-Revision"))
	}
	deliv := deploy.send(http.MethodGet, "/api/v1/playbacks/"+playing.ID+"/delivery", deploy.credential, nil)
	if deliv.status != http.StatusOK {
		t.Fatalf("GET delivery: %d %s", deliv.status, deliv.body)
	}
	var body playbacks.PlaybackDelivery
	if err := json.Unmarshal([]byte(deliv.body), &body); err != nil {
		t.Fatal(err)
	}
	if body.Revision != 1 || body.How.Picture.Codec != "h264" || body.How.Picture.Shown != "sdr" {
		t.Fatalf("delivery body = %+v, want rev 1 h264 sdr", body)
	}

	// After a 40 s healthy window, incident_count resets to 0 while failed_configs retains the failed config.
	deploy.sql(`UPDATE playbacks SET paused = false, reported_at = clock_timestamp() - interval '10 seconds', reported_position_ms = 60000,
		incident_used_ms = 7000, incident_count = 1, incident_at = clock_timestamp() - interval '42 seconds',
		healthy_since = clock_timestamp() - interval '41 seconds', healthy_from_ms = 29000
		WHERE id = $1::uuid`, playing.ID)
	if got := deploy.report(deploy.credential, playing.ID, 70_000); got.status != http.StatusNoContent {
		t.Fatalf("healthy reset report: %d %s", got.status, got.body)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT incident_count, failed_configs FROM playbacks WHERE id = $1::uuid`, playing.ID).
		Scan(&incCount, &failedConfigs); err != nil {
		t.Fatal(err)
	}
	if incCount != 0 {
		t.Fatalf("after 40s healthy reset incident_count=%d, want 0", incCount)
	}
	if len(failedConfigs) == 0 || failedConfigs[0] != "hls:"+initialHash {
		t.Fatalf("after 40s healthy reset failed_configs=%v, want retained %s", failedConfigs, "hls:"+initialHash)
	}
}

// Chained in-session stream moves (p -> p1 -> p2) return 409 stream-moved /
// reload-playlist for EVERY retired stream's playlist, init, and segment.
func TestSecondStreamMoveP1ToP2Returns409OnBothRetiredStreams(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Double Move (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 20}),
	}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  time.Second,
		queueTimeout: 200 * time.Millisecond,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	device := hlsStreamMoveDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	titleID := deploy.filmID("Double Move")
	versionID := deploy.onlyVersion(titleID).ID
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first segment: %d %s", got.status, got.body)
	}

	plan := readStoredPlan(t, pool, playing.ID)
	prepSpec := seedReadySDRPreparedForVersion(t, pool, deploy, titleID, versionID, plan)

	// Move 1: p (HEVC HDR live) -> p1 (H.264 SDR prepared) on lost compatible worker.
	deploy.worker.Terminate()
	deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
	deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
		VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, storedPicture(plan).Hash)
	wantRefused(t, "move 1 v -> p1", fetch(t, deploy.base, streamURL(playing, "v", names[1]), nil), http.StatusConflict, "stream-moved", "reload-playlist")

	// Move 2: p1 (H.264 SDR prepared) -> p2 (H.264 SDR live) after evicting prepared and restoring a real worker.
	deploy.sql(`DELETE FROM transcode_nodes WHERE id = 'other-ver-worker'`)
	deploy.anotherWorker(workerOptions{cores: 16, maxProcs: 16})
	deploy.sql(`UPDATE prepared_renditions SET ready_at = NULL, evicted_at = now() WHERE spec_hash = $1`, prepSpec.Hash())
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,p1,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, prepSpec.Hash())
	wantRefused(t, "move 2 p1 -> p2", fetch(t, deploy.base, streamURL(playing, "p1", names[1]), nil), http.StatusConflict, "stream-moved", "reload-playlist")

	for _, retired := range []string{"v", "p1"} {
		for _, target := range []string{"index.m3u8", "init.mp4", names[1]} {
			wantRefused(t, "retired "+retired+"/"+target, fetch(t, deploy.base, streamURL(playing, retired, target), nil), http.StatusConflict, "stream-moved", "reload-playlist")
		}
	}
	playlist := fetch(t, deploy.base, playing.Link, nil)
	if playlist.status != http.StatusOK || !strings.Contains(string(playlist.body), "p2/index.m3u8") {
		t.Fatalf("main.m3u8 after second move: %d %s", playlist.status, playlist.body)
	}
	if rev := deploy.count(`SELECT delivery_revision FROM playbacks WHERE id = $1::uuid`, playing.ID); rev != 2 {
		t.Fatalf("delivery_revision after two moves = %d, want 2", rev)
	}
}

// A playback that loses its last compatible
// worker (ErrOtherVersion) immediately escalates to an existing ready prepared
// rendition with 409 stream-moved / reload-playlist without splicing encoders.
func TestLostLastCompatibleWorkerEscalatesToReadyPreparedWithoutSplicing(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Worker Lost (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  time.Second,
		queueTimeout: 200 * time.Millisecond,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	device := hlsStreamMoveDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	titleID := deploy.filmID("Worker Lost")
	versionID := deploy.onlyVersion(titleID).ID
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first segment: %d %s", got.status, got.body)
	}
	if got := deploy.report(deploy.credential, playing.ID, 3_000); got.status != http.StatusNoContent {
		t.Fatalf("report: %d %s", got.status, got.body)
	}

	plan := readStoredPlan(t, pool, playing.ID)
	initialHash := storedPicture(plan).Hash
	seedReadySDRPreparedForVersion(t, pool, deploy, titleID, versionID, plan)

	deploy.worker.Terminate()
	deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
	deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
		VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, initialHash)

	wantRefused(t, "lost compatible worker moves stream", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusConflict, "stream-moved", "reload-playlist")

	var activeStream, fallbackReason string
	var deliveryRev int
	var startMs int64
	if err := pool.QueryRow(context.Background(),
		`SELECT plan->>'activeStream', delivery_revision, COALESCE(fallback_reason, ''), (plan->>'startMs')::bigint
		FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, playing.ID).
		Scan(&activeStream, &deliveryRev, &fallbackReason, &startMs); err != nil {
		t.Fatalf("reading escalated playback row: %v", err)
	}
	if activeStream != "p1" || deliveryRev != 1 || fallbackReason != "worker-lost-escalated" || startMs != 3_000 {
		t.Fatalf("escalated row: activeStream=%q rev=%d reason=%q startMs=%d, want p1 1 worker-lost-escalated 3000",
			activeStream, deliveryRev, fallbackReason, startMs)
	}
}

// Explicit renditionId lock never downgrades when its last compatible worker is
// lost, though an HLS playback may otherwise be moved.
func TestExplicitRenditionLockNeverDowngradesOnLostWorker(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Locked Tide (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  time.Second,
		queueTimeout: 200 * time.Millisecond,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	device := hlsStreamMoveDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	titleID := deploy.filmID("Locked Tide")
	versionID := deploy.onlyVersion(titleID).ID
	playing := deploy.playedConverted(map[string]any{
		"titleId":     titleID,
		"renditionId": "re-encoded-hevc-hdr10-640x360",
		"device":      device,
	})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first segment: %d %s", got.status, got.body)
	}

	plan := readStoredPlan(t, pool, playing.ID)
	seedReadySDRPreparedForVersion(t, pool, deploy, titleID, versionID, plan)

	deploy.worker.Terminate()
	deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
	deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
		VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, storedPicture(plan).Hash)

	wantRefused(t, "locked rendition fails cleanly", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "report says conversion-stopped", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
	servertest.WaitUntil(t, "locked-rendition failure trace recorded", func() bool {
		return deploy.count(`SELECT count(*) FROM playback_failures WHERE kind = 'ended' AND reason = 'conversion-stopped' AND cause = 'the explicitly chosen rendition could not be sustained and automatic downgrades are locked'`) == 1
	})
}

// A slow storage-bound picture copy never escalates into a live re-encode even
// after repeated starvation incidents on an unlocked playback.
func TestStorageBoundCopyNeverEscalatesIntoLiveReencode(t *testing.T) {
	var failing atomic.Bool
	deploy := started(t, map[string][]byte{
		"Slow Store (2004).mkv": surround(t, ".mkv", "maroon", 150),
	}, withMadeS3Handler(t, func(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy) {
		if failing.Load() {
			http.Error(w, "made location refuses", http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	}), withOptions(rigOptions{segmentHold: time.Second, recovery: 5 * time.Second}))

	device := mp4Browser()
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Slow Store"), "device": device})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first copy segment: %d %s", got.status, got.body)
	}
	if reenc := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE COALESCE((spec->>'Copy')::boolean, false) = false`); reenc != 0 {
		t.Fatalf("expected initial playback to be a picture copy, got %d re-encode jobs", reenc)
	}
	failing.Store(true)

	deploy.sql(`UPDATE playbacks SET incident_used_ms = 1000, incident_count = 1, incident_at = clock_timestamp() - interval '25 seconds' WHERE id = $1::uuid`, playing.ID)
	wantRefused(t, "store-failing copy does not escalate to live re-encode", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusServiceUnavailable, "unavailable", "retry")

	if rev := deploy.count(`SELECT delivery_revision FROM playbacks WHERE id = $1::uuid`, playing.ID); rev != 0 {
		t.Fatalf("storage-bound copy escalated (delivery_revision=%d), want 0", rev)
	}
	if reenc := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE COALESCE((spec->>'Copy')::boolean, false) = false`); reenc != 0 {
		t.Fatalf("storage-bound copy started %d live re-encode jobs, want 0", reenc)
	}
}

// Explicit version lock prevents crossing to another version even when another
// version has a ready prepared rendition.
func TestExplicitVersionLockAndTracksPreservedThroughEscalation(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Versioned Tide (2020)/Versioned Tide (2020) - 1080p.mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
		"Versioned Tide (2020)/Versioned Tide (2020) - 720p.mp4":  hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 8}),
	}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  time.Second,
		queueTimeout: 200 * time.Millisecond,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	titleID := deploy.filmID("Versioned Tide")
	versions := deploy.versions(titleID)
	if len(versions) != 2 {
		t.Fatalf("got %d versions, want 2", len(versions))
	}
	lockedVersion, otherVersion := versions[0].ID, versions[1].ID
	device := hlsStreamMoveDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	var audioID string
	for _, tr := range versions[0].Tracks {
		if tr.Kind == "audio" {
			audioID = tr.ID
			break
		}
	}
	playing := deploy.playedConverted(map[string]any{
		"titleId":      titleID,
		"versionId":    lockedVersion,
		"audioTrackId": audioID,
		"maxBitrate":   5_000_000,
		"device":       device,
	})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first segment: %d %s", got.status, got.body)
	}

	plan := readStoredPlan(t, pool, playing.ID)
	if plan.Escalation == nil || plan.Escalation.VersionID != lockedVersion || plan.Escalation.MaxBitrate != 5_000_000 ||
		plan.Escalation.AudioTrackID == nil || *plan.Escalation.AudioTrackID != audioID {
		t.Fatalf("escalation locks not persisted on plan: %+v", plan.Escalation)
	}
	seedReadySDRPreparedForVersion(t, pool, deploy, titleID, otherVersion, plan)

	deploy.worker.Terminate()
	deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
	deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
		VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, storedPicture(plan).Hash)

	wantRefused(t, "version lock refuses cross-version escalation", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusGone, "playback-ended", "play-again")
	var finalVersion string
	if err := pool.QueryRow(context.Background(), `SELECT version_id::text FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&finalVersion); err != nil {
		t.Fatal(err)
	}
	if finalVersion != lockedVersion {
		t.Fatalf("playback crossed version: got %s, want locked %s", finalVersion, lockedVersion)
	}
}

func hdrWithEnglishSRT(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "hdr.mp4")
	srt := filepath.Join(dir, "eng.srt")
	out := filepath.Join(dir, "hdr_sub.mkv")
	if err := os.WriteFile(src, hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srt, []byte("1\n00:00:00,200 --> 00:00:02,000\nhello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("ffmpeg", "-v", "error", "-y", "-i", src, "-i", srt,
		"-map", "0", "-map", "1", "-c", "copy", "-c:s", "srt",
		"-metadata:s:s:0", "language=eng", out)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("muxing HDR with SRT: %v\n%s", err, msg)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// After moving off a live re-encode to a sustainable rendition, reports judge
// the new active stream and previous fall-behind anchors are cleared so a
// healthy playback at 1x returns 204s with no ends-soon warning or slow poison.
func TestMovedPlaybackIsJudgedOnActiveStreamAndResetsFallBehindAnchors(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Steady Stream (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  time.Second,
		queueTimeout: 200 * time.Millisecond,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	device := hlsStreamMoveDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	titleID := deploy.filmID("Steady Stream")
	versionID := deploy.onlyVersion(titleID).ID
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first segment on p: %d %s", got.status, got.body)
	}
	if got := deploy.report(deploy.credential, playing.ID, 1_000); got.status != http.StatusNoContent {
		t.Fatalf("initial report on p: %d %s", got.status, got.body)
	}
	deploy.sql(`UPDATE playbacks SET
			made_ms = 4000, made_at = now() - interval '30 seconds',
			recovery_ms = 4000, recovery_at = now() - interval '20 seconds',
			spent_ms = 4000, spent_at = now() - interval '10 seconds',
			behind_warned_at = now() - interval '10 seconds',
			behind_flagged_at = now() - interval '10 seconds'
		WHERE id = $1::uuid`, playing.ID)

	plan := readStoredPlan(t, pool, playing.ID)
	initialHash := storedPicture(plan).Hash
	seedReadySDRPreparedForVersion(t, pool, deploy, titleID, versionID, plan)

	deploy.worker.Terminate()
	deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
	deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
		VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, initialHash)

	wantRefused(t, "worker loss moves stream to p1", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusConflict, "stream-moved", "reload-playlist")

	var anchorsSet bool
	var active string
	if err := pool.QueryRow(context.Background(), `SELECT plan->>'activeStream',
			(made_ms IS NOT NULL OR made_at IS NOT NULL OR recovery_ms IS NOT NULL OR recovery_at IS NOT NULL OR
			 spent_ms IS NOT NULL OR spent_at IS NOT NULL OR behind_warned_at IS NOT NULL OR behind_flagged_at IS NOT NULL)
		FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&active, &anchorsSet); err != nil {
		t.Fatal(err)
	}
	if active != "p1" {
		t.Fatalf("activeStream = %q, want p1", active)
	}
	if anchorsSet {
		t.Fatal("fall-behind anchors were not cleared on stream move")
	}

	for _, pos := range []int64{11_000, 21_000, 31_000} {
		deploy.sql(`UPDATE playbacks SET reported_at = now() - interval '10 seconds' WHERE id = $1::uuid`, playing.ID)
		rep := deploy.report(deploy.credential, playing.ID, pos)
		if rep.status != http.StatusNoContent {
			t.Fatalf("report at %d ms returned %d %s, want 204", pos, rep.status, rep.body)
		}
		if endsSoon := rep.header.Get("Jellyscale-Ends-Soon"); endsSoon != "" {
			t.Fatalf("report at %d ms carried Jellyscale-Ends-Soon=%q, want empty", pos, endsSoon)
		}
	}
	if slow := deploy.count(`SELECT count(*) FROM spec_generations WHERE spec_hash = $1 AND slow_cause <> ''`, initialHash); slow != 0 {
		t.Fatalf("retired stream %s was marked slow (%d rows), want 0", initialHash, slow)
	}
}

// A segment request already in flight on p when p moves to p1 answers 409
// stream-moved (never 410 playback-ended) and does not charge p1's budget.
func TestInFlightSegmentRequestOnRetiredStreamReturns409(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Race Tide (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 12}),
	}, withOptions(rigOptions{
		workerCores:  16,
		maxProcs:     16,
		segmentHold:  10 * time.Second,
		queueTimeout: time.Minute,
		recovery:     2 * time.Minute,
	}))
	pool := openRigPool(t, deploy)
	deploy.sql("UPDATE readings SET keyframes = NULL")

	device := hlsStreamMoveDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	titleID := deploy.filmID("Race Tide")
	versionID := deploy.onlyVersion(titleID).ID
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
	names := deploy.segmentNames(playing)
	if len(names) < 3 {
		t.Fatalf("expected at least 3 segments, got %v", names)
	}
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first segment on p: %d %s", got.status, got.body)
	}

	plan := readStoredPlan(t, pool, playing.ID)
	initialHash := storedPicture(plan).Hash
	prepSpec := seedReadySDRPreparedForVersion(t, pool, deploy, titleID, versionID, plan)

	// Terminate the in-process worker so nothing encodes the next segment,
	// while keeping its node row registered so the request stays queued and
	// genuinely in flight instead of hitting ErrNoWorker and moving itself.
	deploy.sql(`CREATE TABLE saved_worker AS SELECT * FROM transcode_nodes WHERE roles = 'worker'`)
	deploy.worker.Terminate()
	deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
	deploy.sql(`UPDATE saved_worker SET seen_at = now()`)
	deploy.sql(`INSERT INTO transcode_nodes SELECT * FROM saved_worker`)
	deploy.sql(`DROP TABLE saved_worker`)
	deploy.sql(`UPDATE transcode_jobs SET state = 'queued' WHERE spec_hash = $1`, initialHash)

	targetName := names[len(names)-1]
	targetSeg := len(names) - 2
	inFlightDone := make(chan answer, 1)
	go func() {
		inFlightDone <- fetch(t, deploy.base, playing.in(targetName), nil)
	}()
	// Wait deterministically until this exact segment ask is watching the job.
	servertest.WaitUntil(t, "in-flight request waiting on retired stream job", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_viewers WHERE spec_hash = $1 AND play_session_id = $2 AND NOT stopped AND segment = $3`, initialHash, playing.ID, targetSeg) == 1
	})
	select {
	case early := <-inFlightDone:
		t.Fatalf("in-flight request resolved before stream move: %d %s", early.status, early.body)
	default:
	}

	// Move the playback to p1 and stop the retired spec while the request is in flight.
	movedPlan := plan
	movedPlan.ActiveStream = "p1"
	movedPlan.Revision = 10
	movedPlan.Streams["p1"] = playbacks.PlanStream{
		Spec:          prepSpec,
		Hash:          prepSpec.Hash(),
		OutputVersion: spec.OutputVersion,
		ReadingID:     versionID,
		LengthMs:      storedPicture(plan).LengthMs,
		Reencoded:     true,
		StreamStartMs: storedPicture(plan).StreamStartMs,
	}
	rawMoved, err := json.Marshal(movedPlan)
	if err != nil {
		t.Fatal(err)
	}
	deploy.sql(`UPDATE playbacks SET plan = $2::jsonb, delivery_revision = 1, incident_used_ms = NULL, incident_at = NULL, incident_count = 0 WHERE id = $1::uuid`,
		playing.ID, rawMoved)
	jobs := &transcode.Jobs{Pool: pool, SegmentsURI: "s3://bucket"}
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.StopSpecTx(context.Background(), tx, playing.ID, initialHash); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	got := <-inFlightDone
	wantRefused(t, "in-flight request on retired stream answers 409", got, http.StatusConflict, "stream-moved", "reload-playlist")
	var charged bool
	if err := pool.QueryRow(context.Background(), `SELECT ended_at IS NOT NULL OR incident_count <> 0 OR incident_used_ms IS NOT NULL FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if charged {
		t.Fatal("retired in-flight request ended playback or charged active stream p1")
	}
}

// Cached WebVTT subtitles (both preferred-language and explicit track picks)
// survive an in-session stream move when the last compatible worker is lost.
func TestCachedSubtitlesSurviveStreamMoveOnWorkerLoss(t *testing.T) {
	film := hdrWithEnglishSRT(t)
	cases := []struct {
		name               string
		explicit           bool
		stripStoredSubCaps bool
	}{
		{name: "preferred language subtitle", explicit: false},
		{name: "explicit subtitle track pick", explicit: true},
		{name: "pre-upgrade stored plan without device.subtitles keeps WebVTT on move", explicit: true, stripStoredSubCaps: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deploy := started(t, map[string][]byte{
				"Subtitled Tide (2020).mkv": film,
			}, withOptions(rigOptions{
				workerCores:  16,
				maxProcs:     16,
				segmentHold:  time.Second,
				queueTimeout: 200 * time.Millisecond,
				recovery:     2 * time.Minute,
			}))
			pool := openRigPool(t, deploy)
			deploy.sql("UPDATE readings SET keyframes = NULL")

			titleID := deploy.filmID("Subtitled Tide")
			version := deploy.onlyVersion(titleID)
			var subID string
			for _, tr := range version.Tracks {
				if tr.Kind == "subtitle" {
					subID = tr.ID
					break
				}
			}
			if subID == "" {
				t.Fatal("expected embedded subtitle track")
			}

			device := hlsStreamMoveDevice(
				capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
				capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
			)
			req := map[string]any{"titleId": titleID, "device": device}
			if tc.explicit {
				req["subtitleTrackId"] = subID
			} else {
				req["preferredSubtitleLanguage"] = "eng"
			}
			var startedResp struct {
				converted
				Subtitles []answeredTrack
			}
			deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &startedResp)
			var subLink string
			for _, s := range startedResp.Subtitles {
				if s.TrackID == subID && s.Link != "" {
					subLink = s.Link
					break
				}
			}
			if subLink == "" {
				t.Fatalf("expected WebVTT subtitle link for %s, got %+v", subID, startedResp.Subtitles)
			}
			playing := startedResp.converted
			names := deploy.segmentNames(playing)
			if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
				t.Fatalf("first segment: %d %s", got.status, got.body)
			}
			// Fetch WebVTT so it is cached in object storage before worker loss.
			if got := fetch(t, deploy.base, subLink, nil); got.status != http.StatusOK {
				t.Fatalf("subtitle before move: %d %s", got.status, got.body)
			}

			plan := readStoredPlan(t, pool, playing.ID)
			if plan.WebVTT == nil {
				t.Fatal("expected plan.WebVTT to be set before move")
			}
			if tc.stripStoredSubCaps {
				// Simulate a playback started before device.subtitles became explicit.
				deploy.sql(`UPDATE playbacks SET plan = plan #- '{escalation,device,subtitles}' WHERE id = $1::uuid`, playing.ID)
			}
			initialHash := storedPicture(plan).Hash
			seedReadySDRPreparedForVersion(t, pool, deploy, titleID, version.ID, plan)

			deploy.worker.Terminate()
			deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
			deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
				VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
			deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
				playing.ID, spec.OutputVersion+50)
			deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, initialHash)

			wantRefused(t, "cached subtitle survives worker loss move", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusConflict, "stream-moved", "reload-playlist")

			after := readStoredPlan(t, pool, playing.ID)
			if after.ActiveStream != "p1" {
				t.Fatalf("activeStream = %q, want p1", after.ActiveStream)
			}
			if after.WebVTT == nil || *after.WebVTT != *plan.WebVTT {
				t.Fatalf("plan.WebVTT changed from %v to %v", *plan.WebVTT, after.WebVTT)
			}
			if got := fetch(t, deploy.base, subLink, nil); got.status != http.StatusOK {
				t.Fatalf("cached subtitle after move: %d %s, want 200", got.status, got.body)
			}
		})
	}
}

func hdrWithEnglishSRTScaled(t *testing.T, seconds, width, height int) []byte {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "hdr.mp4")
	srt := filepath.Join(dir, "eng.srt")
	out := filepath.Join(dir, "hdr_sub.mkv")
	if err := os.WriteFile(src, hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: seconds}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srt, []byte("1\n00:00:00,200 --> 00:00:02,000\nhello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-nostdin", "-v", "error", "-y", "-i", src, "-i", srt, "-map", "0:v:0", "-map", "0:a:0", "-map", "1:s:0"}
	if width > 0 && height > 0 {
		args = append(args,
			"-vf", "scale="+intStr(width)+":"+intStr(height),
			"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le",
			"-x265-params", "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:hdr10-opt=1",
			"-c:a", "copy",
		)
	} else {
		args = append(args, "-c:v", "copy", "-c:a", "copy")
	}
	args = append(args, "-c:s", "srt", "-metadata:s:s:0", "language=eng", out)
	cmd := exec.Command("ffmpeg", args...)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("muxing scaled HDR with SRT: %v\n%s", err, msg)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func hdrWithEnglishPGS(t *testing.T, seconds int) []byte {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "hdr.mp4")
	if err := os.WriteFile(src, hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: seconds}), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := bitmapFilm(".mkv", testenv.PGS(1280, 720, bitmapCue),
		[]string{"-i", src},
		"-map", "0:v:0", "-map", "0:a:0", "-map", "1:s:0",
		"-c:v", "copy", "-c:a", "copy", "-c:s", "copy",
		"-metadata:s:s:0", "language=eng")
	if err != nil {
		t.Fatalf("muxing HDR with PGS: %v", err)
	}
	return raw
}

func fetchDeliveryJSON(t *testing.T, deploy *rig, playbackID string) (playbacks.PlaybackDelivery, map[string]any) {
	t.Helper()
	res := deploy.send(http.MethodGet, "/api/v1/playbacks/"+playbackID+"/delivery", deploy.credential, nil)
	if res.status != http.StatusOK {
		t.Fatalf("GET delivery: %d %s", res.status, res.body)
	}
	var body playbacks.PlaybackDelivery
	if err := json.Unmarshal([]byte(res.body), &body); err != nil {
		t.Fatalf("decode PlaybackDelivery: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(res.body), &raw); err != nil {
		t.Fatalf("decode raw PlaybackDelivery: %v", err)
	}
	return body, raw
}

func TestPlaybackDeliverySelectedSubtitleAcrossStreamMoves(t *testing.T) {
	// A kept subtitle, which no request names, is matched again in the version
	// moved to, as a wished language is.
	crossVersion := func(t *testing.T, kept bool) {
		large := hdrWithEnglishSRTScaled(t, 20, 1920, 1080)
		small := hdrWithEnglishSRTScaled(t, 20, 1280, 720)
		deploy := started(t, map[string][]byte{
			"Lantern Drift (2020)/Lantern Drift (2020) - 1080p.mkv": large,
			"Lantern Drift (2020)/Lantern Drift (2020) - 720p.mkv":  small,
		}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		titleID := deploy.filmID("Lantern Drift")
		versions := deploy.versions(titleID)
		if len(versions) != 2 {
			t.Fatalf("got %d versions, want 2", len(versions))
		}
		var verA, verB, subA, subB string
		for _, v := range versions {
			var sub string
			for _, tr := range v.Tracks {
				if tr.Kind == "subtitle" {
					sub = tr.ID
					break
				}
			}
			if sub == "" {
				t.Fatalf("version %s missing subtitle track", v.ID)
			}
			if v.Picture.Height == 1080 {
				verA, subA = v.ID, sub
			} else {
				verB, subB = v.ID, sub
			}
		}
		if verA == "" || verB == "" || subA == subB {
			t.Fatalf("expected two distinct versions and subtitle ids: verA=%s subA=%s verB=%s subB=%s", verA, subA, verB, subB)
		}

		device := hlsStreamMoveDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		play := map[string]any{"titleId": titleID, "device": device, "preferredSubtitleLanguage": "eng"}
		if kept {
			deploy.keeps(titleID, map[string]any{"subtitleTrackId": subA})
			delete(play, "preferredSubtitleLanguage")
		}
		var startedResp struct {
			converted
			VersionID               string `json:"versionId"`
			SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
		}
		deploy.decode(deploy.play(deploy.credential, play), http.StatusCreated, &startedResp)
		if startedResp.VersionID != verA || startedResp.SelectedSubtitleTrackID != subA {
			t.Fatalf("Play started on version=%s sub=%s, want verA=%s subA=%s",
				startedResp.VersionID, startedResp.SelectedSubtitleTrackID, verA, subA)
		}
		playing := startedResp.converted
		names := deploy.segmentNames(playing)
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("first segment: %d %s", got.status, got.body)
		}

		before, _ := fetchDeliveryJSON(t, deploy, playing.ID)
		if before.VersionID != verA || before.SelectedSubtitleTrackID == nil || *before.SelectedSubtitleTrackID != subA {
			t.Fatalf("delivery before move = {version:%s sub:%v}, want verA=%s subA=%s",
				before.VersionID, before.SelectedSubtitleTrackID, verA, subA)
		}

		// Seed a ready SDR prepared rendition on verB and saturate the worker so
		// verA's unmade segment starves twice and moves cleanly to verB while
		// the worker remains alive for verB's WebVTT subtitle.
		plan := readStoredPlan(t, pool, playing.ID)
		seedReadySDRPreparedForVersion(t, pool, deploy, titleID, verB, plan)
		var workerID string
		if err := pool.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE roles = 'worker' LIMIT 1`).Scan(&workerID); err != nil {
			t.Fatal(err)
		}
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, state, worker, start_segment, next_segment, output_version, cost, memory, scratch, lease_expires_at, kind)
			VALUES ('blocker-spec', '{}'::jsonb, 'blocker', 'running', $1, 0, 0, $2, 100, 0, 0, now() + interval '10 minutes', 'muxed')`,
			workerID, spec.OutputVersion)

		last := names[len(names)-1]
		wantRefused(t, "incident 1 waits", fetch(t, deploy.base, playing.in(last), nil), http.StatusServiceUnavailable, "unavailable", "retry")
		deploy.sql(`UPDATE playbacks SET incident_at = clock_timestamp() - interval '25 seconds' WHERE id = $1::uuid`, playing.ID)
		wantRefused(t, "incident 2 moves to verB", fetch(t, deploy.base, playing.in(last), nil), http.StatusConflict, "stream-moved", "reload-playlist")

		after, _ := fetchDeliveryJSON(t, deploy, playing.ID)
		if after.Revision != 1 || after.VersionID != verB {
			t.Fatalf("delivery after move = {rev:%d version:%s}, want rev=1 verB=%s", after.Revision, after.VersionID, verB)
		}
		if after.SelectedSubtitleTrackID == nil || *after.SelectedSubtitleTrackID != subB {
			t.Fatalf("delivery after move selectedSubtitleTrackId = %v, want verB's subB=%q", after.SelectedSubtitleTrackID, subB)
		}

		// Clear blocker and verify the returned subtitle id can be passed directly to the next Play.
		deploy.sql(`DELETE FROM transcode_jobs WHERE spec_hash = 'blocker-spec'`)
		var nextPlay struct {
			VersionID               string `json:"versionId"`
			SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":         titleID,
			"subtitleTrackId": *after.SelectedSubtitleTrackID,
			"device":          device,
		}), http.StatusCreated, &nextPlay)
		if nextPlay.VersionID != verB || nextPlay.SelectedSubtitleTrackID != subB {
			t.Fatalf("next Play with returned subId = {version:%s sub:%s}, want verB=%s subB=%s",
				nextPlay.VersionID, nextPlay.SelectedSubtitleTrackID, verB, subB)
		}
	}
	t.Run("cross-version embedded text subtitle updates and plays on next Play", func(t *testing.T) { crossVersion(t, false) })
	t.Run("a kept subtitle is matched again in the version moved to", func(t *testing.T) { crossVersion(t, true) })

	t.Run("no subtitle returns null before and after cross-version move", func(t *testing.T) {
		large := hdrWithEnglishSRTScaled(t, 20, 1920, 1080)
		small := hdrWithEnglishSRTScaled(t, 20, 1280, 720)
		deploy := started(t, map[string][]byte{
			"Quiet Drift (2020)/Quiet Drift (2020) - 1080p.mkv": large,
			"Quiet Drift (2020)/Quiet Drift (2020) - 720p.mkv":  small,
		}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		titleID := deploy.filmID("Quiet Drift")
		versions := deploy.versions(titleID)
		var verA, verB string
		for _, v := range versions {
			if v.Picture.Height == 1080 {
				verA = v.ID
			} else {
				verB = v.ID
			}
		}
		device := hlsStreamMoveDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
		names := deploy.segmentNames(playing)
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("first segment: %d %s", got.status, got.body)
		}

		before, beforeRaw := fetchDeliveryJSON(t, deploy, playing.ID)
		if val, exists := beforeRaw["selectedSubtitleTrackId"]; !exists || val != nil || before.VersionID != verA {
			t.Fatalf("before move = {version:%s sub:%#v exists:%v}, want verA=%s present null",
				before.VersionID, val, exists, verA)
		}

		plan := readStoredPlan(t, pool, playing.ID)
		seedReadySDRPreparedForVersion(t, pool, deploy, titleID, verB, plan)
		var workerID string
		if err := pool.QueryRow(context.Background(), `SELECT id FROM transcode_nodes WHERE roles = 'worker' LIMIT 1`).Scan(&workerID); err != nil {
			t.Fatal(err)
		}
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, state, worker, start_segment, next_segment, output_version, cost, memory, scratch, lease_expires_at, kind)
			VALUES ('blocker-spec', '{}'::jsonb, 'blocker', 'running', $1, 0, 0, $2, 100, 0, 0, now() + interval '10 minutes', 'muxed')`,
			workerID, spec.OutputVersion)

		last := names[len(names)-1]
		wantRefused(t, "incident 1 waits", fetch(t, deploy.base, playing.in(last), nil), http.StatusServiceUnavailable, "unavailable", "retry")
		deploy.sql(`UPDATE playbacks SET incident_at = clock_timestamp() - interval '25 seconds' WHERE id = $1::uuid`, playing.ID)
		wantRefused(t, "incident 2 moves to verB", fetch(t, deploy.base, playing.in(last), nil), http.StatusConflict, "stream-moved", "reload-playlist")

		after, afterRaw := fetchDeliveryJSON(t, deploy, playing.ID)
		if val, exists := afterRaw["selectedSubtitleTrackId"]; !exists || val != nil || after.VersionID != verB || after.Revision != 1 {
			t.Fatalf("after move = {rev:%d version:%s sub:%#v exists:%v}, want rev=1 verB=%s present null",
				after.Revision, after.VersionID, val, exists, verB)
		}
	})

	t.Run("sidecar text subtitle persists across move and plays on next Play", func(t *testing.T) {
		film := hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4})
		deploy := started(t, map[string][]byte{
			"Harbor Signal (2020).mkv":    film,
			"Harbor Signal (2020).en.srt": []byte("1\n00:00:00,200 --> 00:00:02,000\nsidecar cue\n"),
		}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		titleID := deploy.filmID("Harbor Signal")
		version := deploy.onlyVersion(titleID)
		sidecarID := deploy.subtitleFileIn(titleID, "eng")
		device := hlsStreamMoveDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		var startedResp struct {
			converted
			Subtitles []answeredTrack
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":         titleID,
			"subtitleTrackId": sidecarID,
			"device":          device,
		}), http.StatusCreated, &startedResp)
		var subLink string
		for _, s := range startedResp.Subtitles {
			if s.TrackID == sidecarID && s.Link != "" {
				subLink = s.Link
				break
			}
		}
		if subLink == "" {
			t.Fatalf("expected sidecar WebVTT link for %s, got %+v", sidecarID, startedResp.Subtitles)
		}
		playing := startedResp.converted
		names := deploy.segmentNames(playing)
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("first segment: %d %s", got.status, got.body)
		}
		if got := fetch(t, deploy.base, subLink, nil); got.status != http.StatusOK {
			t.Fatalf("sidecar subtitle before move: %d %s", got.status, got.body)
		}

		before, _ := fetchDeliveryJSON(t, deploy, playing.ID)
		if before.SelectedSubtitleTrackID == nil || *before.SelectedSubtitleTrackID != sidecarID {
			t.Fatalf("delivery before move = %v, want %q", before.SelectedSubtitleTrackID, sidecarID)
		}

		plan := readStoredPlan(t, pool, playing.ID)
		seedReadySDRPreparedForVersion(t, pool, deploy, titleID, version.ID, plan)
		deploy.worker.Terminate()
		deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
		deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
			VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
			playing.ID, spec.OutputVersion+50)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, storedPicture(plan).Hash)

		wantRefused(t, "sidecar subtitle survives worker loss move", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusConflict, "stream-moved", "reload-playlist")

		after, _ := fetchDeliveryJSON(t, deploy, playing.ID)
		if after.Revision != 1 || after.SelectedSubtitleTrackID == nil || *after.SelectedSubtitleTrackID != sidecarID {
			t.Fatalf("delivery after move = {rev:%d sub:%v}, want rev=1 sub=%q", after.Revision, after.SelectedSubtitleTrackID, sidecarID)
		}
		var nextPlay struct {
			SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":         titleID,
			"subtitleTrackId": *after.SelectedSubtitleTrackID,
			"device":          device,
		}), http.StatusCreated, &nextPlay)
		if nextPlay.SelectedSubtitleTrackID != sidecarID {
			t.Fatalf("next Play selectedSubtitleTrackId = %q, want %q", nextPlay.SelectedSubtitleTrackID, sidecarID)
		}
	})

	t.Run("embedded picture subtitle persists across move and plays on next Play", func(t *testing.T) {
		film := hdrWithEnglishPGS(t, 4)
		deploy := started(t, map[string][]byte{
			"Amber Fog (2020).mkv": film,
		}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		titleID := deploy.filmID("Amber Fog")
		version := deploy.onlyVersion(titleID)
		var pgsID string
		for _, tr := range version.Tracks {
			if tr.Kind == "subtitle" {
				pgsID = tr.ID
				break
			}
		}
		if pgsID == "" {
			t.Fatal("expected embedded PGS subtitle track")
		}
		device := hlsStreamMoveDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		device["subtitles"] = map[string]any{"externalBitmap": []string{"bitmap-cues-png"}}

		playing := deploy.playedConverted(map[string]any{
			"titleId":         titleID,
			"subtitleTrackId": pgsID,
			"device":          device,
		})
		names := deploy.segmentNames(playing)
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("first segment: %d %s", got.status, got.body)
		}

		before, _ := fetchDeliveryJSON(t, deploy, playing.ID)
		if before.SelectedSubtitleTrackID == nil || *before.SelectedSubtitleTrackID != pgsID {
			t.Fatalf("delivery before move = %v, want %q", before.SelectedSubtitleTrackID, pgsID)
		}

		plan := readStoredPlan(t, pool, playing.ID)
		seedReadySDRPreparedForVersion(t, pool, deploy, titleID, version.ID, plan)
		deploy.worker.Terminate()
		deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
		deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
			VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
			playing.ID, spec.OutputVersion+50)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, storedPicture(plan).Hash)

		wantRefused(t, "picture subtitle survives worker loss move", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusConflict, "stream-moved", "reload-playlist")

		after, _ := fetchDeliveryJSON(t, deploy, playing.ID)
		if after.Revision != 1 || after.SelectedSubtitleTrackID == nil || *after.SelectedSubtitleTrackID != pgsID {
			t.Fatalf("delivery after move = {rev:%d sub:%v}, want rev=1 sub=%q", after.Revision, after.SelectedSubtitleTrackID, pgsID)
		}
		var nextPlay struct {
			SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":         titleID,
			"subtitleTrackId": *after.SelectedSubtitleTrackID,
			"device":          device,
		}), http.StatusCreated, &nextPlay)
		if nextPlay.SelectedSubtitleTrackID != pgsID {
			t.Fatalf("next Play selectedSubtitleTrackId = %q, want %q", nextPlay.SelectedSubtitleTrackID, pgsID)
		}
	})
}

// A size limit still holds when the playback moves: the other version's picture
// would be copied as it is, and is converted into the box instead.
func TestAStreamMoveStaysInsideTheSizeLimit(t *testing.T) {
	english := func(size string) []byte {
		return made(t, ".mkv", "-f", "lavfi", "-i", "color=c=navy:size="+size+":rate=24:duration=6",
			"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
			"-keyint_min", "48", "-sc_threshold", "0", "-c:a", "aac", "-metadata:s:a:0", "language=eng")
	}
	const played = "Boxed Tide (2004)/Boxed Tide (2004) - 180p.mkv"
	films := map[string][]byte{
		played: english("320x180"),
		"Boxed Tide (2004)/Boxed Tide (2004) - 120p.mkv": english("214x120"),
	}
	// The stream replica that moves a playback is given no server limit, so the
	// one Play started under has to come with the playback.
	for name, each := range map[string]struct {
		server bool
		why    string
	}{
		"the app's limit":    {why: "picture-limit"},
		"the server's limit": {server: true, why: "server-picture-limit"},
	} {
		t.Run(name, func(t *testing.T) {
			var options []rigOption
			body := map[string]any{"device": mp4Browser()}
			if each.server {
				options = append(options, func(deploy *rig) { deploy.lines = append(deploy.lines, "playback.maxPicture = 160x90") })
			} else {
				body["maxPicture"] = map[string]any{"width": 160, "height": 90}
			}
			deploy := started(t, films, options...)
			titleID := deploy.filmID("Boxed Tide")
			larger := deploy.versionOfHeight(titleID, 180)
			body["titleId"] = titleID
			playing := deploy.playedConverted(body)
			if playing.VersionID != larger {
				t.Fatalf("Play started on version %s, want %s", playing.VersionID, larger)
			}
			if err := os.Rename(filepath.Join(deploy.films, played), filepath.Join(t.TempDir(), "away.mkv")); err != nil {
				t.Fatal(err)
			}
			// A worker with another encoder tries the same version first, so the number of
			// moves depends on the machine.
			if got := deploy.segmentAfterMoves(playing, "init.mp4"); got.status != http.StatusOK {
				t.Fatalf("a segment after the moves: %d %s", got.status, got.body)
			}
			delivery, _ := fetchDeliveryJSON(t, deploy, playing.ID)
			// The other version's id shows the answer is the moved stream's, not Play's.
			if smaller := deploy.versionOfHeight(titleID, 120); delivery.VersionID != smaller {
				t.Fatalf("the playback names version %s after the move, want %s", delivery.VersionID, smaller)
			}
			if picture := delivery.How.Picture; picture.Width > 160 || picture.Height > 90 {
				t.Errorf("moved to a %dx%d picture, want one inside 160x90", picture.Width, picture.Height)
			}
			if !slices.Contains(delivery.How.Why, each.why) {
				t.Errorf("why = %v after the move, want %s", delivery.How.Why, each.why)
			}
		})
	}
}

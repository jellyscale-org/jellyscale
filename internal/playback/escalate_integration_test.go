//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httputil"
	"net/url"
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

func seedWholePrepared(t *testing.T, deploy *rig, hash string, s spec.Spec, segments int) {
	t.Helper()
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
	initial := plan.Streams["p"]
	prepSpec, ok := transcode.PreparedSpec(versionID, *found, initial.LengthMs*10_000, !initial.Estimated)
	if !ok {
		t.Fatalf("PreparedSpec returned !ok for version %s", versionID)
	}
	seedWholePrepared(t, deploy, prepSpec.Hash(), prepSpec, max(2, int((initial.LengthMs+3999)/4000)))
	return prepSpec
}

// Second distinct starvation incident within the 40 s healthy reset window
// escalates unlocked automatic playback cleanly to a new rendition stream (p1)
// without splicing encoders inside p, preserves viewer position, exposes the
// updated delivery via Jellyscale-Delivery-Revision and getPlaybackDelivery,
// keeps individual retries inside incident 1 from escalating early, resets
// incident_count after 40 s healthy playback, and keeps the failed config in
// failed_configs so recovery never oscillates back.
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

	device := hlsHDRDevice(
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
	initialHash := plan.Streams["p"].Hash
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
	// Incident 1 (first refusal) must wait without escalating.
	wantRefused(t, "incident 1 waits", fetch(t, deploy.base, playing.in(last), nil), http.StatusServiceUnavailable, "unavailable", "retry")
	if count := deploy.count(`SELECT incident_count FROM playbacks WHERE id = $1::uuid`, playing.ID); count != 1 {
		t.Fatalf("after incident 1 incident_count=%d, want 1", count)
	}
	if rev := deploy.count(`SELECT delivery_revision FROM playbacks WHERE id = $1::uuid`, playing.ID); rev != 0 {
		t.Fatalf("incident 1 escalated prematurely (delivery_revision=%d)", rev)
	}

	// Retry inside open incident 1 must NOT increment incident_count or escalate.
	wantRefused(t, "retry inside incident 1", fetch(t, deploy.base, playing.in(last), nil), http.StatusServiceUnavailable, "unavailable", "retry")
	if count := deploy.count(`SELECT incident_count FROM playbacks WHERE id = $1::uuid`, playing.ID); count != 1 {
		t.Fatalf("after retry inside incident 1 incident_count=%d, want 1", count)
	}
	if rev := deploy.count(`SELECT delivery_revision FROM playbacks WHERE id = $1::uuid`, playing.ID); rev != 0 {
		t.Fatalf("retry inside incident 1 escalated prematurely (delivery_revision=%d)", rev)
	}

	// Move incident 1 past the open window (within 40 s healthy reset window) so
	// the next refusal is distinct incident #2 and triggers escalation.
	deploy.sql(`UPDATE playbacks SET incident_at = clock_timestamp() - interval '25 seconds' WHERE id = $1::uuid`, playing.ID)
	wantRefused(t, "incident 2 escalates cleanly", fetch(t, deploy.base, playing.in(last), nil), http.StatusServiceUnavailable, "unavailable", "retry")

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

	// main.m3u8 switches cleanly to p1/index.m3u8 starting at viewer position (20 s).
	playlist := fetch(t, deploy.base, playing.Link, nil)
	if playlist.status != http.StatusOK || !strings.Contains(string(playlist.body), "p1/index.m3u8") || !strings.Contains(string(playlist.body), "TIME-OFFSET=20.000") {
		t.Fatalf("escalated main.m3u8: %d %s", playlist.status, playlist.body)
	}

	// reportPlayback emits Jellyscale-Delivery-Revision: 1 and getPlaybackDelivery reports the prepared SDR rendition.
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
	newPlan := readStoredPlan(t, pool, playing.ID)
	if gotHash := newPlan.Streams["p1"].Hash; gotHash != prepSpec.Hash() {
		t.Fatalf("p1 hash = %q, want prepared SDR hash %q", gotHash, prepSpec.Hash())
	}

	// Retired stream p must never queue a new job when an unmade segment is requested.
	jobsBefore := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, initialHash)
	wantRefused(t, "retired stream unstored segment", fetch(t, deploy.base, playing.in(last), nil), http.StatusNotFound, "not-offered", "ask-operator")
	if got := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, initialHash); got != jobsBefore {
		t.Fatalf("retired stream queued %d new jobs, want 0", got-jobsBefore)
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

// A playback that loses its last compatible worker (ErrOtherVersion) immediately
// escalates to an existing ready prepared rendition without splicing encoders,
// preserves viewer position, increments delivery_revision, and exposes the new
// delivery via getPlaybackDelivery.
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

	device := hlsHDRDevice(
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
	initialHash := plan.Streams["p"].Hash
	seedReadySDRPreparedForVersion(t, pool, deploy, titleID, versionID, plan)

	// Switch the cluster to a different output_version so the plan's output version has no worker.
	deploy.worker.Terminate()
	deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
	deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
		VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,p,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, initialHash)

	wantRefused(t, "lost compatible worker escalates cleanly", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusServiceUnavailable, "unavailable", "retry")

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
// lost, and ends cleanly with conversion-stopped and cause rendition_locked_unsustainable.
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

	device := hlsHDRDevice(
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
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,p,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, plan.Streams["p"].Hash)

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

	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Slow Store"), "device": mp4Browser()})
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
// version has a ready prepared rendition, and explicit audio picks and
// maxBitrate are preserved through escalation.
func TestExplicitVersionLockAndTracksPreservedThroughEscalation(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Versioned Tide (2020) - 1080p.mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
		"Versioned Tide (2020) - 720p.mp4":  hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 8}),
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
	device := hlsHDRDevice(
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
	// Seed a ready prepared SDR rendition ONLY on the OTHER version (never allowed!).
	seedReadySDRPreparedForVersion(t, pool, deploy, titleID, otherVersion, plan)

	// Orphan output version so ErrOtherVersion fires: escalation must NOT cross to otherVersion.
	deploy.worker.Terminate()
	deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
	deploy.sql(`INSERT INTO transcode_nodes (id, roles, store, output_version, cores, seen_at)
		VALUES ('other-ver-worker', 'worker', (SELECT store FROM transcode_nodes LIMIT 1), $1, 8, now())`, spec.OutputVersion+99)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,p,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1) ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, plan.Streams["p"].Hash)

	wantRefused(t, "version lock refuses cross-version escalation", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusGone, "playback-ended", "play-again")
	var finalVersion string
	if err := pool.QueryRow(context.Background(), `SELECT version_id::text FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&finalVersion); err != nil {
		t.Fatal(err)
	}
	if finalVersion != lockedVersion {
		t.Fatalf("playback crossed version: got %s, want locked %s", finalVersion, lockedVersion)
	}
}

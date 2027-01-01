//go:build integration

package playback_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/spec"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

func copyFileBytes(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

// A deployment that raises spec.OutputVersion keeps serving already-produced
// segments of a running old-version rendition, never lets a new-version worker
// adopt or splice the stale old-version job, logs structured version-mismatch
// fields, and either moves unlocked playbacks cleanly to a new
// rendition stream or ends other playbacks with the published
// conversion-stopped / play-again contract.
func TestOutputVersionUpgradePreservesSegmentsAndHandlesRunningPlayback(t *testing.T) {
	const oldHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	oldVersion := spec.OutputVersion - 1

	t.Run("stream-move playback escalates cleanly to new version without splicing", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Harbor Signal (2022).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 8}),
		}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  2 * time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		device := hlsStreamMoveDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		titleID := deploy.filmID("Harbor Signal")
		playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
		names := deploy.segmentNames(playing)
		if len(names) < 3 {
			t.Fatalf("expected init plus at least 2 segments, got %v", names)
		}
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("initial segment: %d %s", got.status, got.body)
		}
		if got := deploy.report(deploy.credential, playing.ID, 3_000); got.status != http.StatusNoContent {
			t.Fatalf("report: %d %s", got.status, got.body)
		}

		plan := readStoredPlan(t, pool, playing.ID)
		newHash := plan.Streams["v"].Hash
		if newHash == "" || newHash == oldHash {
			t.Fatalf("unexpected initial stream hash %q", newHash)
		}

		// Copy already-produced init and segment 0 to the simulated old-version
		// rendition so the new-version worker never rewrites or splices them.
		srcDir := filepath.Join(deploy.madePath(), "segments", newHash)
		dstDir := filepath.Join(deploy.madePath(), "segments", oldHash)
		copyFileBytes(t, filepath.Join(srcDir, "init.mp4"), filepath.Join(dstDir, "init.mp4"))
		copyFileBytes(t, filepath.Join(srcDir, "0.mp4"), filepath.Join(dstDir, "0.mp4"))

		// Stop any in-flight job on newHash and point the running playback's p
		// stream at the old output version with a stale queued job row.
		deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE spec_hash = $1 AND state IN ('queued', 'running')`, newHash)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 0) ON CONFLICT (spec_hash) DO NOTHING`, oldHash)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)), '{streams,v,hash}', to_jsonb($3::text)) WHERE id = $1::uuid`,
			playing.ID, oldVersion, oldHash)
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, memory, scratch, generation, kind)
			SELECT $2, spec, $3, 1, 1, 'queued', $4, cost, memory, scratch, 0, kind
			FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`,
			newHash, oldHash, playing.ID, oldVersion)

		// 1. Already-produced segment of the old rendition continues to serve cleanly.
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("already-produced old-version segment: %d %s", got.status, got.body)
		}

		// 2. Requesting an unproduced segment hits ErrOtherVersion because the
		// live new-version worker ignores the old-version job, and escalates
		// cleanly to p1 on the new output version without splicing p.
		wantRefused(t, "unproduced segment on old output version moves stream", fetch(t, deploy.base, playing.in(names[2]), nil),
			http.StatusConflict, "stream-moved", "reload-playlist")

		// 3. The stale old-version job was never adopted by any worker.
		var staleState string
		var staleWorker *string
		if err := pool.QueryRow(context.Background(),
			`SELECT state, worker FROM transcode_jobs WHERE spec_hash = $1 AND output_version = $2 ORDER BY id DESC LIMIT 1`,
			oldHash, oldVersion).Scan(&staleState, &staleWorker); err != nil {
			t.Fatalf("reading stale old-version job: %v", err)
		}
		if staleWorker != nil || staleState == "done" {
			t.Fatalf("stale old-version job adopted by new worker: state=%q worker=%v", staleState, staleWorker)
		}

		// 4. Plan preserved p at the old version/hash and appended p1 at the new version.
		updated := readStoredPlan(t, pool, playing.ID)
		if updated.ActiveStream != "p1" {
			t.Fatalf("activeStream = %q, want p1", updated.ActiveStream)
		}
		if updated.Streams["v"].OutputVersion != oldVersion || updated.Streams["v"].Hash != oldHash {
			t.Fatalf("old stream p mutated: version=%d hash=%q, want %d %q",
				updated.Streams["v"].OutputVersion, updated.Streams["v"].Hash, oldVersion, oldHash)
		}
		if updated.Streams["p1"].OutputVersion != spec.OutputVersion || updated.Streams["p1"].Hash == oldHash {
			t.Fatalf("new stream p1 invalid: version=%d hash=%q, want version %d and distinct hash",
				updated.Streams["p1"].OutputVersion, updated.Streams["p1"].Hash, spec.OutputVersion)
		}

		playlist := fetch(t, deploy.base, playing.Link, nil)
		if playlist.status != http.StatusOK || !strings.Contains(string(playlist.body), "p1/index.m3u8") {
			t.Fatalf("main.m3u8 after upgrade move: %d %s", playlist.status, playlist.body)
		}
		fetchSegmentUntilOK(t, deploy, playing, "p1", names[2])
		wantRefused(t, "retired old stream p rejects further fetches", fetch(t, deploy.base, playing.in(names[1]), nil),
			http.StatusConflict, "stream-moved", "reload-playlist")

		// 5. Logs identify the output-version mismatch with structured fields.
		logs := deploy.logs()
		for _, want := range []string{
			`"job_output_version":` + strconv.Itoa(oldVersion),
			`"replica_output_version":` + strconv.Itoa(spec.OutputVersion),
			`"worker_output_versions":[` + strconv.Itoa(spec.OutputVersion) + `]`,
			"no worker runs the job's output version",
		} {
			if !strings.Contains(logs, want) {
				t.Errorf("logs missing %s:\n%s", want, logs)
			}
		}
	})

	t.Run("rendition-locked playback ends with published reason and mismatch logs", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Glass Meridian (2021).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 8}),
		}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  2 * time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		device := hlsHDRDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		titleID := deploy.filmID("Glass Meridian")
		playing := deploy.playedConverted(map[string]any{"titleId": titleID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": device})
		names := deploy.segmentNames(playing)
		if len(names) < 3 {
			t.Fatalf("expected init plus at least 2 segments, got %v", names)
		}
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("initial segment: %d %s", got.status, got.body)
		}

		plan := readStoredPlan(t, pool, playing.ID)
		newHash := plan.Streams["v"].Hash
		srcDir := filepath.Join(deploy.madePath(), "segments", newHash)
		dstDir := filepath.Join(deploy.madePath(), "segments", oldHash)
		copyFileBytes(t, filepath.Join(srcDir, "init.mp4"), filepath.Join(dstDir, "init.mp4"))
		copyFileBytes(t, filepath.Join(srcDir, "0.mp4"), filepath.Join(dstDir, "0.mp4"))

		deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE spec_hash = $1 AND state IN ('queued', 'running')`, newHash)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 0) ON CONFLICT (spec_hash) DO NOTHING`, oldHash)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)), '{streams,v,hash}', to_jsonb($3::text)) WHERE id = $1::uuid`,
			playing.ID, oldVersion, oldHash)
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, memory, scratch, generation, kind)
			SELECT $2, spec, $3, 1, 1, 'queued', $4, cost, memory, scratch, 0, kind
			FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`,
			newHash, oldHash, playing.ID, oldVersion)

		// Already-produced segment continues to serve cleanly.
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("already-produced old-version segment: %d %s", got.status, got.body)
		}

		// A playback locked to its rendition is not moved: it ends cleanly with already-published reasons.
		wantRefused(t, "old-version segment ends playback", fetch(t, deploy.base, playing.in(names[2]), nil),
			http.StatusGone, "playback-ended", "play-again")
		wantRefused(t, "report says conversion-stopped", deploy.report(deploy.credential, playing.ID, 3_000),
			http.StatusGone, "conversion-stopped", "play-again")

		var staleState string
		var staleWorker *string
		if err := pool.QueryRow(context.Background(),
			`SELECT state, worker FROM transcode_jobs WHERE spec_hash = $1 AND output_version = $2 ORDER BY id DESC LIMIT 1`,
			oldHash, oldVersion).Scan(&staleState, &staleWorker); err != nil {
			t.Fatalf("reading stale old-version job: %v", err)
		}
		if staleWorker != nil || staleState == "done" {
			t.Fatalf("stale old-version job adopted by new worker: state=%q worker=%v", staleState, staleWorker)
		}

		servertest.WaitUntil(t, "output-version mismatch failure trace recorded", func() bool {
			return deploy.count(`SELECT count(*) FROM playback_failures WHERE kind = 'ended' AND reason = 'conversion-stopped' AND cause = $1`,
				"the explicitly chosen rendition could not be sustained and automatic downgrades are locked") == 1
		})

		logs := deploy.logs()
		for _, want := range []string{
			`"job_output_version":` + strconv.Itoa(oldVersion),
			`"replica_output_version":` + strconv.Itoa(spec.OutputVersion),
			`"worker_output_versions":[` + strconv.Itoa(spec.OutputVersion) + `]`,
			"no worker of the job's output version is running",
			`"cause":"the explicitly chosen rendition could not be sustained and automatic downgrades are locked"`,
		} {
			if !strings.Contains(logs, want) {
				t.Errorf("logs missing %s:\n%s", want, logs)
			}
		}
	})

	t.Run("old-version prepared stream never mutates hash in place", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Salt Lantern (2023).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 8}),
		}, withOptions(rigOptions{
			workerCores:  4,
			maxProcs:     4,
			segmentHold:  2 * time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		device := hlsStreamMoveDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		titleID := deploy.filmID("Salt Lantern")
		playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
		names := deploy.segmentNames(playing)
		plan := readStoredPlan(t, pool, playing.ID)
		newHash := plan.Streams["v"].Hash

		// Mark p as an old-version prepared rendition whose segments are missing.
		// preparedLiveFallback must leave it untouched so ErrOtherVersion escalates
		// cleanly without pinning (newHash, oldVersion).
		deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE spec_hash = $1 AND state IN ('queued', 'running')`, newHash)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 0) ON CONFLICT (spec_hash) DO NOTHING`, oldHash)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(
			jsonb_set(
				jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)),
				'{streams,v,hash}', to_jsonb($3::text)
			),
			'{streams,v,spec,Prepared}', 'true'::jsonb
		) WHERE id = $1::uuid`, playing.ID, oldVersion, oldHash)

		wantRefused(t, "missing old-version prepared segment escalates cleanly", fetch(t, deploy.base, playing.in(names[1]), nil),
			http.StatusConflict, "stream-moved", "reload-playlist")

		updated := readStoredPlan(t, pool, playing.ID)
		if updated.Streams["v"].OutputVersion != oldVersion || updated.Streams["v"].Hash != oldHash || updated.Streams["v"].PreparedFallback {
			t.Fatalf("old prepared stream p mutated: version=%d hash=%q preparedFallback=%v",
				updated.Streams["v"].OutputVersion, updated.Streams["v"].Hash, updated.Streams["v"].PreparedFallback)
		}
		if mismatched := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND output_version = $2`, newHash, oldVersion); mismatched != 0 {
			t.Fatalf("found %d mismatched (newHash, oldVersion) jobs, want 0", mismatched)
		}
	})

	t.Run("report during upgrade keeps stream-move alive and stops a rendition-locked one truthfully", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Amber Horizon (2024).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 8}),
		}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  2 * time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		titleID := deploy.filmID("Amber Horizon")
		moveDevice := hlsStreamMoveDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		moving := deploy.playedConverted(map[string]any{"titleId": titleID, "device": moveDevice})
		names := deploy.segmentNames(moving)
		if got := deploy.segment(moving, names[1]); got.status != http.StatusOK {
			t.Fatalf("initial segment: %d %s", got.status, got.body)
		}
		// A report judges whichever of picture and sound is behind, and sound nobody asked for has made nothing.
		if got := deploy.segment(moving, deploy.defaultSound(moving)[1]); got.status != http.StatusOK {
			t.Fatalf("initial sound segment: %d %s", got.status, got.body)
		}
		movePlan := readStoredPlan(t, pool, moving.ID)
		newHash := movePlan.Streams["v"].Hash
		srcDir := filepath.Join(deploy.madePath(), "segments", newHash)
		dstDir := filepath.Join(deploy.madePath(), "segments", oldHash)
		copyFileBytes(t, filepath.Join(srcDir, "init.mp4"), filepath.Join(dstDir, "init.mp4"))
		copyFileBytes(t, filepath.Join(srcDir, "0.mp4"), filepath.Join(dstDir, "0.mp4"))

		deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE spec_hash = $1 AND state IN ('queued', 'running')`, newHash)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 0) ON CONFLICT (spec_hash) DO NOTHING`, oldHash)
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, memory, scratch, generation, kind)
			SELECT $2, spec, $3, 0, 1, 'done', $4, cost, memory, scratch, 0, kind
			FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`,
			newHash, oldHash, moving.ID, oldVersion)
		deploy.sql(`UPDATE playbacks SET
			plan = jsonb_set(jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)), '{streams,v,hash}', to_jsonb($3::text)),
			made_ms = 4000, made_at = clock_timestamp() - interval '40 seconds',
			spent_ms = 4000, spent_at = clock_timestamp() - interval '15 seconds',
			reported_position_ms = 3000, reported_at = clock_timestamp() - interval '10 seconds'
			WHERE id = $1::uuid`, moving.ID, oldVersion, oldHash)

		rep := deploy.report(deploy.credential, moving.ID, 3_000)
		if rep.status != http.StatusNoContent {
			t.Fatalf("unlocked playback report during upgrade: %d %s, want 204", rep.status, rep.body)
		}
		if endsSoon := rep.header.Get("Jellyscale-Ends-Soon"); endsSoon != "" {
			t.Fatalf("unlocked playback report unexpectedly set Jellyscale-Ends-Soon=%q", endsSoon)
		}
		if slow := deploy.count(`SELECT count(*) FROM spec_generations WHERE spec_hash = $1 AND slow_cause = 'machine'`, oldHash); slow != 0 {
			t.Fatalf("unlocked playback report wrote slow_cause=machine for retired output version")
		}
		wantRefused(t, "unproduced segment after report escalates cleanly", fetch(t, deploy.base, moving.in(names[2]), nil),
			http.StatusConflict, "stream-moved", "reload-playlist")

		// A rendition-locked playback ends with no_worker_of_output_version, never fell_behind_machine.
		plainDevice := hlsHDRDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		plain := deploy.playedConverted(map[string]any{"titleId": titleID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": plainDevice})
		if got := deploy.segment(plain, deploy.defaultSound(plain)[1]); got.status != http.StatusOK {
			t.Fatalf("rendition-locked sound segment: %d %s", got.status, got.body)
		}
		deploy.sql(`UPDATE playbacks SET
			plan = jsonb_set(jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)), '{streams,v,hash}', to_jsonb($3::text)),
			made_ms = 4000, made_at = clock_timestamp() - interval '40 seconds',
			spent_ms = 4000, spent_at = clock_timestamp() - interval '15 seconds',
			reported_position_ms = 3000, reported_at = clock_timestamp() - interval '10 seconds'
			WHERE id = $1::uuid`, plain.ID, oldVersion, oldHash)

		wantRefused(t, "rendition-locked report stops with conversion-stopped", deploy.report(deploy.credential, plain.ID, 3_000),
			http.StatusGone, "conversion-stopped", "play-again")
		if slow := deploy.count(`SELECT count(*) FROM spec_generations WHERE spec_hash = $1 AND slow_cause = 'machine'`, oldHash); slow != 0 {
			t.Fatalf("rendition-locked report wrote slow_cause=machine for retired output version")
		}
		servertest.WaitUntil(t, "report output-version mismatch failure trace recorded", func() bool {
			return deploy.count(`SELECT count(*) FROM playback_failures WHERE kind = 'ended' AND reason = 'conversion-stopped' AND cause = $1`,
				"no worker runs the job's output version") == 1
		})
	})

	t.Run("access-changed termination does not trigger output-version recovery", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Slate Beacon (2024).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 8}),
		}, withOptions(rigOptions{
			workerCores:  16,
			maxProcs:     16,
			segmentHold:  2 * time.Second,
			queueTimeout: 200 * time.Millisecond,
			recovery:     2 * time.Minute,
		}))
		pool := openRigPool(t, deploy)
		deploy.sql("UPDATE readings SET keyframes = NULL")

		_, kidsID := profilePair(t, deploy, deploy.credential)
		deploy.sql(`UPDATE profiles SET limited = true WHERE id = $1::uuid`, kidsID)

		device := hlsStreamMoveDevice(
			capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
			capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
		)
		titleID := deploy.filmID("Slate Beacon")
		playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
		names := deploy.segmentNames(playing)
		if len(names) < 3 {
			t.Fatalf("expected init plus at least 2 segments, got %v", names)
		}
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("initial segment: %d %s", got.status, got.body)
		}
		if got := deploy.report(deploy.credential, playing.ID, 3_000); got.status != http.StatusNoContent {
			t.Fatalf("report: %d %s", got.status, got.body)
		}

		plan := readStoredPlan(t, pool, playing.ID)
		newHash := plan.Streams["v"].Hash
		srcDir := filepath.Join(deploy.madePath(), "segments", newHash)
		dstDir := filepath.Join(deploy.madePath(), "segments", oldHash)
		copyFileBytes(t, filepath.Join(srcDir, "init.mp4"), filepath.Join(dstDir, "init.mp4"))
		copyFileBytes(t, filepath.Join(srcDir, "0.mp4"), filepath.Join(dstDir, "0.mp4"))

		deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE spec_hash = $1 AND state IN ('queued', 'running')`, newHash)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 0) ON CONFLICT (spec_hash) DO NOTHING`, oldHash)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)), '{streams,v,hash}', to_jsonb($3::text)) WHERE id = $1::uuid`,
			playing.ID, oldVersion, oldHash)
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, memory, scratch, generation, kind)
			SELECT $2, spec, $3, 1, 1, 'queued', $4, cost, memory, scratch, 0, kind
			FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`,
			newHash, oldHash, playing.ID, oldVersion)

		// Switching to the limited profile ends the live playback with access-changed.
		if got := selectProfileTo(t, deploy.base, deploy.credential, kidsID); got.status != http.StatusNoContent {
			t.Fatalf("selecting limited profile: %d %s, want 204", got.status, got.body)
		}

		var endedBecause string
		if err := pool.QueryRow(context.Background(),
			`SELECT COALESCE(ended_because, '') FROM playbacks WHERE id = $1::uuid AND ended_at IS NOT NULL`,
			playing.ID).Scan(&endedBecause); err != nil {
			t.Fatalf("reading ended playback: %v", err)
		}
		if endedBecause != "access-changed" {
			t.Fatalf("ended_because = %q, want access-changed", endedBecause)
		}

		// Neither an already-produced segment nor an unproduced old-version segment
		// triggers stream-moved recovery; both fail as ended.
		wantRefused(t, "produced segment after access-changed", fetch(t, deploy.base, playing.in(names[1]), nil),
			http.StatusGone, "playback-ended", "play-again")
		wantRefused(t, "unproduced old-version segment after access-changed", fetch(t, deploy.base, playing.in(names[2]), nil),
			http.StatusGone, "playback-ended", "play-again")
		wantRefused(t, "report after access-changed", deploy.report(deploy.credential, playing.ID, 3_000),
			http.StatusGone, "access-changed", "play-again")

		updated := readStoredPlan(t, pool, playing.ID)
		if updated.ActiveStream != "v" && updated.ActiveStream != "" {
			t.Fatalf("activeStream mutated to %q, want p", updated.ActiveStream)
		}
		if _, moved := updated.Streams["p1"]; moved {
			t.Fatalf("unexpected recovery stream p1 created after access-changed: %+v", updated.Streams)
		}
		if updated.Streams["v"].OutputVersion != oldVersion || updated.Streams["v"].Hash != oldHash {
			t.Fatalf("old stream p mutated after access-changed: version=%d hash=%q",
				updated.Streams["v"].OutputVersion, updated.Streams["v"].Hash)
		}
		if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state IN ('queued', 'running') AND output_version = $2`,
			playing.ID, spec.OutputVersion); jobs != 0 {
			t.Fatalf("found %d live new-version jobs queued for playback ended with access-changed", jobs)
		}
		var staleState string
		var staleWorker *string
		if err := pool.QueryRow(context.Background(),
			`SELECT state, worker FROM transcode_jobs WHERE spec_hash = $1 AND output_version = $2 ORDER BY id DESC LIMIT 1`,
			oldHash, oldVersion).Scan(&staleState, &staleWorker); err != nil {
			t.Fatalf("reading stale old-version job: %v", err)
		}
		if staleWorker != nil || staleState == "done" {
			t.Fatalf("stale old-version job adopted after access-changed: state=%q worker=%v", staleState, staleWorker)
		}
		if failures := deploy.count(`SELECT count(*) FROM playback_failures WHERE cause = $1`,
			"no worker runs the job's output version"); failures != 0 {
			t.Fatalf("found %d output-version failure traces for playback ended with access-changed", failures)
		}
		if logs := deploy.logs(); strings.Contains(logs, "a playback moved to a new rendition stream after an output-version mismatch") {
			t.Fatalf("logs unexpectedly reported stream-move recovery after access-changed:\n%s", logs)
		}
	})
}

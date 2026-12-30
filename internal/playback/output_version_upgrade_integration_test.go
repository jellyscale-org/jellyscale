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
// fields, and either moves unlocked streamMove playbacks cleanly to a new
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
		newHash := plan.Streams["p"].Hash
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
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(jsonb_set(plan, '{streams,p,outputVersion}', to_jsonb($2::int)), '{streams,p,hash}', to_jsonb($3::text)) WHERE id = $1::uuid`,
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
		if updated.Streams["p"].OutputVersion != oldVersion || updated.Streams["p"].Hash != oldHash {
			t.Fatalf("old stream p mutated: version=%d hash=%q, want %d %q",
				updated.Streams["p"].OutputVersion, updated.Streams["p"].Hash, oldVersion, oldHash)
		}
		if updated.Streams["p1"].OutputVersion != spec.OutputVersion || updated.Streams["p1"].Hash == oldHash {
			t.Fatalf("new stream p1 invalid: version=%d hash=%q, want version %d and distinct hash",
				updated.Streams["p1"].OutputVersion, updated.Streams["p1"].Hash, spec.OutputVersion)
		}

		playlist := fetch(t, deploy.base, playing.Link, nil)
		if playlist.status != http.StatusOK || !strings.Contains(string(playlist.body), "p1/index.m3u8") {
			t.Fatalf("main.m3u8 after upgrade move: %d %s", playlist.status, playlist.body)
		}
		if got := fetch(t, deploy.base, strings.Replace(playing.in(names[2]), "/p/", "/p1/", 1), nil); got.status != http.StatusOK {
			t.Fatalf("segment on new stream p1: %d %s", got.status, got.body)
		}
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

	t.Run("non-stream-move playback ends with published reason and mismatch logs", func(t *testing.T) {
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
		playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
		names := deploy.segmentNames(playing)
		if len(names) < 3 {
			t.Fatalf("expected init plus at least 2 segments, got %v", names)
		}
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("initial segment: %d %s", got.status, got.body)
		}

		plan := readStoredPlan(t, pool, playing.ID)
		newHash := plan.Streams["p"].Hash
		srcDir := filepath.Join(deploy.madePath(), "segments", newHash)
		dstDir := filepath.Join(deploy.madePath(), "segments", oldHash)
		copyFileBytes(t, filepath.Join(srcDir, "init.mp4"), filepath.Join(dstDir, "init.mp4"))
		copyFileBytes(t, filepath.Join(srcDir, "0.mp4"), filepath.Join(dstDir, "0.mp4"))

		deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE spec_hash = $1 AND state IN ('queued', 'running')`, newHash)
		deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 0) ON CONFLICT (spec_hash) DO NOTHING`, oldHash)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(jsonb_set(plan, '{streams,p,outputVersion}', to_jsonb($2::int)), '{streams,p,hash}', to_jsonb($3::text)) WHERE id = $1::uuid`,
			playing.ID, oldVersion, oldHash)
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, memory, scratch, generation, kind)
			SELECT $2, spec, $3, 1, 1, 'queued', $4, cost, memory, scratch, 0, kind
			FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`,
			newHash, oldHash, playing.ID, oldVersion)

		// Already-produced segment continues to serve cleanly.
		if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
			t.Fatalf("already-produced old-version segment: %d %s", got.status, got.body)
		}

		// Non-stream-move playback ends cleanly with already-published reasons.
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
				"no worker runs the job's output version") == 1
		})

		logs := deploy.logs()
		for _, want := range []string{
			`"job_output_version":` + strconv.Itoa(oldVersion),
			`"replica_output_version":` + strconv.Itoa(spec.OutputVersion),
			`"worker_output_versions":[` + strconv.Itoa(spec.OutputVersion) + `]`,
			"no worker of the job's output version is running",
			`"cause":"no worker runs the job's output version"`,
		} {
			if !strings.Contains(logs, want) {
				t.Errorf("logs missing %s:\n%s", want, logs)
			}
		}
	})
}

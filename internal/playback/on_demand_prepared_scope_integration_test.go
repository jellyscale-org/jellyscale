//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/spec"
)

// A location that does not opt in stays live even when another films location prepares; the opted-in location offers
// its unready rendition on demand.
func TestPreparedLocationOptOutStaysLiveWhenAnotherLocationPrepares(t *testing.T) {
	archive := t.TempDir()
	deploy := newRig(t,
		withOptions(rigOptions{silence: playbacks.Silence, workerCores: 2, maxProcs: 4, sweepEvery: time.Hour}))
	deploy.lines = append(deploy.lines,
		"location.archive.kind = disk", "location.archive.path = "+archive,
		"location.archive.prepare = 1080p", "made.budget = 20480")
	deploy.start()
	deploy.put("Plain Shore (2004).mp4", uhd(t, "teal", 6, false))
	if err := os.WriteFile(filepath.Join(archive, "Archive Bay (2004).mp4"), uhd(t, "navy", 6, false), 0o600); err != nil {
		t.Fatal(err)
	}
	deploy.scan()
	deploy.awaitReading()

	live := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Plain Shore"), "device": mp4Browser()})
	if deploy.preparedPlan(live.ID) {
		t.Fatal("a non-opted location was promised a prepared rendition")
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean`); n != 0 {
		t.Fatalf("a non-opted location started %d prepared jobs", n)
	}
	if n := deploy.count("SELECT count(*) FROM prepared_renditions"); n != 0 {
		t.Fatalf("a non-opted location wrote %d prepared rows", n)
	}
	if got := probed(t, deploy.whole(live), "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
		t.Errorf("the non-opted location's picture is %q, want h264,1920,1080", got)
	}

	opted := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Archive Bay"), "device": mp4Browser()})
	if !deploy.preparedPlan(opted.ID) {
		t.Fatal("the opted-in location did not offer its prepared rendition")
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND (spec->>'Prepared')::boolean`); n != 1 {
		t.Fatalf("%d on-demand prepared jobs for the opted-in location, want one", n)
	}
	if n := deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NULL AND generation = 0"); n != 1 {
		t.Fatalf("%d unready prepared rows for the opted-in location, want one", n)
	}
	_ = deploy.whole(opted)
}

// A prepared on-demand Play that can be made neither as separate streams nor as one combined stream keeps the
// truthful published reason and operator cause, and writes no playback, job, or prepared row. Where only the separate
// streams are refused, as busy or after a failed conversion, the combined live stream plays and this Play does not make
// the kept rendition.
func TestPreparedOnDemandRefusalsStayTruthfulAndWriteNothing(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Refusal Tide (2004).mp4": uhd(t, "teal", 9, false),
	}, withOptions(rigOptions{
		silence: playbacks.Silence, workerCores: 2, maxProcs: 4, sweepEvery: time.Hour,
		joinWait: 2 * time.Second, joinTicks: joinClock(8),
	}))
	optInOnDemand(deploy)
	request := map[string]any{"titleId": deploy.filmID("Refusal Tide"), "device": mp4Browser()}

	// Learn the prepared spec's hash from one admitted Play, then stop the worker and clear what it wrote in the DB.
	deploy.playedConverted(request)
	var hash string
	if err := deploy.apiService.Pool.QueryRow(context.Background(),
		"SELECT spec_hash FROM transcode_jobs WHERE NOT prepare AND kind <> 'audio' ORDER BY id DESC LIMIT 1").Scan(&hash); err != nil {
		t.Fatal(err)
	}
	deploy.worker.Terminate()
	deploy.waitForNoWorker()
	reset := func() {
		deploy.sql("DELETE FROM playbacks")
		deploy.sql("DELETE FROM transcode_jobs")
		deploy.sql("DELETE FROM transcode_viewers")
		deploy.sql("DELETE FROM prepared_renditions")
		deploy.sql("DELETE FROM spec_generations")
		deploy.sql("DELETE FROM transcode_nodes")
	}
	reset()

	previous := slog.Default()
	var captured bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&captured, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	hasLog := func(msg, reason, cause string) bool {
		for _, line := range strings.Split(captured.String(), "\n") {
			var entry map[string]any
			if json.Unmarshal([]byte(line), &entry) != nil || entry["msg"] != msg {
				continue
			}
			if reason != "" && entry["reason"] != reason {
				continue
			}
			if cause != "" && entry["cause"] != cause {
				continue
			}
			return true
		}
		return false
	}

	largeMemory := int64(64) << 30
	largeScratch := int64(1) << 40
	// busyBy is one 3-core worker with that many of its cores taken.
	busyBy := func(taken float64) {
		deploy.sql(`INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
			VALUES ('w', 'worker', 3, now() + interval '1 hour', $1, $2, $3)`,
			spec.OutputVersion, largeMemory, largeScratch)
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost, memory, scratch)
			VALUES ('busy-other', '{}', 'busy-owner', 0, 0, 'running', 'w', now() + interval '1 hour', $1, $2, 0, 0)`,
			spec.OutputVersion, taken)
	}
	// failedFor is one worker with room, after each of those conversions failed.
	failedFor := func(hashes ...string) {
		deploy.sql(`INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
			VALUES ('w', 'worker', 4, now() + interval '1 hour', $1, $2, $3)`,
			spec.OutputVersion, largeMemory, largeScratch)
		for _, each := range hashes {
			deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, error, ended_at, output_version)
				VALUES ($1, '{}', 'old-owner', 0, 0, 'failed', 'the last attempt failed: boom', now(), $2)`,
				each, spec.OutputVersion)
		}
	}
	var combined string // the one-stream conversion's hash
	for _, c := range []struct {
		name  string
		setup func()
	}{
		{"room for one combined stream only", func() { busyBy(1.2) }},
		{"the kept rendition's last conversion failed", func() { failedFor(hash) }},
	} {
		reset()
		c.setup()
		var started struct {
			ID string `json:"id"`
		}
		deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &started)
		var reason string
		if err := deploy.apiService.Pool.QueryRow(context.Background(),
			"SELECT COALESCE(plan->'explain'->'delivery'->>'combinedReason', '') FROM playbacks WHERE id = $1::uuid", started.ID).Scan(&reason); err != nil {
			t.Fatal(err)
		}
		if reason != "separate-admission-refused" {
			t.Errorf("%s: combined reason %q, want separate-admission-refused", c.name, reason)
		}
		if deploy.preparedPlan(started.ID) {
			t.Errorf("%s: the Play promised the kept rendition", c.name)
		}
		if n := deploy.count("SELECT count(*) FROM prepared_renditions"); n != 0 {
			t.Errorf("%s: %d prepared rows written, want none", c.name, n)
		}
		if err := deploy.apiService.Pool.QueryRow(context.Background(),
			"SELECT spec_hash FROM transcode_jobs WHERE owner = $1", started.ID).Scan(&combined); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name       string
		setup      func()
		wantStatus int
		wantReason string
		wantAction string
		wantCause  string
		wantRetry  bool
	}{
		{
			name:       "busy",
			setup:      func() { busyBy(2.9) },
			wantStatus: http.StatusServiceUnavailable, wantReason: "machines-busy", wantAction: "retry",
			wantCause: "every worker is busy", wantRetry: true,
		},
		{
			name: "joining",
			setup: func() {
				deploy.sql(`INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
					VALUES ('too-slow', 'worker', 1, now() + interval '1 hour', $1, $2, $3)`,
					spec.OutputVersion, largeMemory, largeScratch)
				deploy.sql(`INSERT INTO transcode_nodes (id, roles, seen_at, output_version, memory_budget, scratch_budget)
					VALUES ('joining', 'worker', now() + interval '1 hour', $1, $2, $3)`,
					spec.OutputVersion, largeMemory, largeScratch)
			},
			wantStatus: http.StatusServiceUnavailable, wantReason: "machines-busy", wantAction: "retry",
			wantCause: "the conversion's capacity is still joining", wantRetry: true,
		},
		{
			name: "memory",
			setup: func() {
				deploy.sql(`INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
					VALUES ('w', 'worker', 4, now() + interval '1 hour', $1, $2, $3)`,
					spec.OutputVersion, int64(1)<<30, largeScratch)
			},
			wantStatus: http.StatusServiceUnavailable, wantReason: "cannot-convert-now", wantAction: "ask-operator",
			wantCause: "no worker's memory budget holds the conversion, even with nothing else on it",
		},
		{
			name: "scratch",
			setup: func() {
				deploy.sql(`INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
					VALUES ('w', 'worker', 4, now() + interval '1 hour', $1, $2, $3)`,
					spec.OutputVersion, largeMemory, int64(100)<<20)
			},
			wantStatus: http.StatusServiceUnavailable, wantReason: "cannot-convert-now", wantAction: "ask-operator",
			wantCause: "no worker's scratch space holds the conversion, even with nothing else on it",
		},
		{
			name: "store",
			setup: func() {
				deploy.sql(`INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
					VALUES ('w', 'worker', 4, now() + interval '1 hour', $1, $2, $3)`,
					spec.OutputVersion, largeMemory, largeScratch)
				deploy.sql(`INSERT INTO spec_generations (spec_hash, generation, slow_cause, slow_at)
					VALUES ($1, 0, 'store', now())`, hash)
			},
			wantStatus: http.StatusServiceUnavailable, wantReason: "cannot-convert-now", wantAction: "ask-operator",
			wantCause: "the made location could not keep up",
		},
		{
			name:       "remembered failure of both forms",
			setup:      func() { failedFor(hash, combined) },
			wantStatus: http.StatusServiceUnavailable, wantReason: "cannot-convert-now", wantAction: "ask-operator",
			wantCause: "its last conversion failed, and neither the film nor a worker was found at fault",
		},
	}
	for _, c := range cases {
		reset()
		c.setup()
		captured.Reset()
		got := deploy.play(deploy.credential, request)
		wantRefused(t, c.name, got, c.wantStatus, c.wantReason, c.wantAction)
		if c.wantRetry {
			wantRetryAfter(t, c.name, got)
		}
		if n := deploy.count("SELECT count(*) FROM playbacks"); n != 0 {
			t.Fatalf("%s: %d playbacks written for a refused Play", c.name, n)
		}
		if n := deploy.count("SELECT count(*) FROM transcode_jobs WHERE owner <> 'busy-owner' AND state IN ('queued', 'running')"); n != 0 {
			t.Fatalf("%s: %d active jobs for the refused spec", c.name, n)
		}
		if n := deploy.count("SELECT count(*) FROM prepared_renditions"); n != 0 {
			t.Fatalf("%s: %d prepared rows written for a refused Play", c.name, n)
		}
		if !hasLog("a Play was refused", c.wantReason, c.wantCause) {
			t.Errorf("%s: no operator refusal line with reason %q and cause %q in:\n%s",
				c.name, c.wantReason, c.wantCause, captured.String())
		}
		if hasLog("no worker can hold a prepared rendition; Play streams the ordinary 1080p conversion", "", "") {
			t.Errorf("%s: Play streamed the ordinary conversion instead of keeping the refusal", c.name)
		}
	}
}

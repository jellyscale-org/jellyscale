//go:build integration

package main_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"jellyscale/internal/media"
	"jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
)

func TestOperatorPlaybackReadinessCLI(t *testing.T) {
	database := servertest.NewDatabase(t)
	pool := operatorPool(t, database)
	ctx := context.Background()

	// Seed a capable idle worker so a healthy library passes, and a busy live job.
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, slots, cores, start_cores, locked, output_version, memory_budget, scratch_budget)
		VALUES ('cli-w1', 'worker', 'file:///made', 8, 16, 16, false, $1, $2, $3)`,
		spec.OutputVersion, int64(16)<<30, int64(64)<<30); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs
		(spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost, helper, prepare, kind)
		VALUES ('cli-busy', '{}'::jsonb, 'sess-1', 0, 1, 'running', 'cli-w1', now() + interval '5 minutes', $1, 16.0, false, false, 'muxed')`,
		spec.OutputVersion); err != nil {
		t.Fatal(err)
	}

	const lengthMs, ticksPerMs = 600_000, 10_000
	item, copyID, readingID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	reading, err := json.Marshal(media.Reading{
		Picture: &media.Picture{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
			BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
		},
		Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var kfs []int64
	for tick := int64(0); tick < lengthMs*ticksPerMs; tick += 2000 * ticksPerMs {
		kfs = append(kfs, tick)
	}
	insertTitle(t, pool, item, "Lantern Ridge", 1)
	if _, err := pool.Exec(ctx, `WITH r AS (INSERT INTO readings (id, kind, media_source_id, token, track_list_id, state,
			keyframe_state, cue_state, container, length_ms, start_ms, tracks, keyframes, video_end, image_cues, reader)
			VALUES ($3, 'video', $2, 'etag-1', $4, 'read', 'read', 'read', 'mkv', $5, 0, $6::jsonb, $7, $8, '{}'::jsonb, 1))
		INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, read_key, state, reading_id, checked_token, seen_token)
		VALUES ($2, $1, 'films', 'Lantern Ridge (2026).mkv', 'etag-1', 1000000, '', 'present', $3, 'etag-1', 'etag-1')`,
		item, copyID, readingID, uuid.NewString(), lengthMs, reading, kfs, int64(lengthMs*ticksPerMs)); err != nil {
		t.Fatal(err)
	}

	env := servertest.Env(database.Password)
	cfgPath := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))

	// Healthy library with busy live worker exits 0 even under --fail-on warn.
	code, out := runCommand(t, env, "playback", "readiness", "--config", cfgPath, "--fail-on", "warn", "--json")
	if code != 0 {
		t.Fatalf("clean library with live busy worker exited %d:\n%s", code, out)
	}
	var parsed playback.ReadinessReport
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("invalid json (%v):\n%s", err, out)
	}
	if parsed.Transient.BusyWorkers != 1 || parsed.Summary.Errors != 0 || parsed.Summary.Warnings != 0 {
		t.Fatalf("unexpected report: transient=%+v summary=%+v", parsed.Transient, parsed.Summary)
	}

	// Custom --device FILE with --profile "" evaluates only the custom profile.
	devPath := filepath.Join(t.TempDir(), "pocket-player.json")
	if err := os.WriteFile(devPath, []byte(`{"delivery":["file"],"file":{"containers":["mp4"]},"video":[{"codec":"h264","profiles":["high"],"maxLevel":41,"maxWidth":1920,"maxHeight":1080,"maxFrameRate":60,"ranges":["sdr"]}],"audio":[{"codec":"aac","maxChannels":2}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out = runCommand(t, env, "playback", "readiness", "--config", cfgPath, "--profile", "", "--device", devPath, "--format", "json")
	if code != 0 {
		t.Fatalf("custom device exited %d:\n%s", code, out)
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Profiles) != 1 || parsed.Profiles[0].Profile != "pocket-player" || parsed.Profiles[0].Unplayable != 1 {
		t.Fatalf("unexpected custom profile summary: %+v", parsed.Profiles)
	}

	// Add an unreadable file -> --fail-on none exits 0, --fail-on error exits 2, --fail-on warn exits 2.
	badItem, badCopy, badRead := uuid.NewString(), uuid.NewString(), uuid.NewString()
	insertTitle(t, pool, badItem, "Static Mist", 2)
	if _, err := pool.Exec(ctx, `WITH r AS (INSERT INTO readings (id, kind, media_source_id, token, state, reason, reader)
			VALUES ($3, 'video', $2, 'etag-2', 'failed', 'bad-header', 1))
		INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, read_key, state, reading_id, checked_token, seen_token)
		VALUES ($2, $1, 'films', 'Static Mist (2026).mkv', 'etag-2', 1000, '', 'present', $3, 'etag-2', 'etag-2')`,
		badItem, badCopy, badRead); err != nil {
		t.Fatal(err)
	}

	code, out = runCommand(t, env, "playback", "readiness", "--config", cfgPath)
	if code != 0 || !strings.Contains(out, "file-unreadable") || !strings.Contains(out, "1. Transient Cluster & Background Snapshot") {
		t.Fatalf("text output with --fail-on none exited %d:\n%s", code, out)
	}
	code, _ = runCommand(t, env, "playback", "readiness", "--config", cfgPath, "--fail-on", "error", "--format", "json")
	if code != 2 {
		t.Fatalf("--fail-on error exited %d, want 2", code)
	}
	code, _ = runCommand(t, env, "playback", "readiness", "--config", cfgPath, "--fail-on", "warn", "--format", "json")
	if code != 2 {
		t.Fatalf("--fail-on warn exited %d, want 2", code)
	}

	// Invalid profile or category exits 1.
	code, _ = runCommand(t, env, "playback", "readiness", "--config", cfgPath, "--profile", "no-such-profile")
	if code != 1 {
		t.Fatalf("unknown profile exited %d, want 1", code)
	}
	code, _ = runCommand(t, env, "playback", "readiness", "--config", cfgPath, "--category", "no-such-category")
	if code != 1 {
		t.Fatalf("unknown category exited %d, want 1", code)
	}
}

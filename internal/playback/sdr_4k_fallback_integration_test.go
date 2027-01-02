//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

func TestSDR4KFallbackOnCPUOnlyAndGPUSaturatedClusters(t *testing.T) {
	t.Run("prepared 1080p wins ahead of slow CPU or saturated GPU", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Amber Reef (2019).mp4": hdr4k(t, "pq", 9),
		}, withOptions(rigOptions{workerCores: 2, maxProcs: 4, sweepEvery: 500 * time.Millisecond}), preparing)
		// Each film prepares one separate video-only 1080p SDR rendition plus its default audio-only rendition.
		deploy.waitForPrepared(2)
		titleID := deploy.filmID("Amber Reef")
		sdrDevice := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))

		// Slow 0.59x CPU-only worker cannot run live 1080p or 720p, yet Play serves prepared 1080p SDR with zero jobs.
		deploy.sql(`UPDATE transcode_nodes SET cores = 3.4, slots = 4, start_cores = 3.4,
			gpu_decode_profiles = '{h264,hevc10}',
			class_cores = '{"live-tonemap-4k": 3.4, "rehearsal": 0.59}'::jsonb WHERE roles = 'worker'`)
		got := deploy.playedConverted(map[string]any{"titleId": titleID, "device": sdrDevice})
		if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid
			AND `+preparedStreamSQL+`
			AND COALESCE((COALESCE(plan->'streams'->'v', plan->'streams'->'p')->'spec'->>'Height')::int, (plan->'streams'->'p'->'spec'->>'Height')::int) = 1080`, got.ID) != 1 {
			t.Fatal("expected SDR-only Play to serve ready prepared 1080p SDR ahead of slow CPU worker")
		}
		if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare`); n != 0 {
			t.Fatalf("prepared 1080p Play started %d live transcode jobs", n)
		}
		whole := deploy.whole(got)
		if info := probed(t, whole, "v:0", "stream=codec_name,width,height"); info != "h264,1920,1080" {
			t.Errorf("prepared picture = %q, want h264,1920,1080", info)
		}
		deploy.end(deploy.credential, got.ID)

		// Saturated qualified GPU worker (4/4 encode units consumed) still serves prepared 1080p SDR immediately.
		deploy.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4, start_cores = 4,
			memory_budget = 8589934592, scratch_budget = 8589934592,
			class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb
			WHERE roles = 'worker'`)
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost, memory, scratch)
			SELECT 'sat-gpu-' || g, '{"Encoder":"h264_vaapi","EncodeEntrypoint":"full","EncodeRC":"vbr","GPUVPPScale":true,"GPUToneMap":true,"SourceHeight":2160,"Height":1080,"ToneMap":"smpte2084"}',
				'sat-owner-' || g, 0, 0, 'running', id, now() + interval '1 hour', $1, 1.0, 0, 0
			FROM transcode_nodes, generate_series(1, 2) g WHERE roles = 'worker'`, spec.OutputVersion)
		sat := deploy.playedConverted(map[string]any{"titleId": titleID, "device": sdrDevice})
		if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid
			AND `+preparedStreamSQL, sat.ID) != 1 {
			t.Fatal("expected prepared 1080p SDR to play even while GPU worker is saturated")
		}
		if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare AND spec_hash NOT LIKE 'sat-gpu-%'`); n != 0 {
			t.Fatalf("prepared 1080p Play on saturated GPU started %d new jobs", n)
		}
		deploy.end(deploy.credential, sat.ID)
	})

	t.Run("CPU-only worker below 3.6 steps down to live 720p SDR and explains 1080p refusal", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Cinder Bay (2021).mp4": hdr4k(t, "pq", 4),
		}, withOptions(rigOptions{workerCores: 3.09, maxProcs: 8}))
		titleID := deploy.filmID("Cinder Bay")
		sdrDevice := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))

		// Explicit 3.09 cores (no rehearsal restriction): 1080p (3.6) fails, 720p (2.8) succeeds.
		deploy.sql(`UPDATE transcode_nodes SET cores = 3.09, slots = 3, start_cores = 3.09,
			memory_budget = 8589934592, scratch_budget = 8589934592,
			class_cores = '{"live-tonemap-4k": 3.09}'::jsonb WHERE roles = 'worker'`)
		got := deploy.delivered(map[string]any{"titleId": titleID, "device": sdrDevice})
		if got.RenditionID != "re-encoded-1280x720" {
			t.Fatalf("renditionId = %q, want re-encoded-1280x720", got.RenditionID)
		}
		if n := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid
			AND (COALESCE(plan->'streams'->'v', plan->'streams'->'p')->'spec'->>'Width')::int = 1280
			AND (COALESCE(plan->'streams'->'v', plan->'streams'->'p')->'spec'->>'Height')::int = 720
			AND plan->'explain'->'versions'->0->'rejected' @> '[{"way":"live h264 sdr 1920x1080","why":"machines-too-slow"}]'::jsonb`, got.ID); n != 1 {
			t.Fatal("expected stored plan to record 1280x720 delivery and explain 1920x1080 machines-too-slow")
		}
		whole := deploy.whole(got.converted)
		if info := probed(t, whole, "v:0", "stream=codec_name,width,height"); info != "h264,1280,720" {
			t.Errorf("step-down picture = %q, want h264,1280,720", info)
		}
		if trc := probed(t, whole, "v:0", "stream=color_transfer"); strings.Contains(trc, "smpte2084") {
			t.Errorf("step-down picture is still PQ: %q", trc)
		}
		deploy.end(deploy.credential, got.ID)

		// A 0.73x rehearsed hevc10-decode worker on 10-bit 4K HDR cannot run 1080p (0.80x) but sustains 720p (1.03x).
		hdr10 := started(t, map[string][]byte{
			"Salt Spire (2021).mp4": hdr4kSurround(t),
		}, withOptions(rigOptions{workerCores: 4, maxProcs: 8}))
		hdr10Title := hdr10.filmID("Salt Spire")
		hdr10.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4, start_cores = 4,
			memory_budget = 8589934592, scratch_budget = 8589934592,
			gpu_decode_profiles = '{h264,hevc10}',
			class_cores = '{"live-tonemap-4k": 4, "rehearsal": 0.73}'::jsonb WHERE roles = 'worker'`)
		rehearsed := hdr10.delivered(map[string]any{"titleId": hdr10Title, "device": sdrDevice})
		if rehearsed.RenditionID != "re-encoded-1280x720" {
			t.Fatalf("0.73x rehearsed hevc10 worker renditionId = %q, want re-encoded-1280x720", rehearsed.RenditionID)
		}
		hdr10.end(hdr10.credential, rehearsed.ID)

		// A 0.59x rehearsed hevc10-decode worker still refuses honestly (0.83x < 1.0x at 720p).
		hdr10.sql(`UPDATE transcode_nodes SET class_cores = '{"live-tonemap-4k": 4, "rehearsal": 0.59}'::jsonb WHERE roles = 'worker'`)
		tooSlow := hdr10.play(hdr10.credential, map[string]any{"titleId": hdr10Title, "device": sdrDevice})
		wantRefused(t, "0.59x rehearsed hevc10 worker", tooSlow, http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
	})

	t.Run("honest refusal clears evicted opted-in 1080p tombstone without inserting new rows", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Basalt Arch (2022).mp4": hdr4k(t, "pq", 4),
		}, onDemandOptions(2)...)
		optInOnDemand(deploy)
		titleID := deploy.filmID("Basalt Arch")
		versionID := deploy.onlyVersion(titleID).ID
		sdrDevice := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))

		// Lone 2.0-core CPU worker holds neither 1080p (3.6) nor 720p (2.8).
		deploy.sql(`UPDATE transcode_nodes SET cores = 2, slots = 2, start_cores = 2,
			memory_budget = 8589934592, scratch_budget = 8589934592,
			class_cores = '{"live-tonemap-4k": 2}'::jsonb WHERE roles = 'worker'`)

		// With no prepared row yet, refusal writes zero rows and names prepare = 1080p in the operator fix.
		previousLog := slog.Default()
		var captured bytes.Buffer
		slog.SetDefault(slog.New(slog.NewJSONHandler(&captured, nil)))
		refused := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": sdrDevice})
		slog.SetDefault(previousLog)
		wantRefused(t, "2-core worker with no prepared rendition", refused, http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
		if n := deploy.count("SELECT count(*) FROM prepared_renditions"); n != 0 {
			t.Fatalf("refused Play with no existing row wrote %d prepared_renditions rows", n)
		}
		if !strings.Contains(captured.String(), `"reason":"machines-too-slow"`) ||
			!strings.Contains(captured.String(), `"fix":"add a faster worker or a second one, or enable location.<name>.prepare = 1080p"`) {
			t.Fatalf("expected operator refusal log naming prepare = 1080p, got:\n%s", captured.String())
		}

		// Seed an evicted tombstone for the exact 1080p prepared rendition of this film.
		ctx := context.Background()
		host, port := servertest.PostgresAddress(t)
		pool, err := db.Open(ctx, db.Settings{
			Host: host, Port: port, Name: deploy.db.Name, User: deploy.db.User, Password: deploy.db.Password, TLS: "disable",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		copies, _, err := collection.Copies(ctx, pool, titleID)
		if err != nil || len(copies) != 1 {
			t.Fatalf("Copies(%s) = %d, %v", titleID, len(copies), err)
		}
		lengthMs := deploy.onlyVersion(titleID).LengthMs
		_, lengthTicks, measured, _, err := collection.PictureLength(ctx, pool, versionID, copies[0].Reading.Picture, &lengthMs)
		if err != nil || !measured {
			t.Fatalf("PictureLength = %d, measured=%t, err=%v", lengthTicks, measured, err)
		}
		// The kept 1080p SDR rendition of a Play with separate sound is its picture alone.
		prepSpec, ok := transcode.PreparedVideoSpec(versionID, copies[0], lengthTicks, true)
		if !ok {
			t.Fatal("PreparedVideoSpec returned ok=false for 4K HDR film")
		}
		prepHash := prepSpec.Hash()
		deploy.sql(`INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, evicted_at, kept_at, attempts, error)
			VALUES ($1, $2, 0, 1, 0, now() - interval '1 day', now() - interval '31 days', 2, 'old')`,
			prepHash, prepSpec.Source)

		// Dry-run Simulate must never clear the tombstone.
		versions, err := collection.Versions(ctx, pool, titleID)
		if err != nil || len(versions) != 1 {
			t.Fatalf("Versions(%s) = %d, %v", titleID, len(versions), err)
		}
		_, err = deploy.apiService.Simulate(ctx, playbacks.Request{
			TitleID:  titleID,
			Versions: versions,
			Device:   playbacks.Device{Delivery: []string{"file", "hls"}, Video: []playbacks.VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52, MaxWidth: 1920, MaxHeight: 1080, Ranges: []string{"sdr"}}}, Audio: []playbacks.AudioCapability{{Codec: "aac", MaxChannels: 2}}},
		})
		if err != nil {
			t.Fatalf("Simulate returned err: %v", err)
		}
		if n := deploy.count(`SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NOT NULL`, prepHash); n != 1 {
			t.Fatal("Simulate unexpectedly cleared evicted_at tombstone")
		}

		// Real refused Play clears evicted_at and resets attempts so background preparation picks it up.
		refused = deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": sdrDevice})
		wantRefused(t, "2-core worker with evicted tombstone", refused, http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
		if n := deploy.count(`SELECT count(*) FROM prepared_renditions
			WHERE spec_hash = $1 AND evicted_at IS NULL AND attempts = 0 AND error IS NULL AND kept_at > now() - interval '1 minute'`, prepHash); n != 1 {
			t.Fatal("refused Play did not clear evicted tombstone on opted-in 1080p rendition")
		}

		// Re-tombstone and pair a 2.0-core GPU soft-tonemap worker with a 3.09-core CPU peer:
		// GPU 720p (3.1) is refused NoWorkerHoldsIt and CPU 720p (2.8) commits via cpuFallback,
		// clearing the evicted opted-in 1080p tombstone via converted.cpuFallback.preparedHash.
		deploy.sql(`UPDATE prepared_renditions SET evicted_at = now() - interval '1 day', kept_at = now() - interval '31 days', attempts = 2, error = 'old' WHERE spec_hash = $1`, prepHash)
		deploy.sql(`UPDATE transcode_nodes SET cores = 2.0, slots = 2, start_cores = 2.0,
			memory_budget = 8589934592, scratch_budget = 8589934592,
			class_cores = '{"live-tonemap-4k": 2.0, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1}'::jsonb WHERE roles = 'worker'`)
		deploy.sql(`INSERT INTO transcode_nodes (id, roles, cores, slots, start_cores, seen_at, output_version, memory_budget, scratch_budget, class_cores)
			VALUES ('cpu-720-peer', 'worker', 3.09, 3, 3.09, now() + interval '1 hour', $1, 8589934592, 8589934592, '{"live-tonemap-4k": 3.09}'::jsonb)`, spec.OutputVersion)
		fb := deploy.delivered(map[string]any{"titleId": titleID, "device": sdrDevice})
		if fb.RenditionID != "re-encoded-1280x720" {
			t.Fatalf("GPU soft-tonemap fallback renditionId = %q, want re-encoded-1280x720", fb.RenditionID)
		}
		if n := deploy.count(`SELECT count(*) FROM prepared_renditions
			WHERE spec_hash = $1 AND evicted_at IS NULL AND attempts = 0 AND error IS NULL AND kept_at > now() - interval '1 minute'`, prepHash); n != 1 {
			t.Fatal("CPU 720p fallback from GPU soft-tonemap did not clear evicted 1080p tombstone")
		}
		if n := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid
			AND COALESCE(COALESCE(plan->'streams'->'v', plan->'streams'->'p')->'spec'->>'Encoder', '') = ''`, fb.ID); n != 1 {
			t.Fatal("expected fallback playback to commit on CPU libx264 (empty Encoder)")
		}
		deploy.end(deploy.credential, fb.ID)
	})

	t.Run("saturated GPU without prepared 1080p or capable CPU preserves machines-busy", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Sable Cove (2020).mp4": hdr4k(t, "pq", 4),
		}, withOptions(rigOptions{workerCores: 4, maxProcs: 4}))
		titleID := deploy.filmID("Sable Cove")
		sdrDevice := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))

		deploy.sql(`UPDATE transcode_nodes SET cores = 3.4, slots = 4, start_cores = 3.4,
			memory_budget = 8589934592, scratch_budget = 8589934592,
			gpu_decode_profiles = '{h264,hevc10}',
			class_cores = '{"live-tonemap-4k": 3.4, "rehearsal": 0.59, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb
			WHERE roles = 'worker'`)
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost, memory, scratch)
			SELECT 'sat-gpu-' || g, '{"Encoder":"h264_vaapi","EncodeEntrypoint":"full","EncodeRC":"vbr","GPUVPPScale":true,"GPUToneMap":true,"SourceHeight":2160,"Height":1080,"ToneMap":"smpte2084"}',
				'sat-owner-' || g, 0, 0, 'running', id, now() + interval '1 hour', $1, 1.0, 0, 0
			FROM transcode_nodes, generate_series(1, 2) g WHERE roles = 'worker'`, spec.OutputVersion)

		got := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": sdrDevice})
		wantRefused(t, "saturated GPU without prepared 1080p", got, http.StatusServiceUnavailable, "machines-busy", "retry")
		wantRetryAfter(t, "saturated GPU without prepared 1080p", got)
	})
}

//go:build integration

package playback_test

import (
	"net/http"
	"testing"
)

func TestPlaySelectsGPUEncodeAndFallsBackCleanly(t *testing.T) {
	deploy := started(t, map[string][]byte{"Harbor Fog (2019).mp4": hdr4k(t, "pq", 2)},
		withOptions(rigOptions{workerCores: 4}))
	titleID := deploy.filmID("Harbor Fog")

	// Simulate an Intel UHD 630 node whose CPU zscale rehearsal reads 0.59x:
	// without GPU encode flags, Play refuses machines-too-slow.
	deploy.sql(`UPDATE transcode_nodes SET cores = 3.4, slots = 4, start_cores = 3.4, memory_budget = 8589934592, scratch_budget = 8589934592,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 3.4, "rehearsal": 0.59}'::jsonb WHERE roles = 'worker'`)
	got := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()})
	wantRefused(t, "CPU-only 0.59x worker", got, http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")

	// Advertise verified full GPU encode (h264_vaapi Full VBR + scale_vaapi + tonemap_vaapi):
	// Play now admits 4K HDR -> 1080p SDR on the exact same node with the GPU encoder family.
	deploy.sql(`UPDATE transcode_nodes SET
		class_cores = '{"live-tonemap-4k": 3.4, "rehearsal": 0.59, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_rc_cbr": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb
		WHERE roles = 'worker'`)
	okPlay := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()})
	if okPlay.status != http.StatusCreated {
		t.Fatalf("full GPU 4K HDR Play returned %d: %s", okPlay.status, okPlay.body)
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks
		WHERE title_id = $1::uuid
		  AND plan->'streams'->COALESCE(NULLIF(plan->>'activeStream', ''), 'p')->'spec'->>'Encoder' = 'h264_vaapi'
		  AND plan->'streams'->COALESCE(NULLIF(plan->>'activeStream', ''), 'p')->'spec'->>'EncodeRC' = 'vbr'
		  AND COALESCE((plan->'streams'->COALESCE(NULLIF(plan->>'activeStream', ''), 'p')->'spec'->>'GPUVPPScale')::boolean, false)
		  AND COALESCE((plan->'streams'->COALESCE(NULLIF(plan->>'activeStream', ''), 'p')->'spec'->>'GPUToneMap')::boolean, false)`, titleID); n != 1 {
		t.Fatalf("expected 1 playback with full VBR GPU h264_vaapi spec, got %d", n)
	}

	// CQP-only node on capped Play MUST fall back to CPU (never silently relax maxBitrate).
	deploy.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4, start_cores = 4,
		class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_lp": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1}'::jsonb
		WHERE roles = 'worker'`)
	capped := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser(), "maxBitrate": 6_000_000})
	if capped.status != http.StatusCreated {
		t.Fatalf("capped Play on CQP-only worker returned %d: %s", capped.status, capped.body)
	}
	if n := deploy.count(`SELECT count(*) FROM (
		SELECT COALESCE(plan->'streams'->COALESCE(NULLIF(plan->>'activeStream', ''), 'p')->'spec'->>'Encoder', '') AS enc
		FROM playbacks WHERE title_id = $1::uuid ORDER BY started_at DESC LIMIT 1
	) latest WHERE enc = ''`, titleID); n != 1 {
		t.Fatalf("expected capped Play on CQP-only worker to use CPU libx264 (empty Encoder)")
	}

	// Missing mastering display metadata SEI: a failed GPU job (fault IS NULL,
	// again=false, no copy_failures row) causes subsequent Play to fall back
	// cleanly to CPU libx264 without poisoning the healthy GPU node.
	deploy.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4, start_cores = 4,
		class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb
		WHERE roles = 'worker'`)
	deploy.sql(`UPDATE transcode_jobs SET state = 'failed', fault = NULL, again = false,
		error = 'tonemap_vaapi requires mastering display metadata missing from this source', ended_at = now()
		WHERE spec->>'Encoder' = 'h264_vaapi'`)
	fbPlay := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()})
	if fbPlay.status != http.StatusCreated {
		t.Fatalf("Play after missing mastering display failure returned %d: %s", fbPlay.status, fbPlay.body)
	}
	if n := deploy.count(`SELECT count(*) FROM (
		SELECT COALESCE(plan->'streams'->COALESCE(NULLIF(plan->>'activeStream', ''), 'p')->'spec'->>'Encoder', '') AS enc
		FROM playbacks WHERE title_id = $1::uuid ORDER BY started_at DESC LIMIT 1
	) latest WHERE enc = ''`, titleID); n != 1 {
		t.Fatalf("expected Play after missing mastering display failure to fall back to CPU libx264")
	}
}

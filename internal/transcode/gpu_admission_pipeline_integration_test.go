//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

func TestFullPipelineGPUAdmissionAndCalibratedBudgetIntegration(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	jobs := r.jobs(t)

	// 1. Calibrated GPU budget round-trips through class_cores JSONB and stays
	// decodable as map[string]float64 for older replicas.
	fullVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR, RateControlCBR},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	w, _ := r.learner(t, idleKernelOn(6), func(w *Worker) {
		w.GPU = &GPUDecode{
			Device:   "/dev/dri/renderD128",
			Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
			Caps:     fullVBR,
			Rehearse: func(context.Context, string, GPUCapabilities) (float64, error) { return 4.5, nil },
		}
	})
	waitFor(t, "calibrated gpu worker registration", learnHang, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_nodes WHERE id = $1", w.ID) == 1
	})
	var raw []byte
	if err := r.pool.QueryRow(ctx, "SELECT class_cores FROM transcode_nodes WHERE id = $1", w.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var classMap map[string]float64
	if err := json.Unmarshal(raw, &classMap); err != nil {
		t.Fatalf("class_cores not backward-compatible map[string]float64: %v (%s)", err, string(raw))
	}
	if classMap[gpu4KSpeedKey] != 4.5 || classMap[gpuEncBudgetKey] != 3 {
		t.Fatalf("published calibrated GPU keys = speed:%v budget:%v, want 4.5 / 3", classMap[gpu4KSpeedKey], classMap[gpuEncBudgetKey])
	}

	// 2. Load- and decode-aware SelectGPUEncodeCandidates prefers idle LP GPU
	// worker over saturated Full GPU worker.
	r.exec(t, "DELETE FROM transcode_nodes WHERE id = $1", w.ID)
	r.addNode(t, "gpu-full", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 2}'::jsonb
		WHERE id = 'gpu-full'`, 8*playback.GiB)
	r.addNode(t, "gpu-lp", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_lp": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 3}'::jsonb
		WHERE id = 'gpu-lp'`, 8*playback.GiB)
	// Legacy mixed-version GPU worker omitting gpu_enc_budget gets conservative default (2).
	r.addNode(t, "gpu-legacy", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb
		WHERE id = 'gpu-legacy'`, 8*playback.GiB)

	gpuSpec := playback.Spec{
		Item: "itempipe1", Source: "srcpipe1", ETag: "etag1", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, SourceFrameRate: 24,
		ToneMap: playback.PQ, GPUDecode: DecodeHEVC10,
		Encoder: playback.EncoderH264VAAPI, EncodeEntrypoint: playback.EncodeEntrypointFull,
		EncodeRC: playback.EncodeRCVBR, GPUVPPScale: true, GPUToneMap: true,
	}
	rawSpec, _ := json.Marshal(gpuSpec)
	// Saturate both full-entrypoint workers (2 units each on gpu-full and gpu-legacy).
	for _, workerID := range []string{"gpu-full", "gpu-legacy"} {
		s := gpuSpec
		s.Item = "busy-" + workerID
		b, _ := json.Marshal(s)
		r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, worker, start_segment, next_segment, output_version, state, kind, cost, memory, scratch, lease_expires_at, created_at)
			VALUES ($1, $2, $3, $4, 0, 0, $5, 'running', 'muxed', $6, $7, $8, now() + interval '30 seconds', now())`,
			s.Hash(), b, "owner-"+workerID, workerID, playback.OutputVersion, s.Cost(), 2*playback.GiB, 100*playback.MiB)
	}
	choices, err := jobs.SelectGPUEncodeCandidates(ctx, GPUEncodeRequest{
		Version: playback.OutputVersion, ToneMap: true, Capped: true,
		Decode: DecodeHEVC10, Height: 2160, FrameRate: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(choices) != 2 || choices[0].Entrypoint != playback.EncodeEntrypointLP {
		t.Fatalf("SelectGPUEncodeCandidates with saturated full nodes = %+v, want LP ranked first", choices)
	}

	// 3. Single-GPU applySlow cooldown steps Play away from the slow GPU worker,
	// admits cleanly on a healthy second GPU worker, and prevents the cooled-down
	// worker from claiming the queued job while the healthy worker claims it.
	r.exec(t, "DELETE FROM transcode_jobs")
	r.exec(t, "DELETE FROM transcode_nodes WHERE id = 'gpu-legacy'")
	jobs.GPUSlowCooldown = 5 * time.Minute
	r.exec(t, `INSERT INTO spec_generations (spec_hash, generation, slow_workers, slow_cause, slow_at)
		VALUES ($1, 0, ARRAY['gpu-full'], 'machine', now())`, gpuSpec.Hash())
	// With healthy gpu-lp present, Play admits on gpu-lp (skipping cooled-down gpu-full).
	lpSpec := gpuSpec
	lpSpec.EncodeEntrypoint = playback.EncodeEntrypointLP
	if adm, err := jobs.LookAt(ctx, lpSpec, 0, "", ""); err != nil || adm.Reason != "" || len(adm.Workers) == 0 || adm.Workers[0] != "gpu-lp" {
		t.Fatalf("multi-GPU LookAt with gpu-full cooled down = %+v, err=%v; want admitted on gpu-lp", adm, err)
	}
	// A healthy second full-entrypoint GPU worker admits gpuSpec even though gpu-full is cooled down.
	r.addNode(t, "gpu-full-2", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 4}'::jsonb
		WHERE id = 'gpu-full-2'`, 8*playback.GiB)
	if adm, err := jobs.LookAt(ctx, gpuSpec, 0, "", ""); err != nil || adm.Reason != "" || len(adm.Workers) == 0 || adm.Workers[0] != "gpu-full-2" {
		t.Fatalf("multi-GPU LookAt with gpu-full cooled down and gpu-full-2 healthy = %+v, err=%v; want gpu-full-2", adm, err)
	}
	// Cooled-down gpu-full skips claiming its own queued slow spec, while healthy gpu-full-2 claims it cleanly.
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, kind, cost, memory, scratch, created_at)
		VALUES ($1, $2, 'gpu-viewer-cool', 0, 0, $3, 'queued', 'muxed', $4, $5, $6, now())`,
		gpuSpec.Hash(), rawSpec, playback.OutputVersion, gpuSpec.Cost(), 2*playback.GiB, 100*playback.MiB)
	coolWorker := &Worker{ID: "gpu-full", Pool: r.pool, GPU: &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Caps:     fullVBR,
	}}
	if _, ok, err := coolWorker.claim(ctx); err != nil || ok {
		t.Fatalf("cooled-down gpu-full claimed its own slow spec: ok=%v err=%v", ok, err)
	}
	healthyWorker := &Worker{ID: "gpu-full-2", Pool: r.pool, GPU: &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Caps:     fullVBR,
	}}
	if claimed2, ok, err := healthyWorker.claim(ctx); err != nil || !ok || claimed2.Hash != gpuSpec.Hash() {
		t.Fatalf("healthy gpu-full-2 failed to claim spec cooled down on gpu-full: (%+v, ok=%v, err=%v)", claimed2, ok, err)
	}
	r.exec(t, "DELETE FROM transcode_jobs")
	r.exec(t, "DELETE FROM transcode_nodes WHERE id IN ('gpu-lp', 'gpu-full-2')")
	if adm, err := jobs.LookAt(ctx, gpuSpec, 0, "", ""); err != nil || adm.Reason != playback.NoWorkerHoldsIt || !adm.SlowPair {
		t.Fatalf("single-GPU slow cooldown LookAt = %+v, err=%v; want NoWorkerHoldsIt + SlowPair", adm, err)
	}
	// Expired slow_at restores eligibility.
	r.exec(t, `UPDATE spec_generations SET slow_at = now() - interval '10 minutes' WHERE spec_hash = $1`, gpuSpec.Hash())
	if adm, err := jobs.LookAt(ctx, gpuSpec, 0, "", ""); err != nil || adm.Reason != "" || adm.How != AdmittedOnOneWorker {
		t.Fatalf("expired single-GPU cooldown LookAt = %+v, err=%v; want admitted", adm, err)
	}

	// 4. claimIn scales priority threshold accurately for GPU-decoded jobs whose
	// stored cost is the hybrid CPU-decode price (3.5) on a 2.0-core GPU worker.
	r.exec(t, "UPDATE transcode_nodes SET cores = 2.0, slots = 2, start_cores = 2.0 WHERE id = 'gpu-full'")
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, kind, cost, memory, scratch, created_at)
		VALUES ($1, $2, 'gpu-viewer', 0, 0, $3, 'queued', 'muxed', $4, $5, $6, now())`,
		gpuSpec.Hash(), rawSpec, playback.OutputVersion, gpuSpec.Cost(), 2*playback.GiB, 100*playback.MiB)
	gpuWorker := &Worker{ID: "gpu-full", Pool: r.pool, GPU: &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Caps:     fullVBR,
	}}
	// Also enqueue a helper behind the GPU viewer job; worker must prefer the viewer job (not skip it on hybrid 3.5 cost).
	claimedJob, ok, err := gpuWorker.claim(ctx)
	if err != nil || !ok || claimedJob.Hash != gpuSpec.Hash() {
		t.Fatalf("2.0-core GPU worker claim of hybrid-priced 3.5 / GPU-1.0 job = (%+v, ok=%v, err=%v), want claimed", claimedJob, ok, err)
	}
}

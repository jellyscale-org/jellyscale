//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
)

func TestGPUEncodeAdmissionClaimAndIsolation(t *testing.T) {
	r := newRig(t, nil)

	// Simulated Intel i5-8500T UHD 630 node:
	// - CPU zscale rehearsal reads 0.59x (< 1.0x -> refuses CPU 4K HDR)
	// - Advertises verified full EncSlice VBR/CBR/CQP + scale_vaapi + tonemap_vaapi
	// - Enough memory (8 GiB) to hold 2 concurrent 4K HDR streams.
	r.addNode(t, "uhd630", 3.4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 3.4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 3.4, "rehearsal": 0.59, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_rc_cbr": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 4}'::jsonb
		WHERE id = 'uhd630'`, 8*playback.GiB)

	jobs := r.jobs(t)

	// Capped 4K HDR selects full GPU VBR + scale_vaapi + tonemap_vaapi.
	choice, err := jobs.SelectGPUEncode(context.Background(), playback.OutputVersion, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if choice.Encoder != playback.EncoderH264VAAPI || choice.RCMode != playback.EncodeRCVBR || !choice.VPPScale || !choice.VPPToneMap {
		t.Fatalf("SelectGPUEncode(hdr, capped) = %+v, want full VBR GPU pipeline", choice)
	}

	cpuSpec := playback.Spec{
		Item: "itemgpu", Source: "srcgpu", ETag: "etag1", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		GPUDecode: DecodeHEVC10,
	}
	gpuSpec := cpuSpec
	gpuSpec.Encoder = choice.Encoder
	gpuSpec.EncodeRC = choice.RCMode
	gpuSpec.GPUVPPScale = choice.VPPScale
	gpuSpec.GPUToneMap = choice.VPPToneMap

	if gpuSpec.Hash() == cpuSpec.Hash() {
		t.Fatal("GPU and CPU specs must never share a hash")
	}

	// CPU 4K HDR is refused machines-too-slow (NoWorkerHoldsIt) by the 0.59x CPU rehearsal.
	cpuAdm, err := jobs.LookAt(context.Background(), cpuSpec, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if cpuAdm.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("CPU 4K HDR admission = %+v, want NoWorkerHoldsIt", cpuAdm)
	}

	// Full GPU 4K HDR is admitted one_worker at cost 1.0 despite CPU rehearsal 0.59x.
	adm1, err := jobs.Reserve(context.Background(), Reservation{
		Spec: gpuSpec, Start: 0, Segments: 10,
	}, nil)
	if err != nil || adm1.Reason != "" || adm1.How != AdmittedOnOneWorker || adm1.Cost != 1.0 {
		t.Fatalf("1st full GPU 4K HDR Reserve = %+v, err=%v", adm1, err)
	}

	// Mark the first job running on uhd630 (2/4 GPU units used).
	r.exec(t, `UPDATE transcode_jobs SET state = 'running', reserved = false, worker = 'uhd630', lease_expires_at = now() + interval '30 seconds' WHERE id = $1`, adm1.JobID)

	// A second distinct 4K HDR GPU spec is also admitted (4/4 GPU units used).
	gpuSpec2 := gpuSpec
	gpuSpec2.Item = "itemgpu2"
	adm2, err := jobs.Reserve(context.Background(), Reservation{
		Spec: gpuSpec2, Start: 0, Segments: 10,
	}, nil)
	if err != nil || adm2.Reason != "" || adm2.How != AdmittedOnOneWorker {
		t.Fatalf("2nd full GPU 4K HDR Reserve = %+v, err=%v", adm2, err)
	}
	r.exec(t, `UPDATE transcode_jobs SET state = 'running', reserved = false, worker = 'uhd630', lease_expires_at = now() + interval '30 seconds' WHERE id = $1`, adm2.JobID)

	// A third distinct 4K HDR GPU spec hits the session budget (machines-busy, NOT machines-too-slow).
	gpuSpec3 := gpuSpec
	gpuSpec3.Item = "itemgpu3"
	adm3, err := jobs.LookAt(context.Background(), gpuSpec3, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if adm3.Reason != playback.NoWorkerWithFreeCores || !strings.Contains(adm3.Text, "hardware encode session budget") {
		t.Fatalf("3rd full GPU 4K HDR LookAt = %+v, want NoWorkerWithFreeCores (session budget)", adm3)
	}

	// Distinct Spec.Hash isolation: GPU job row and CPU spec hash never collide.
	if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1", cpuSpec.Hash()); got != 0 {
		t.Fatalf("found %d jobs under CPU spec hash, want 0", got)
	}
	if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1", gpuSpec.Hash()); got != 1 {
		t.Fatalf("found %d jobs under GPU spec hash, want 1", got)
	}
}

func TestGPUEncodeCQPOnlyAndRollingUpgradeHashMismatch(t *testing.T) {
	r := newRig(t, nil)

	// CQP-only LP worker (e.g. Intel free driver / no HuC).
	r.addNode(t, "cqp-only", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264}',
		class_cores = '{"live-sdr-hd": 4, "gpu_enc_h264_vaapi_lp": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1}'::jsonb
		WHERE id = 'cqp-only'`, 8*playback.GiB)

	jobs := r.jobs(t)

	// Capped play MUST fall back to CPU (never CQP-only).
	if got, err := jobs.SelectGPUEncode(context.Background(), playback.OutputVersion, false, true); err != nil || got.Encoder != "" {
		t.Fatalf("SelectGPUEncode(sdr, capped) on CQP-only = %+v, err=%v; want CPU fallback", got, err)
	}
	// Uncapped play MAY select CQP-only when qualified.
	uncapped, err := jobs.SelectGPUEncode(context.Background(), playback.OutputVersion, false, false)
	if err != nil || uncapped.Encoder != playback.EncoderH264VAAPI || uncapped.RCMode != playback.EncodeRCCQP {
		t.Fatalf("SelectGPUEncode(sdr, uncapped) on CQP-only = %+v, err=%v; want h264_vaapi cqp", uncapped, err)
	}

	// Direct Reserve of VBR-capped GPU spec on CQP-only cluster is refused.
	vbrSpec := playback.Spec{
		Item: "itemrc", Source: "srcrc", ETag: "etag1", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "h264", SourceHeight: 1080,
		Encoder: playback.EncoderH264VAAPI, EncodeRC: playback.EncodeRCVBR, GPUVPPScale: true,
	}
	if adm, err := jobs.LookAt(context.Background(), vbrSpec, 0, "", ""); err != nil || adm.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("VBR GPU spec on CQP-only node = %+v, err=%v; want NoWorkerHoldsIt", adm, err)
	}

	// Uncapped CQP GPU spec is admitted on CQP-only LP node.
	cqpSpec := vbrSpec
	cqpSpec.EncodeEntrypoint = playback.EncodeEntrypointLP
	cqpSpec.EncodeRC = playback.EncodeRCCQP
	if adm, err := jobs.LookAt(context.Background(), cqpSpec, 0, "", ""); err != nil || adm.Reason != "" || adm.How != AdmittedOnOneWorker {
		t.Fatalf("uncapped CQP GPU spec on CQP-only node = %+v, err=%v; want admitted", adm, err)
	}

	// Worker claim check: CQP-only worker refuses to claim a VBR GPU job and
	// claims the CQP GPU job.
	vbrJSON, _ := json.Marshal(vbrSpec)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, kind, cost, memory, scratch, created_at)
		VALUES ($1, $2, 'owner-vbr', 0, 0, $3, 'queued', 'muxed', $4, $5, $6, now())`,
		vbrSpec.Hash(), vbrJSON, playback.OutputVersion, vbrSpec.Cost(), 850*playback.MiB, 100*playback.MiB)
	w := &Worker{ID: "cqp-only", Pool: r.pool, GPU: &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true},
		Caps: GPUCapabilities{
			EncodeFamily: encodeFamilyH264VAAPI,
			Entrypoint:   EntrypointEncSliceLP,
			RateControl:  []RateControlMode{RateControlCQP},
			VPPScale:     true,
		},
	}}
	if _, ok, err := w.claim(context.Background()); err != nil || ok {
		t.Fatalf("CQP-only worker claimed VBR job: ok=%v err=%v", ok, err)
	}

	// Rolling-upgrade safety: simulating an older worker's hash check
	// (CPU spec JSON hash without GPU fields != stored GPU spec hash).
	cpuDecoded := vbrSpec
	cpuDecoded.Encoder, cpuDecoded.EncodeRC = "", ""
	cpuDecoded.GPUVPPScale, cpuDecoded.GPUToneMap = false, false
	if cpuDecoded.Hash() == vbrSpec.Hash() {
		t.Fatal("older worker without GPU fields must detect HashMismatch on GPU-encoded job")
	}

	// Prepared 1080p rendition stays CPU libx264 (never GPU-encoded).
	found := collection.Copy{
		ID: "copy1", Token: "tok1", Container: "mkv", Size: 1000,
		Reading: media.Reading{
			Picture: &media.Picture{
				Codec: "hevc", Width: 3840, Height: 2160,
				Transfer: playback.PQ, FrameRate: 24,
			},
			Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Default: true}},
		},
	}
	prep, ok := PreparedSpec("ver1", found, 120*10_000_000, true)
	if !ok {
		t.Fatal("expected 4K HDR copy to be eligible for prepared 1080p")
	}
	if prep.Encoder != "" || prep.EncodeRC != "" || prep.GPUVPPScale || prep.GPUToneMap {
		t.Fatalf("prepared 1080p spec must remain CPU libx264, got %+v", prep)
	}
}

func TestGPUEncodeEntrypointIsolationAndCPUWorkerNotStarved(t *testing.T) {
	r := newRig(t, nil)

	// One full EncSlice VBR worker, one EncSliceLP VBR worker, and one CPU-only worker.
	r.addNode(t, "gpu-full", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb
		WHERE id = 'gpu-full'`, 8*playback.GiB)
	r.addNode(t, "gpu-lp", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_lp": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb
		WHERE id = 'gpu-lp'`, 8*playback.GiB)
	r.addNode(t, "cpu-only", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{}',
		class_cores = '{"live-tonemap-4k": 4}'::jsonb
		WHERE id = 'cpu-only'`, 8*playback.GiB)

	fullGPU := playback.Spec{
		Item: "itemep", Source: "srcep", ETag: "etag1", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		Encoder: playback.EncoderH264VAAPI, EncodeEntrypoint: playback.EncodeEntrypointFull,
		EncodeRC: playback.EncodeRCVBR, GPUVPPScale: true, GPUToneMap: true,
	}
	fullJSON, _ := json.Marshal(fullGPU)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, kind, cost, memory, scratch, created_at)
		VALUES ($1, $2, 'owner-full', 0, 0, $3, 'queued', 'muxed', $4, $5, $6, now())`,
		fullGPU.Hash(), fullJSON, playback.OutputVersion, fullGPU.Cost(), 1900*playback.MiB, 100*playback.MiB)

	// EncSliceLP worker must NOT claim a full EncSlice job (different reorderFrames / init.mp4).
	lpWorker := &Worker{ID: "gpu-lp", Pool: r.pool, GPU: &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Caps: GPUCapabilities{
			EncodeFamily: encodeFamilyH264VAAPI,
			Entrypoint:   EntrypointEncSliceLP,
			RateControl:  []RateControlMode{RateControlVBR},
			VPPScale:     true,
			VPPToneMap:   true,
		},
	}}
	if _, ok, err := lpWorker.claim(context.Background()); err != nil || ok {
		t.Fatalf("EncSliceLP worker claimed EncSlice full job: ok=%v err=%v", ok, err)
	}

	// Queue an audio job, a CPU helper job, and a prepare job beside the queued GPU viewer job.
	audioSpec := playback.Spec{
		Item: "itema", Source: "srca", ETag: "etaga", AudioIndex: 1,
		AudioBitrate: 192_000, AudioOnly: true, AudioLayout: "layout-1",
	}
	audioJSON, _ := json.Marshal(audioSpec)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, kind, cost, memory, scratch, created_at)
		VALUES ($1, $2, 'owner-audio', 0, 0, $3, 'queued', 'audio', $4, $5, $6, now())`,
		audioSpec.Hash(), audioJSON, playback.OutputVersion, 0.05, 100*playback.MiB, 10*playback.MiB)

	cpuHelperSpec := playback.Spec{
		Item: "itemh", Source: "srch", ETag: "etagh", AudioIndex: 1,
		VideoBitrate: 6_000_000, AudioBitrate: 192_000,
		Width: 1280, Height: 720, Level: 31,
		SourceCodec: "h264", SourceHeight: 1080,
	}
	cpuHelperJSON, _ := json.Marshal(cpuHelperSpec)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, output_version, state, kind, cost, memory, scratch, created_at)
		VALUES ($1, $2, 'owner-helper', 4, 4, true, $3, 'queued', 'muxed', $4, $5, $6, now())`,
		cpuHelperSpec.Hash(), cpuHelperJSON, playback.OutputVersion, cpuHelperSpec.Cost(), 850*playback.MiB, 100*playback.MiB)

	prepSpec := cpuHelperSpec
	prepSpec.Prepared = true
	prepJSON, _ := json.Marshal(prepSpec)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, prepare, output_version, state, kind, cost, memory, scratch, created_at)
		VALUES ($1, $2, 'owner-prep', 0, 0, true, true, $3, 'queued', 'muxed', $4, $5, $6, now())`,
		prepSpec.Hash(), prepJSON, playback.OutputVersion, prepSpec.Cost(), 850*playback.MiB, 100*playback.MiB)

	// Idle CPU-only worker MUST NOT starve behind the queued GPU viewer job:
	// it must claim the audio job, CPU helper, and prepare job in priority order.
	cpuWorker := &Worker{ID: "cpu-only", Pool: r.pool}
	first, ok, err := cpuWorker.claim(context.Background())
	if err != nil || !ok || first.Kind != jobKindAudio {
		t.Fatalf("CPU-only worker 1st claim = %+v ok=%v err=%v, want audio job", first, ok, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done', ended_at = now() WHERE id = $1", first.ID)

	second, ok, err := cpuWorker.claim(context.Background())
	if err != nil || !ok || !second.Helper || second.Prepare {
		t.Fatalf("CPU-only worker 2nd claim = %+v ok=%v err=%v, want CPU helper", second, ok, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done', ended_at = now() WHERE id = $1", second.ID)

	third, ok, err := cpuWorker.claim(context.Background())
	if err != nil || !ok || !third.Prepare {
		t.Fatalf("CPU-only worker 3rd claim = %+v ok=%v err=%v, want prepare job", third, ok, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done', ended_at = now() WHERE id = $1", third.ID)

	// Full EncSlice GPU worker DOES claim the queued full EncSlice job.
	fullWorker := &Worker{ID: "gpu-full", Pool: r.pool, GPU: &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Caps: GPUCapabilities{
			EncodeFamily: encodeFamilyH264VAAPI,
			Entrypoint:   EntrypointEncSlice,
			RateControl:  []RateControlMode{RateControlVBR},
			VPPScale:     true,
			VPPToneMap:   true,
		},
	}}
	gotFull, ok, err := fullWorker.claim(context.Background())
	if err != nil || !ok || gotFull.Hash != fullGPU.Hash() {
		t.Fatalf("full EncSlice worker claim = %+v ok=%v err=%v, want full GPU job", gotFull, ok, err)
	}
}

func TestGPUEncodeQVBRMixedVersionSelectionAndClaimIsolation(t *testing.T) {
	r := newRig(t, nil)

	// Mixed cluster:
	// - qvbr-node: upgraded worker advertising gpu_rc_qvbr + gpu_rc_vbr
	// - vbr-node: older worker advertising only gpu_rc_vbr
	r.addNode(t, "qvbr-node", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 4, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_qvbr": 1, "gpu_rc_vbr": 1, "gpu_rc_cbr": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 4}'::jsonb
		WHERE id = 'qvbr-node'`, 8*playback.GiB)
	r.addNode(t, "vbr-node", 8, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 8, memory_budget = $1, scratch_budget = $1,
		gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-tonemap-4k": 8, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_rc_cbr": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 4}'::jsonb
		WHERE id = 'vbr-node'`, 8*playback.GiB)

	jobs := r.jobs(t)
	for _, capped := range []bool{false, true} {
		choice, err := jobs.SelectGPUEncode(context.Background(), playback.OutputVersion, true, capped)
		if err != nil {
			t.Fatal(err)
		}
		if choice.RCMode != playback.EncodeRCQVBR || !choice.VPPScale || !choice.VPPToneMap {
			t.Fatalf("SelectGPUEncode(capped=%t) = %+v, want qvbr full pipeline", capped, choice)
		}
	}

	qvbrSpec := playback.Spec{
		Item: "itemqvbr", Source: "srcqvbr", ETag: "etag1", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		GPUDecode: DecodeHEVC10,
		Encoder:   playback.EncoderH264VAAPI, EncodeEntrypoint: playback.EncodeEntrypointFull,
		EncodeRC: playback.EncodeRCQVBR, GPUVPPScale: true, GPUToneMap: true,
	}
	vbrSpec := qvbrSpec
	vbrSpec.EncodeRC = playback.EncodeRCVBR
	if qvbrSpec.Hash() == vbrSpec.Hash() {
		t.Fatal("qvbr and vbr specs must never share a hash")
	}

	qvbrJSON, _ := json.Marshal(qvbrSpec)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, kind, cost, memory, scratch, created_at)
		VALUES ($1, $2, 'owner-qvbr', 0, 0, $3, 'queued', 'muxed', $4, $5, $6, now())`,
		qvbrSpec.Hash(), qvbrJSON, playback.OutputVersion, qvbrSpec.Cost(), 1900*playback.MiB, 100*playback.MiB)

	// Older VBR-only worker must NOT claim a queued QVBR job.
	vbrWorker := &Worker{ID: "vbr-node", Pool: r.pool, GPU: &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Caps: GPUCapabilities{
			EncodeFamily: encodeFamilyH264VAAPI,
			Entrypoint:   EntrypointEncSlice,
			RateControl:  []RateControlMode{RateControlVBR, RateControlCBR, RateControlCQP},
			VPPScale:     true,
			VPPToneMap:   true,
		},
	}}
	if _, ok, err := vbrWorker.claim(context.Background()); err != nil || ok {
		t.Fatalf("VBR-only worker claimed QVBR job: ok=%v err=%v", ok, err)
	}

	// Upgraded QVBR worker claims the queued QVBR job.
	qvbrWorker := &Worker{ID: "qvbr-node", Pool: r.pool, GPU: &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Caps: GPUCapabilities{
			EncodeFamily: encodeFamilyH264VAAPI,
			Entrypoint:   EntrypointEncSlice,
			RateControl:  []RateControlMode{RateControlQVBR, RateControlVBR, RateControlCBR, RateControlCQP},
			VPPScale:     true,
			VPPToneMap:   true,
		},
	}}
	got, ok, err := qvbrWorker.claim(context.Background())
	if err != nil || !ok || got.Hash != qvbrSpec.Hash() {
		t.Fatalf("QVBR worker claim = %+v ok=%v err=%v, want QVBR job", got, ok, err)
	}
}

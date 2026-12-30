//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	playback "jellyscale/internal/spec"
)

func TestGPUCapabilitiesRoundTripAndMixedClusterPlacement(t *testing.T) {
	r := newRig(t, nil)

	// Register a real worker with verified CQP-only LP encode capabilities and
	// confirm class_cores round-trips cleanly while remaining decodable as
	// map[string]float64 for older replicas.
	cqpCaps := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSliceLP,
		RateControl:  []RateControlMode{RateControlCQP},
		VPPScale:     true,
	}
	w, _ := r.learner(t, idleKernelOn(8), func(w *Worker) {
		w.GPU = &GPUDecode{
			Device:   "/dev/dri/renderD128",
			Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
			Caps:     cqpCaps,
		}
	})
	waitFor(t, "cqp worker registration", learnHang, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_nodes WHERE id = $1", w.ID) == 1
	})

	var raw []byte
	if err := r.pool.QueryRow(context.Background(), "SELECT class_cores FROM transcode_nodes WHERE id = $1", w.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var classMap map[string]float64
	if err := json.Unmarshal(raw, &classMap); err != nil {
		t.Fatalf("class_cores is not backward-compatible map[string]float64: %v (%s)", err, string(raw))
	}
	roundTripped := gpuCapabilitiesFromClasses(classMap)
	if !roundTripped.IsCQPOnly() || roundTripped.SupportsBitrateControl() || roundTripped.Entrypoint != EntrypointEncSliceLP || !roundTripped.VPPScale || roundTripped.VPPToneMap {
		t.Fatalf("round-tripped caps mismatch: %+v (raw=%s)", roundTripped, string(raw))
	}
	for _, class := range playback.CapacityClasses() {
		if classMap[class] <= 0 {
			t.Errorf("missing capacity class %q in %v", class, classMap)
		}
	}

	// Atomically replacing gpu_* via publishGPUProfiles preserves capacity ratings.
	w.GPU.mu.Lock()
	w.GPU.Caps = GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR, RateControlCBR, RateControlCQP},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	w.GPU.mu.Unlock()
	if err := w.publishGPUProfiles(context.Background(), r.pool); err != nil {
		t.Fatalf("publishGPUProfiles failed: %v", err)
	}
	if err := r.pool.QueryRow(context.Background(), "SELECT class_cores FROM transcode_nodes WHERE id = $1", w.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	classMap = nil
	if err := json.Unmarshal(raw, &classMap); err != nil {
		t.Fatal(err)
	}
	updated := gpuCapabilitiesFromClasses(classMap)
	if !updated.SupportsBitrateControl() || updated.IsCQPOnly() || !updated.VPPToneMap {
		t.Fatalf("publishGPUProfiles did not replace gpu_* flags cleanly: %+v", updated)
	}
	for _, class := range playback.CapacityClasses() {
		if classMap[class] <= 0 {
			t.Errorf("publishGPUProfiles clobbered capacity class %q: %v", class, classMap)
		}
	}

	// Mixed cluster loaded through readNodes + readCapacity:
	// - cqp-only has 8 cores (no VBR/CBR, no tonemap_vaapi)
	// - vbr-full has 4 cores (full EncSlice VBR/CBR/CQP + both VPP filters)
	// - old-pod has 6 cores (no gpu_* keys in class_cores, decode h264 only)
	r.exec(t, "DELETE FROM transcode_nodes WHERE id = $1", w.ID)
	r.addNode(t, "cqp-only", 8, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 8, gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-sdr-hd": 8, "gpu_enc_h264_vaapi_lp": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1}'::jsonb WHERE id = 'cqp-only'`)

	r.addNode(t, "vbr-full", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, gpu_decode_profiles = '{h264,hevc10}',
		class_cores = '{"live-sdr-hd": 4, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_rc_cbr": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1}'::jsonb WHERE id = 'vbr-full'`)

	r.addNode(t, "old-pod", 6, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 6, gpu_decode_profiles = '{h264}',
		class_cores = '{"live-sdr-hd": 6}'::jsonb WHERE id = 'old-pod'`)

	nodes, jobs, err := readCapacity(context.Background(), r.pool, capQuery{Filter: "true", Queue: queueTimeout, Reserve: reserveTimeout})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 3 {
		t.Fatalf("readCapacity returned %d nodes, want 3", len(nodes))
	}

	capped := capJob{
		Cost: 1.4, Memory: playback.GiB, Scratch: playback.GiB, Class: "live-sdr-hd",
		HWEncode: encodeFamilyH264VAAPI, BitrateCapped: true, RequireVPPScale: true,
	}
	if adm := judge(nodes, jobs, capped); adm.Reason != "" || !slices.Equal(adm.Workers, []string{"vbr-full"}) {
		t.Fatalf("capped HW encode in mixed cluster = %+v, want [vbr-full]", adm)
	}

	uncapped := capped
	uncapped.BitrateCapped = false
	if adm := judge(nodes, jobs, uncapped); adm.Reason != "" || !slices.Equal(adm.Workers, []string{"cqp-only"}) {
		t.Fatalf("uncapped HW encode in mixed cluster = %+v, want [cqp-only]", adm)
	}

	// Removing vbr-full leaves only cqp-only and old-pod: capped HW encode is refused.
	r.exec(t, "DELETE FROM transcode_nodes WHERE id = 'vbr-full'")
	nodes, jobs, err = readCapacity(context.Background(), r.pool, capQuery{Filter: "true", Queue: queueTimeout, Reserve: reserveTimeout})
	if err != nil {
		t.Fatal(err)
	}
	if adm := judge(nodes, jobs, capped); adm.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("capped HW encode without VBR/CBR node = %+v, want %s", adm, playback.NoWorkerHoldsIt)
	}

	// CQP-only node still accepts decode + CPU encode work.
	decodeCPU := capJob{
		Cost: 1.4, GPUCost: 1.246, RestartGPUCost: 1.4, Memory: playback.GiB, Scratch: playback.GiB,
		Class: "live-sdr-hd", Decode: DecodeH264,
	}
	if adm := judge(nodes, jobs, decodeCPU); adm.Reason != "" || !slices.Equal(adm.Workers, []string{"cqp-only"}) {
		t.Fatalf("decode+CPU encode without VBR/CBR node = %+v, want [cqp-only]", adm)
	}
}

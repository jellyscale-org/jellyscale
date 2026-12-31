package transcode

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

func TestHybridCPUDecodeVAAPIPricingAndRehearsalGuard(t *testing.T) {
	fullVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	// Worker with 3.4 cores and slow CPU tone-map rehearsal (0.59x), but
	// healthy hevc10 decode profile.
	uhdWithDecode := testGPUNode("uhd-dec", 3.4, fullVBR, map[string]float64{rehearsalKey: 0.59, gpuEncBudgetKey: 4})
	// Same worker during hevc10 decode cooldown (no hevc10 in GPU slice).
	uhdCooldown := uhdWithDecode
	uhdCooldown.GPU = []string{string(DecodeH264)}

	gpu4KHDR := playback.Spec{
		Item: "i", Source: "s", ETag: "e", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		GPUDecode: DecodeHEVC10,
		Encoder:   playback.EncoderH264VAAPI, EncodeRC: playback.EncodeRCVBR,
		GPUVPPScale: true, GPUToneMap: true,
	}
	job := mustCapOf(t, gpu4KHDR)
	if adm := judge([]capNode{uhdWithDecode}, nil, job); adm.Reason != "" || adm.Cost != 1.0 {
		t.Fatalf("full GPU 4K HDR with decode = %+v, want admitted at cost 1.0", adm)
	}
	// During decode cooldown, hybrid CPU-decode + VAAPI is priced at 3.5 cores
	// and does NOT bypass the rehearsal guard.
	if got := job.costFor(uhdCooldown); got != 3.5 {
		t.Fatalf("hybrid CPU-decode costFor = %v, want 3.5", got)
	}
	if _, ok := uhdCooldown.rehearsalAt(job, true); !ok {
		t.Fatal("hybrid CPU-decode + VAAPI must not bypass CPU rehearsal guard during decode cooldown")
	}
	if adm := judge([]capNode{uhdCooldown}, nil, job); adm.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("hybrid 4K HDR on 3.4-core worker during decode cooldown = %+v, want %s", adm, playback.NoWorkerHoldsIt)
	}
	// Even on a 4.0-core worker with no rehearsal restriction, hybrid AV1 4K
	// HDR costs 4.5 cores and is refused solo.
	av1 := gpu4KHDR
	av1.SourceCodec = "av1"
	av1.GPUDecode = ""
	av1Job := mustCapOf(t, av1)
	bigNoRehearsal := testGPUNode("big", 4.0, fullVBR, map[string]float64{gpuEncBudgetKey: 4})
	if adm := judge([]capNode{bigNoRehearsal}, nil, av1Job); adm.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("4K AV1 hybrid VAAPI on 4.0-core worker = %+v, want %s (cost 4.5)", adm, playback.NoWorkerHoldsIt)
	}
}

func TestCPULearningIsolationWithPureAndHybridGPUJobs(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	est := newCapacityEstimator(4.0, sourceAssumed, 10*time.Second, now)
	cpuJob := learnJob{Price: 1.4, Speed: 1.2, Age: 30 * time.Second, Class: "live-sdr-hd"}
	pureGPU := learnJob{Price: 1.0, Speed: 4.5, Age: 30 * time.Second, Provisional: true, GPUPure: true}
	hybridGPU := learnJob{Price: 3.5, Speed: 1.1, Age: 30 * time.Second, Provisional: true, GPUPure: false}

	// Pure GPU job is skipped like Copy/Audio so concurrent CPU job keeps teaching.
	if void := est.Observe(learnSample{
		At: now, Allotment: 4, Quota: true, Demand: 4,
		Jobs: []learnJob{cpuJob, pureGPU},
	}); void != "" {
		t.Fatalf("pure GPU job voided concurrent CPU learning sample: %q", void)
	}

	// Hybrid GPU job (CPU decode or SW tone-map) voids concurrent CPU samples.
	if void := est.Observe(learnSample{
		At: now.Add(3 * time.Second), Allotment: 4, Quota: true, Demand: 4,
		Jobs: []learnJob{cpuJob, hybridGPU},
	}); void != voidProvisional {
		t.Fatalf("hybrid GPU job void reason = %q, want %q", void, voidProvisional)
	}

	// Pure GPU job alone teaches nothing.
	if void := est.Observe(learnSample{
		At: now.Add(6 * time.Second), Allotment: 4, Quota: true, Demand: 0.2,
		Jobs: []learnJob{pureGPU},
	}); void != voidMixedLoad {
		t.Fatalf("pure GPU job alone void reason = %q, want %q", void, voidMixedLoad)
	}
}

func TestSelectGPUEncodeCandidatesLoadAndDecodeAware(t *testing.T) {
	fullVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	lpVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSliceLP,
		RateControl:  []RateControlMode{RateControlVBR},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	fullNode := testGPUNode("full", 4, fullVBR, map[string]float64{gpuEncBudgetKey: 2})
	lpNode := testGPUNode("lp", 4, lpVBR, map[string]float64{gpuEncBudgetKey: 4})

	// Running 4K GPU job saturates fullNode (2/2 units); idle LP node ranks first.
	busyFull := capJob{
		ID: 1, Worker: "full", Cost: 3.5, GPUCost: 1.0, RestartGPUCost: 1.0,
		Decode: DecodeHEVC10, HWEncode: playback.EncoderH264VAAPI,
		EncodeEntrypoint: playback.EncodeEntrypointFull, EncodeRC: playback.EncodeRCVBR,
		RequireVPPScale: true, RequireVPPToneMap: true, GPUEncUnits: 2,
		Memory: playback.GiB, Scratch: playback.GiB,
	}
	req := GPUEncodeRequest{
		ToneMap: true, Capped: true, Decode: DecodeHEVC10, Height: 2160, FrameRate: 24,
	}
	choices := selectGPUEncodeCandidatesFromState([]capNode{fullNode, lpNode}, []capJob{busyFull}, req)
	if len(choices) != 2 {
		t.Fatalf("got %d ranked GPU choices (%+v), want 2", len(choices), choices)
	}
	if choices[0].Entrypoint != playback.EncodeEntrypointLP || choices[1].Entrypoint != playback.EncodeEntrypointFull {
		t.Fatalf("ranked GPU choices = %+v, want [lp, full] when full is saturated", choices)
	}

	// Decode awareness: worker with hevc10 decode outranks worker whose hevc10 is cooled down.
	noDecodeFull := fullNode
	noDecodeFull.GPU = []string{string(DecodeH264)}
	noDecodeFull.Cores = 8
	choices = selectGPUEncodeCandidatesFromState([]capNode{noDecodeFull, lpNode}, nil, req)
	if len(choices) != 2 || choices[0].Entrypoint != playback.EncodeEntrypointLP {
		t.Fatalf("decode-aware ranking = %+v, want lp (with hevc10) ahead of full (without hevc10)", choices)
	}
}

func TestApplySlowSingleGPUWorkerCooldown(t *testing.T) {
	var jobs Jobs
	gpuNode := testGPUNode("gpu1", 4, GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR},
		VPPScale:     true,
		VPPToneMap:   true,
	}, map[string]float64{gpuEncBudgetKey: 4})
	adm := Admission{How: AdmittedOnOneWorker, Workers: []string{"gpu1"}, Cost: 1.0}

	active := slowRow{workers: []string{"gpu1"}, cause: "machine", machineActive: true}
	if got := jobs.applySlow(context.Background(), active, "spec-gpu", adm, true); got.Reason != playback.NoWorkerHoldsIt || !got.SlowPair {
		t.Fatalf("active single-GPU slow record = %+v, want NoWorkerHoldsIt + SlowPair", got)
	}
	// After cooldown expires, single GPU worker is eligible again.
	expired := slowRow{workers: []string{"gpu1"}, cause: "machine", machineActive: false}
	if got := jobs.applySlow(context.Background(), expired, "spec-gpu", adm, true); got.Reason != "" {
		t.Fatalf("expired single-GPU slow record = %+v, want admitted", got)
	}
	// CPU single-worker jobs are unaffected by GPU cooldown.
	if got := jobs.applySlow(context.Background(), active, "spec-cpu", adm, false); got.Reason != "" {
		t.Fatalf("CPU single-worker job affected by single-GPU cooldown: %+v", got)
	}
	// Adding a second GPU worker lets admission proceed.
	other := adm
	other.Workers = []string{"gpu2"}
	if got := jobs.applySlow(context.Background(), active, "spec-gpu", other, true); got.Reason != "" {
		t.Fatalf("alternate GPU worker blocked by gpu1 cooldown: %+v", got)
	}
	_ = gpuNode
}

func TestCalibratedGPUBudgetAndVDBOXSharing(t *testing.T) {
	cases := []struct {
		speed float64
		want  int
	}{
		{0, 0},
		{-1, 0},
		{math.NaN(), 0},
		{math.Inf(1), 0},
		{1.5, 1},
		{2.4, 2},
		{4.5, 3},
		{5.0, 4},
		{7.5, 6},
		{10.0, 8},
		{30.0, maxGPUEncodeBudget},
	}
	for _, tc := range cases {
		if got := gpuBudgetFromSpeed(tc.speed); got != tc.want {
			t.Errorf("gpuBudgetFromSpeed(%v) = %d, want %d", tc.speed, got, tc.want)
		}
	}

	fullVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	// Rehearsal args use 4K scale_vaapi when available, else 1080p upload.
	args4K, factor4K, ok := gpuRehearsalArgs("/dev/dri/renderD128", fullVBR)
	if !ok || factor4K != gpuScaleOnlyFactor || !strings.Contains(strings.Join(args4K, " "), "3840x2160") {
		t.Fatalf("4K gpuRehearsalArgs = (ok=%v factor=%v args=%v)", ok, factor4K, args4K)
	}
	noVPP := fullVBR
	noVPP.VPPScale = false
	argsHD, factorHD, ok := gpuRehearsalArgs("/dev/dri/renderD128", noVPP)
	if !ok || factorHD != gpuHDTo4KFactor || !strings.Contains(strings.Join(argsHD, " "), "1920x1080") {
		t.Fatalf("HD gpuRehearsalArgs = (ok=%v factor=%v args=%v)", ok, factorHD, argsHD)
	}

	// Mixed-version compatibility: omitted gpu_enc_budget uses conservative default (2).
	legacy := testGPUNode("legacy", 6, fullVBR, nil)
	if got := legacy.gpuEncodeBudget(); got != gpuEncodeBudgetDefault {
		t.Fatalf("legacy gpuEncodeBudget = %d, want %d", got, gpuEncodeBudgetDefault)
	}
	// Rehearsal publishes gpu_4k_speed and gpu_enc_budget; encode cooldown hides them.
	now := time.Unix(1_700_000_000, 0)
	gpu := &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Caps:     fullVBR,
		Cooldown: 5 * time.Minute,
		Now:      func() time.Time { return now },
		Rehearse: func(context.Context, string, GPUCapabilities) (float64, error) { return 4.5, nil },
	}
	if !gpu.rehearsePipeline(context.Background(), nil) {
		t.Fatal("rehearsePipeline returned false for valid speed")
	}
	flags := gpu.capabilityFlags()
	if flags[gpu4KSpeedKey] != 4.5 || flags[gpuEncBudgetKey] != 3 {
		t.Fatalf("calibrated capabilityFlags = %v, want gpu_4k_speed=4.5 gpu_enc_budget=3", flags)
	}
	gpu.disableEncode()
	if f := gpu.capabilityFlags(); f[gpuEncBudgetKey] != 0 || f[gpu4KSpeedKey] != 0 {
		t.Fatalf("capabilityFlags during encode cooldown leaked calibrated keys: %v", f)
	}

	// VDBOX decode-only sharing: a running 4K VAAPI-decode CPU job (1 unit)
	// plus a running 4K GPU encode job (2 units) fills a 3-unit UHD 630 budget,
	// so a second 4K GPU encode (2 units) is refused machines-busy.
	uhd3 := testGPUNode("uhd3", 8, fullVBR, map[string]float64{gpuEncBudgetKey: 3})
	decOnlyCPU := mustCapOf(t, playback.Spec{
		Item: "i", Source: "s", ETag: "e", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		GPUDecode: DecodeHEVC10,
	})
	decOnlyCPU.ID, decOnlyCPU.Worker = 1, "uhd3"
	gpuEnc4K := mustCapOf(t, playback.Spec{
		Item: "i", Source: "s", ETag: "e", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		GPUDecode: DecodeHEVC10,
		Encoder:   playback.EncoderH264VAAPI, EncodeRC: playback.EncodeRCVBR,
		GPUVPPScale: true, GPUToneMap: true,
	})
	gpuEnc4KRunning := gpuEnc4K
	gpuEnc4KRunning.ID, gpuEnc4KRunning.Worker = 2, "uhd3"
	if adm := judge([]capNode{uhd3}, []capJob{decOnlyCPU, gpuEnc4KRunning}, gpuEnc4K); adm.Reason != playback.NoWorkerWithFreeCores {
		t.Fatalf("2nd 4K GPU encode beside decode-only CPU job + 4K GPU encode = %+v, want NoWorkerWithFreeCores", adm)
	}
	// When VDBOX is saturated by GPU encode, a CPU-encoded fallback is NOT
	// refused machines-busy; instead it falls back to CPU decode pricing.
	gpuEnc4KRunning2 := gpuEnc4KRunning
	gpuEnc4KRunning2.ID = 3
	if adm := judge([]capNode{uhd3}, []capJob{gpuEnc4KRunning, gpuEnc4KRunning2}, decOnlyCPU); adm.Reason != "" || adm.How != AdmittedOnOneWorker {
		t.Fatalf("CPU-encoded fallback on VDBOX-saturated 8-core worker = %+v, want admitted on CPU decode", adm)
	}
	// On a 3.4-core worker with 1x 4K GPU encode (1.0 core, 2/3 units) and
	// 1x 4K GPU encode queued (2 units), VDBOX is full and a CPU job that only
	// fits at GPU-decode cost (2.628) is refused because CPU decode (3.6) doesn't fit.
	tight := uhd3
	tight.Cores, tight.Start = 4.0, 4.0
	if adm := judge([]capNode{tight}, []capJob{gpuEnc4KRunning, gpuEnc4KRunning2}, decOnlyCPU); adm.Reason == "" {
		t.Fatalf("CPU fallback costing 3.6 CPU-decode admitted with only 2.0 free cores beside 2x GPU encodes: %+v", adm)
	}
	// On a node with no GPU encode running, decode-only CPU jobs are not capped by VDBOX encode budget.
	cpuOnly := testGPUNode("cpu", 16, GPUCapabilities{}, nil)
	cpuOnly.GPU = []string{string(DecodeHEVC10)}
	var runningDec []capJob
	for i := range 3 {
		j := decOnlyCPU
		j.ID, j.Worker = int64(i+1), "cpu"
		runningDec = append(runningDec, j)
	}
	if adm := judge([]capNode{cpuOnly}, runningDec, decOnlyCPU); adm.Reason != "" {
		t.Fatalf("decode-only CPU jobs with no GPU encode running were capped by VDBOX budget: %+v", adm)
	}
}

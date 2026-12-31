package transcode

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

func testGPUNode(id string, cores float64, caps GPUCapabilities, extra map[string]float64) capNode {
	classes := caps.ToFlags()
	for k, v := range extra {
		classes[k] = v
	}
	return capNode{
		ID:      id,
		Cores:   cores,
		Start:   cores,
		Memory:  8 * playback.GiB,
		Scratch: 8 * playback.GiB,
		GPU:     []string{string(DecodeH264), string(DecodeHEVC10)},
		Classes: classes,
	}
}

func TestSelectGPUEncodeFromNodes(t *testing.T) {
	fullVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR, RateControlCBR, RateControlCQP},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	cqpOnly := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSliceLP,
		RateControl:  []RateControlMode{RateControlCQP},
		VPPScale:     true,
	}
	scaleOnlyVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR},
		VPPScale:     true,
	}

	// Capped on CQP-only falls back to CPU (never relaxes viewer data cap).
	if got := selectGPUEncodeFromNodes([]capNode{testGPUNode("cqp", 4, cqpOnly, nil)}, false, true); got.Encoder != "" {
		t.Fatalf("capped on CQP-only returned %+v, want CPU fallback", got)
	}
	// Uncapped on CQP-only allows CQP when qualified.
	if got := selectGPUEncodeFromNodes([]capNode{testGPUNode("cqp", 4, cqpOnly, nil)}, false, false); got.Encoder != playback.EncoderH264VAAPI || got.RCMode != playback.EncodeRCCQP || !got.VPPScale {
		t.Fatalf("uncapped on CQP-only = %+v, want h264_vaapi cqp + scale", got)
	}
	// Uncapped prefers VBR over CQP when both exist.
	if got := selectGPUEncodeFromNodes([]capNode{testGPUNode("cqp", 8, cqpOnly, nil), testGPUNode("vbr", 4, fullVBR, nil)}, true, false); got.RCMode != playback.EncodeRCVBR || !got.VPPToneMap || !got.VPPScale {
		t.Fatalf("uncapped mixed cluster = %+v, want VBR full GPU tone-map + scale", got)
	}
	// HDR tone-map without tonemap_vaapi falls back to pure CPU libx264 (which
	// measured faster than software tone-map + h264_vaapi: 1.09x vs 0.91x).
	if got := selectGPUEncodeFromNodes([]capNode{testGPUNode("vbr-scale", 4, scaleOnlyVBR, nil)}, true, true); got.Encoder != "" {
		t.Fatalf("HDR without tonemap_vaapi = %+v, want CPU fallback", got)
	}
	// SDR with scale_vaapi uses GPU scale + VBR GPU encode.
	if got := selectGPUEncodeFromNodes([]capNode{testGPUNode("vbr-scale", 4, scaleOnlyVBR, nil)}, false, true); !got.VPPScale || got.VPPToneMap || got.RCMode != playback.EncodeRCVBR {
		t.Fatalf("SDR with scale_vaapi = %+v, want GPU scale + VBR", got)
	}
	// Old decode-only worker falls back to CPU.
	if got := selectGPUEncodeFromNodes([]capNode{testGPUNode("old", 4, GPUCapabilities{}, nil)}, true, false); got.Encoder != "" {
		t.Fatalf("decode-only node returned %+v, want CPU fallback", got)
	}
	// CBR-only worker selects "cbr" honestly (never unverified "vbr").
	cbrOnly := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlCBR},
		VPPScale:     true,
	}
	if got := selectGPUEncodeFromNodes([]capNode{testGPUNode("cbr", 4, cbrOnly, nil)}, false, true); got.Encoder != playback.EncoderH264VAAPI || got.Entrypoint != playback.EncodeEntrypointFull || got.RCMode != playback.EncodeRCCBR || !got.VPPScale {
		t.Fatalf("CBR-only node = %+v, want h264_vaapi full cbr + scale", got)
	}
	// Full entrypoint is preferred over LP on tie.
	lpVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSliceLP,
		RateControl:  []RateControlMode{RateControlVBR},
		VPPScale:     true,
	}
	if got := selectGPUEncodeFromNodes([]capNode{testGPUNode("lp", 8, lpVBR, nil), testGPUNode("full", 4, scaleOnlyVBR, nil)}, false, true); got.Entrypoint != playback.EncodeEntrypointFull {
		t.Fatalf("mixed full+LP cluster picked entrypoint %q, want full", got.Entrypoint)
	}
	// QVBR is preferred over VBR for both capped and uncapped streams when available.
	scaleOnlyQVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlQVBR, RateControlVBR, RateControlCBR, RateControlCQP},
		VPPScale:     true,
	}
	for _, capped := range []bool{false, true} {
		if got := selectGPUEncodeFromNodes([]capNode{testGPUNode("vbr-only", 8, scaleOnlyVBR, nil), testGPUNode("qvbr", 4, scaleOnlyQVBR, nil)}, false, capped); got.RCMode != playback.EncodeRCQVBR {
			t.Fatalf("mixed vbr+qvbr (capped=%t) picked RCMode %q, want qvbr", capped, got.RCMode)
		}
	}
	// Mixed-version load awareness: saturated QVBR worker yields to idle VBR-only worker.
	qvbrBusy := testGPUNode("qvbr", 4, scaleOnlyQVBR, map[string]float64{gpuEncBudgetKey: 2})
	vbrIdle := testGPUNode("vbr-only", 4, scaleOnlyVBR, map[string]float64{gpuEncBudgetKey: 4})
	busyQVBRJob := capJob{
		ID: 1, Worker: "qvbr", Cost: 2.2, GPUCost: 0.7, RestartGPUCost: 0.7,
		Decode: DecodeH264, HWEncode: playback.EncoderH264VAAPI,
		EncodeEntrypoint: playback.EncodeEntrypointFull, EncodeRC: playback.EncodeRCQVBR,
		RequireVPPScale: true, GPUEncUnits: 2, Memory: playback.GiB, Scratch: playback.GiB,
	}
	rankedMixed := selectGPUEncodeCandidatesFromState([]capNode{qvbrBusy, vbrIdle}, []capJob{busyQVBRJob}, GPUEncodeRequest{
		Capped: false, Decode: DecodeH264, Height: 1080, FrameRate: 24,
	})
	if len(rankedMixed) != 2 || rankedMixed[0].RCMode != playback.EncodeRCVBR || rankedMixed[1].RCMode != playback.EncodeRCQVBR {
		t.Fatalf("mixed saturated qvbr + idle vbr = %+v, want [vbr, qvbr]", rankedMixed)
	}
	// Strict RC matching: VBR-only worker rejects QVBR spec.
	qvbrSpec := playback.Spec{
		Encoder: playback.EncoderH264VAAPI, EncodeEntrypoint: playback.EncodeEntrypointFull,
		EncodeRC: playback.EncodeRCQVBR, GPUVPPScale: true,
	}
	if gpuCapsSatisfySpec(scaleOnlyVBR, qvbrSpec) {
		t.Fatal("VBR-only worker must reject EncodeRC=qvbr job")
	}
	if !gpuCapsSatisfySpec(scaleOnlyQVBR, qvbrSpec) {
		t.Fatal("QVBR worker must accept EncodeRC=qvbr job")
	}
}

func TestGPUEncodeAdmissionRehearsalAndSessionBudget(t *testing.T) {
	fullVBR := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR, RateControlCBR, RateControlCQP},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	vbrOnlyNoCQP := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	cqpOnly := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSliceLP,
		RateControl:  []RateControlMode{RateControlCQP},
		VPPScale:     true,
	}
	// Simulated Intel i5-8500T UHD 630 whose CPU zscale rehearsal reads 0.59x,
	// with a calibrated 4-unit GPU encode budget.
	uhd := testGPUNode("uhd630", 3.4, fullVBR, map[string]float64{rehearsalKey: 0.59, gpuEncBudgetKey: 4})

	hdr4KCPU := playback.Spec{
		Item: "i", Source: "s", ETag: "e", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		GPUDecode: DecodeHEVC10,
	}
	cpuJob, err := capOf(hdr4KCPU)
	if err != nil {
		t.Fatal(err)
	}
	if adm := judge([]capNode{uhd}, nil, cpuJob); adm.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("CPU 4K HDR on 0.59x worker = %+v, want NoWorkerHoldsIt", adm)
	}

	hdr4KGPU := hdr4KCPU
	hdr4KGPU.Encoder = playback.EncoderH264VAAPI
	hdr4KGPU.EncodeRC = playback.EncodeRCVBR
	hdr4KGPU.GPUVPPScale = true
	hdr4KGPU.GPUToneMap = true
	gpuJob, err := capOf(hdr4KGPU)
	if err != nil {
		t.Fatal(err)
	}
	if adm := judge([]capNode{uhd}, nil, gpuJob); adm.Reason != "" || adm.How != AdmittedOnOneWorker || adm.Cost != 1.0 {
		t.Fatalf("full GPU 4K HDR on UHD 630 = %+v, want one_worker at cost 1.0", adm)
	}

	// Software tone-map + GPU encode STILL hits CPU rehearsal guard.
	softTM := hdr4KCPU
	softTM.Encoder = playback.EncoderH264VAAPI
	softTM.EncodeRC = playback.EncodeRCVBR
	softTMJob, err := capOf(softTM)
	if err != nil {
		t.Fatal(err)
	}
	if adm := judge([]capNode{uhd}, nil, softTMJob); adm.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("software tone-map GPU encode 4K HDR = %+v, want NoWorkerHoldsIt from CPU rehearsal", adm)
	}

	// Two concurrent 4K HDR GPU streams fill the 4-unit session budget; a third
	// is refused machines-busy (NoWorkerWithFreeCores) even with spare CPU cores.
	r1 := gpuJob
	r1.ID, r1.Worker = 1, "uhd630"
	r2 := gpuJob
	r2.ID, r2.Worker = 2, "uhd630"
	if adm := judge([]capNode{uhd}, []capJob{r1}, gpuJob); adm.Reason != "" {
		t.Fatalf("2nd 4K HDR GPU stream refused: %+v", adm)
	}
	if adm := judge([]capNode{uhd}, []capJob{r1, r2}, gpuJob); adm.Reason != playback.NoWorkerWithFreeCores || !strings.Contains(adm.Text, "hardware encode session budget") {
		t.Fatalf("3rd 4K HDR GPU stream = %+v, want NoWorkerWithFreeCores (session budget)", adm)
	}

	// 1080p SDR GPU streams consume 1 unit each: 4 fit, 5th hits session budget.
	hdSDR := playback.Spec{
		Item: "i", Source: "s", ETag: "e", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "h264", SourceHeight: 1080, GPUDecode: DecodeH264,
		Encoder: playback.EncoderH264VAAPI, EncodeRC: playback.EncodeRCVBR, GPUVPPScale: true,
	}
	hdJob, err := capOf(hdSDR)
	if err != nil {
		t.Fatal(err)
	}
	var running []capJob
	for i := range 4 {
		j := hdJob
		j.ID, j.Worker = int64(i+1), "uhd630"
		if adm := judge([]capNode{uhd}, running, hdJob); adm.Reason != "" {
			t.Fatalf("1080p GPU stream %d refused: %+v", i+1, adm)
		}
		running = append(running, j)
	}
	if adm := judge([]capNode{uhd}, running, hdJob); adm.Reason != playback.NoWorkerWithFreeCores {
		t.Fatalf("5th 1080p GPU stream = %+v, want NoWorkerWithFreeCores", adm)
	}

	// Empty EncodeRC fails closed (capped) and rejects CQP-only node.
	emptyRC := hdr4KGPU
	emptyRC.EncodeRC = ""
	emptyRC.GPUToneMap = false
	emptyRCJob, _ := capOf(emptyRC)
	cqpNode := testGPUNode("cqp", 8, cqpOnly, nil)
	if cqpNode.satisfiesGPU(emptyRCJob) {
		t.Fatal("empty EncodeRC must fail closed and reject CQP-only worker")
	}

	// Explicit CQP spec rejects VBR-only node without verified CQP.
	cqpSpec := hdSDR
	cqpSpec.EncodeEntrypoint = playback.EncodeEntrypointLP
	cqpSpec.EncodeRC = playback.EncodeRCCQP
	cqpJob, _ := capOf(cqpSpec)
	vbrNodeNoCQP := testGPUNode("vbr-nocqp", 8, vbrOnlyNoCQP, nil)
	if vbrNodeNoCQP.satisfiesGPU(cqpJob) {
		t.Fatal("VBR-only worker without CQP must reject EncodeRC=cqp job")
	}
	if !cqpNode.satisfiesGPU(cqpJob) {
		t.Fatal("CQP-only LP worker must accept uncapped LP EncodeRC=cqp job")
	}
	// Entrypoint isolation: full job must reject LP node and LP job must reject full node.
	fullJob, _ := capOf(hdSDR)
	if cqpNode.satisfiesGPU(fullJob) {
		t.Fatal("LP worker must reject full EncSlice job")
	}
	lpCQPJobSpec := hdSDR
	lpCQPJobSpec.EncodeEntrypoint = playback.EncodeEntrypointLP
	if vbrNodeNoCQP.satisfiesGPU(mustCapOf(t, lpCQPJobSpec)) {
		t.Fatal("full EncSlice worker must reject EncSliceLP job")
	}
	// CBR-only worker must reject VBR job and accept CBR job.
	cbrOnly := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlCBR},
		VPPScale:     true,
	}
	cbrNode := testGPUNode("cbr-only", 4, cbrOnly, nil)
	if cbrNode.satisfiesGPU(fullJob) {
		t.Fatal("CBR-only worker must reject VBR job")
	}
	cbrSpec := hdSDR
	cbrSpec.EncodeRC = playback.EncodeRCCBR
	if !cbrNode.satisfiesGPU(mustCapOf(t, cbrSpec)) {
		t.Fatal("CBR-only worker must accept CBR job")
	}
}

func mustCapOf(t *testing.T, s playback.Spec) capJob {
	t.Helper()
	j, err := capOf(s)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestVAAPIFFmpegCommandAndSeamReorder(t *testing.T) {
	hdrSpec := playback.Spec{
		Item: "i", Source: "s", ETag: "e", AudioIndex: -1,
		VideoBitrate: 12_441_600, AudioBitrate: 0,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		Encoder:     playback.EncoderH264VAAPI,
		EncodeRC:    playback.EncodeRCVBR,
		GPUVPPScale: true,
		GPUToneMap:  true,
	}

	// Full EncSlice with zero-copy VAAPI decode: no hwdownload, no setparams, bf=2, reorderFrames=1.
	fullEnc := h264VAAPI(hdrSpec, "/dev/dri/renderD128", false)
	if fullEnc.reorderFrames != 1 || fullEnc.bframes != 2 {
		t.Fatalf("full h264_vaapi reorder=%d bf=%d, want 1 and 2", fullEnc.reorderFrames, fullEnc.bframes)
	}
	// Verify worker thread cap leaves GPUToneMap=true at 0 but caps software
	// tone-map + h264_vaapi (ToneMap != "" && !GPUToneMap) to ceil(1.25 * cpus).
	if got := encoderForWorker(hdrSpec, 4); got.threads != 0 {
		t.Fatalf("encoderForWorker set threads=%d for GPUToneMap=true h264_vaapi, want 0", got.threads)
	}
	softTMSpec := hdrSpec
	softTMSpec.GPUToneMap = false
	if got := encoderForWorker(softTMSpec, 4); got.threads != 5 {
		t.Fatalf("encoderForWorker set threads=%d for SW tone-map h264_vaapi on 4 cpus, want 5", got.threads)
	}
	// Verify seamPlan uses reorderFrames=1 for audio cut DTS.
	_, _, drop := seamPlan(fullEnc, 0, 1.0/24.0, 4.0, 0, true, 1)
	wantCut := (math.Round(4.0/(1.0/24.0)) - 1.0) * (1.0 / 24.0)
	if !strings.Contains(drop, seconds(wantCut-1e-6)) {
		t.Fatalf("seamPlan drop=%q does not match reorderFrames=1 cut %s", drop, seconds(wantCut-1e-6))
	}

	cmd, err := Command(context.Background(), "/nonexistent.mkv", hdrSpec, 0, t.TempDir(), "", nil, fullEnc, gpuDecode{device: "/dev/dri/renderD128", profile: DecodeHEVC10})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cmd.Args, " ")
	for _, want := range []string{
		"-init_hw_device vaapi=va:/dev/dri/renderD128",
		"-hwaccel vaapi",
		"tonemap_vaapi=format=nv12:p=bt709:t=bt709:m=bt709,scale_vaapi=w=1920:h=1080:format=nv12,setsar=1",
		"-c:v h264_vaapi",
		"-low_power 0",
		"-level 40",
		"-bf 2",
		"-idr_interval 0",
		"-rc_mode VBR",
		"-maxrate 12441600",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("full GPU command missing %q:\n%s", want, joined)
		}
	}
	for _, forbid := range []string{"hwdownload", "setparams", "yadif", "-colorspace", "-threads", "-qp"} {
		if strings.Contains(joined, forbid) {
			t.Errorf("zero-copy GPU command unexpectedly contains %q:\n%s", forbid, joined)
		}
	}
	// SDR scale_vaapi also keeps setsar=1 so anamorphic sources render square pixels.
	sdrVPPSpec := hdrSpec
	sdrVPPSpec.ToneMap = ""
	sdrVPPSpec.GPUToneMap = false
	vfSDR := vaapiVideoFilter(sdrVPPSpec, gpuDecode{device: "/dev/dri/renderD128", profile: DecodeH264}, "", "", "", false)
	if !strings.Contains(vfSDR, "scale_vaapi=w=1920:h=1080:format=nv12,setsar=1") {
		t.Fatalf("SDR scale_vaapi filter missing setsar=1: %s", vfSDR)
	}
	// CBR mode emits -rc_mode CBR.
	cbrSpec := sdrVPPSpec
	cbrSpec.EncodeRC = playback.EncodeRCCBR
	if got := h264VAAPI(cbrSpec, "/dev/dri/renderD128", false); got.rcMode != "CBR" {
		t.Fatalf("CBR h264VAAPI rcMode = %q, want CBR", got.rcMode)
	}

	// QVBR mode emits -rc_mode QVBR -global_quality 24 -b:v ... -maxrate ... -bufsize ...
	qvbrSpec := sdrVPPSpec
	qvbrSpec.EncodeRC = playback.EncodeRCQVBR
	qvbrEnc := h264VAAPI(qvbrSpec, "/dev/dri/renderD128", false)
	if qvbrEnc.rcMode != "QVBR" {
		t.Fatalf("QVBR h264VAAPI rcMode = %q, want QVBR", qvbrEnc.rcMode)
	}
	qvbrCmd, err := Command(context.Background(), "/nonexistent.mkv", qvbrSpec, 0, t.TempDir(), "", nil, qvbrEnc, gpuDecode{device: "/dev/dri/renderD128", profile: DecodeH264})
	if err != nil {
		t.Fatal(err)
	}
	qvbrJoined := strings.Join(qvbrCmd.Args, " ")
	for _, want := range []string{"-rc_mode QVBR", "-global_quality 24", "-b:v 12441600", "-maxrate 12441600", "-bufsize 12441600"} {
		if !strings.Contains(qvbrJoined, want) {
			t.Errorf("QVBR command missing %q:\n%s", want, qvbrJoined)
		}
	}
	if strings.Contains(qvbrJoined, "-bufsize 24883200") {
		t.Errorf("QVBR command must use 1x ceiling bufsize so 4s bursts stay within CapHolds:\n%s", qvbrJoined)
	}
	// Rehearsal fallback uses QVBR with -global_quality and 1x ceiling bufsize when VBR/CBR are absent.
	qvbrOnlyCaps := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlQVBR},
		VPPScale:     true,
	}
	rArgs, _, rOK := gpuRehearsalArgs("/dev/dri/renderD128", qvbrOnlyCaps)
	rJoined := strings.Join(rArgs, " ")
	if !rOK || !strings.Contains(rJoined, "-rc_mode QVBR -global_quality 24 -b:v 8M -maxrate 8M -bufsize 8M") {
		t.Fatalf("QVBR-only gpuRehearsalArgs = (ok=%v args=%s)", rOK, rJoined)
	}

	// CPU decode uploads once before tonemap_vaapi.
	vfCPU := vaapiVideoFilter(hdrSpec, gpuDecode{}, "", "scale=1920:1080", "", false)
	if !strings.Contains(vfCPU, "format=p010le,setparams=") || !strings.Contains(vfCPU, "hwupload,tonemap_vaapi=") {
		t.Fatalf("CPU-decode HDR GPU filter missing upload/setparams: %s", vfCPU)
	}

	// Software filter fallback when VPP/tonemap flags are false.
	softSpec := hdrSpec
	softSpec.GPUVPPScale = false
	softSpec.GPUToneMap = false
	vfSoft := vaapiVideoFilter(softSpec, gpuDecode{}, "", "scale=1920:1080,zscale=t=linear", "", false)
	if !strings.HasSuffix(vfSoft, ",format=nv12,hwupload") {
		t.Fatalf("software filter fallback missing nv12,hwupload tail: %s", vfSoft)
	}

	// Low-power CQP mode uses -low_power 1 -bf 0 -rc_mode CQP -qp 24 (no -maxrate).
	cqpSpec := hdrSpec
	cqpSpec.EncodeRC = playback.EncodeRCCQP
	lpEnc := h264VAAPI(cqpSpec, "/dev/dri/renderD128", true)
	if lpEnc.reorderFrames != 0 || lpEnc.bframes != 0 {
		t.Fatalf("LP h264_vaapi reorder=%d bf=%d, want 0 and 0", lpEnc.reorderFrames, lpEnc.bframes)
	}
	lpCmd, err := Command(context.Background(), "/nonexistent.mkv", cqpSpec, 0, t.TempDir(), "", nil, lpEnc, gpuDecode{})
	if err != nil {
		t.Fatal(err)
	}
	lpJoined := strings.Join(lpCmd.Args, " ")
	if !strings.Contains(lpJoined, "-low_power 1") || !strings.Contains(lpJoined, "-rc_mode CQP -qp 24") || strings.Contains(lpJoined, "-maxrate") {
		t.Fatalf("LP CQP command mismatch:\n%s", lpJoined)
	}
}

func TestGPUEncodeCooldownAndFaultClassification(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	gpu := &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Caps: GPUCapabilities{
			EncodeFamily: encodeFamilyH264VAAPI,
			Entrypoint:   EntrypointEncSlice,
			RateControl:  []RateControlMode{RateControlVBR, RateControlCBR, RateControlCQP},
			VPPScale:     true,
			VPPToneMap:   true,
		},
		Cooldown: 5 * time.Minute,
		Now:      func() time.Time { return now },
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := &Worker{GPU: gpu}

	// Fault classification separates stages and never blames corrupt input.
	exitErr := exec.Command("sh", "-c", "exit 1").Run()
	cases := []struct {
		name     string
		err      error
		decodeOn bool
		want     string
	}{
		{"tonemap", ffmpegExit{err: exitErr, said: "tonemap_vaapi: Failed to create output surface"}, true, "tonemap"},
		{"no-mastering-display", ffmpegExit{err: exitErr, said: "[Parsed_tonemap_vaapi_3] No mastering display data from input"}, true, "no_mastering_display"},
		{"scale", ffmpegExit{err: exitErr, said: "scale_vaapi: Impossible to convert"}, true, "scale"},
		{"encode", ffmpegExit{err: exitErr, said: "[h264_vaapi] Failed to encode frame"}, true, "encode"},
		{"decode-only", ffmpegExit{err: exitErr, said: "hwaccel initialisation returned error"}, true, "encode"},
		{"decode-surface", ffmpegExit{err: exitErr, said: "Failed to transfer data to output: hardware surface error"}, true, "decode"},
		{"corrupt-input", ffmpegExit{err: exitErr, said: "Invalid data found when processing input"}, true, ""},
		{"canceled", context.Canceled, true, ""},
		{"local-disk", ffmpegExit{err: exitErr, said: "No space left on device"}, true, ""},
		{"non-gpu-stall", &stallFault{nonGPU: true, err: errors.New("stall")}, true, ""},
		{"gpu-stall", &stallFault{err: errors.New("stall")}, true, "encode"},
	}
	for _, tc := range cases {
		if got := classifyGPUEncodeFault(tc.err, tc.decodeOn); got != tc.want {
			t.Errorf("%s: classifyGPUEncodeFault = %q, want %q", tc.name, got, tc.want)
		}
	}

	// Tonemap cooldown drops only gpu_vpp_tonemap and keeps encode+scale.
	w.disableGPUEncodeStage("tonemap", log)
	flags := w.gpuCapabilityFlags()
	if flags[gpuVPPToneMapKey] != 0 || flags[gpuVPPScaleKey] != 1 || flags[gpuEncH264VAAPIFull] != 1 {
		t.Fatalf("after tonemap cooldown, flags = %v", flags)
	}

	// Scale cooldown drops gpu_vpp_scale.
	w.disableGPUEncodeStage("scale", log)
	flags = w.gpuCapabilityFlags()
	if flags[gpuVPPScaleKey] != 0 || flags[gpuEncH264VAAPIFull] != 1 {
		t.Fatalf("after scale cooldown, flags = %v", flags)
	}

	// Encode cooldown drops encode + RC flags.
	w.disableGPUEncodeStage("encode", log)
	flags = w.gpuCapabilityFlags()
	if flags[gpuEncH264VAAPIFull] != 0 || flags[gpuRCVBRKey] != 0 {
		t.Fatalf("after encode cooldown, flags = %v", flags)
	}

	// Cooldown expiry restores all capabilities.
	now = now.Add(6 * time.Minute)
	flags = w.gpuCapabilityFlags()
	if flags[gpuEncH264VAAPIFull] != 1 || flags[gpuRCVBRKey] != 1 || flags[gpuVPPScaleKey] != 1 || flags[gpuVPPToneMapKey] != 1 {
		t.Fatalf("after cooldown expiry, flags = %v", flags)
	}

	// track() marks GPU-encoded jobs provisional so they never pollute CPU learning.
	gpuSpec := playback.Spec{
		Item: "i", Source: "s", ETag: "e", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, SourceCodec: "hevc", SourceHeight: 2160,
		ToneMap: playback.PQ, GPUDecode: DecodeHEVC10, Encoder: playback.EncoderH264VAAPI, EncodeRC: playback.EncodeRCVBR,
		GPUVPPScale: true, GPUToneMap: true,
	}
	w.track(claimed{ID: 42, Spec: gpuSpec})
	w.liveMu.Lock()
	live := w.live[42]
	w.liveMu.Unlock()
	if !live.provisional || !live.vaapiEnc || live.gpuEncUnits != 2 || !live.gpuPure || live.cost != 1.0 {
		t.Fatalf("tracked pure GPU-encoded job = %+v, want provisional=true vaapiEnc=true gpuEncUnits=2 gpuPure=true cost=1.0", live)
	}
	w.setLiveCost(claimed{ID: 42, Spec: gpuSpec}, gpuDecode{})
	w.liveMu.Lock()
	liveHybrid := w.live[42]
	w.liveMu.Unlock()
	if liveHybrid.gpuPure || liveHybrid.cost != 3.5 {
		t.Fatalf("tracked hybrid CPU-decode GPU job after fallback = %+v, want gpuPure=false cost=3.5", liveHybrid)
	}
	w.setLiveCost(claimed{ID: 42, Spec: gpuSpec}, gpuDecode{device: "/dev/dri/renderD128", profile: DecodeHEVC10})
	w.liveMu.Lock()
	livePure := w.live[42]
	w.liveMu.Unlock()
	if !livePure.gpuPure || livePure.cost != 1.0 {
		t.Fatalf("tracked pure GPU job after restore = %+v, want gpuPure=true cost=1.0", livePure)
	}
	_, _, _, gpuUnits, _, _, _, _ := w.holding()
	if gpuUnits != 2 {
		t.Fatalf("holding gpuUnits = %d, want 2", gpuUnits)
	}

	// liveGPUProfiles reflects cooldown immediately for self-node claims.
	nodes := []capNode{testGPUNode(w.ID, 4, gpu.Caps, map[string]float64{"live-sdr-hd": 4})}
	w.disableGPUEncodeStage("encode", log)
	w.liveGPUProfiles(nodes)
	if caps := nodes[0].GPUCapabilities(); caps.EncodeFamily != "" {
		t.Fatalf("liveGPUProfiles did not strip cooled-down encode capability: %+v", caps)
	}
	if !slices.Contains(nodes[0].GPU, string(DecodeHEVC10)) {
		t.Fatalf("encode cooldown must not strip healthy decode profiles: %v", nodes[0].GPU)
	}
}

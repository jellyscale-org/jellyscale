package transcode

import (
	"testing"

	playback "jellyscale/internal/spec"
)

func TestEvaluateEmptyCluster(t *testing.T) {
	const enoughMem = int64(8) * 1024 * 1024 * 1024
	const enoughScratch = int64(32) * 1024 * 1024 * 1024

	sdr1080 := playback.Spec{
		Item: "item1", Source: "src1", ETag: "etag1", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 1080,
	}
	toneMap4K := playback.Spec{
		Item: "item2", Source: "src2", ETag: "etag2", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		GPUDecode: DecodeHEVC10,
	}

	t.Run("empty node list reports NoWorkerRunning", func(t *testing.T) {
		adm := EvaluateEmptyCluster(nil, sdr1080)
		if adm.Reason != playback.NoWorkerRunning {
			t.Fatalf("reason = %q, want %q", adm.Reason, playback.NoWorkerRunning)
		}
	})

	t.Run("slow CPU rehearsal fails tone-map without GPU VPP tone-map", func(t *testing.T) {
		noVPPToneMap := ClusterNode{
			ID: "w1", Cores: 3.4, Start: 3.4,
			Memory: enoughMem, Scratch: enoughScratch,
			GPU: []string{string(DecodeHEVC10)},
			Classes: map[string]float64{
				rehearsalKey:        0.59,
				gpuEncBudgetKey:     4,
				gpuEncH264VAAPIFull: 1,
				gpuRCVBRKey:         1,
				gpuVPPScaleKey:      1,
			},
		}
		// Ensure software tone-map + h264_vaapi never beats CPU libx264.
		adm, gpu := EvaluateEmptyClusterExplain([]ClusterNode{noVPPToneMap}, toneMap4K, true)
		if gpu.Encoder != "" {
			t.Fatalf("expected no GPU encode selection without VPPToneMap, got %+v", gpu)
		}
		if adm.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("reason = %q, want %q", adm.Reason, playback.NoWorkerHoldsIt)
		}
	})

	t.Run("full GPU decode+VPP+encode pipeline admits 4K HDR tone-map despite slow CPU rehearsal", func(t *testing.T) {
		fullGPU := ClusterNode{
			ID: "w-gpu", Cores: 3.4, Start: 3.4,
			Memory: enoughMem, Scratch: enoughScratch,
			GPU: []string{string(DecodeHEVC10)},
			Classes: map[string]float64{
				rehearsalKey:        0.59,
				gpuEncBudgetKey:     4,
				gpuEncH264VAAPIFull: 1,
				gpuRCVBRKey:         1,
				gpuVPPScaleKey:      1,
				gpuVPPToneMapKey:    1,
			},
		}
		adm, gpu := EvaluateEmptyClusterExplain([]ClusterNode{fullGPU}, toneMap4K, true)
		if adm.Reason != "" {
			t.Fatalf("expected admission on full GPU worker, got %+v", adm)
		}
		if gpu.Encoder != playback.EncoderH264VAAPI || !gpu.VPPToneMap || !gpu.VPPScale {
			t.Fatalf("unexpected GPU choice: %+v", gpu)
		}
		// Interlaced sources disable GPU candidate selection and fall back to CPU.
		cpuAdm, cpuGPU := EvaluateEmptyClusterExplain([]ClusterNode{fullGPU}, toneMap4K, false)
		if cpuGPU.Encoder != "" || cpuAdm.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("interlaced CPU fallback = (%+v, %+v), want CPU refusal %s", cpuAdm, cpuGPU, playback.NoWorkerHoldsIt)
		}
	})

	t.Run("memory and scratch shortages report distinct structural reasons", func(t *testing.T) {
		lowMem := ClusterNode{ID: "w-mem", Cores: 16, Start: 16, Memory: 1024, Scratch: enoughScratch}
		if adm := EvaluateEmptyCluster([]ClusterNode{lowMem}, sdr1080); adm.Reason != playback.NoWorkerHasTheMemory {
			t.Fatalf("low mem reason = %q, want %q", adm.Reason, playback.NoWorkerHasTheMemory)
		}
		lowScratch := ClusterNode{ID: "w-scr", Cores: 16, Start: 16, Memory: enoughMem, Scratch: 1024}
		if adm := EvaluateEmptyCluster([]ClusterNode{lowScratch}, sdr1080); adm.Reason != playback.NoWorkerHasTheScratch {
			t.Fatalf("low scratch reason = %q, want %q", adm.Reason, playback.NoWorkerHasTheScratch)
		}
	})

	t.Run("shared pair admits heavy CPU re-encode on idle cluster", func(t *testing.T) {
		heavy := playback.Spec{
			Item: "item3", Source: "src3", ETag: "etag3", AudioIndex: 1,
			VideoBitrate: 12_441_600, AudioBitrate: 192_000,
			Width: 1920, Height: 1080, Level: 40,
			SourceCodec: "hevc", SourceHeight: 2160, ToneMap: playback.PQ,
		}
		n1 := ClusterNode{ID: "w1", Cores: 2.8, Start: 2.8, Memory: enoughMem, Scratch: enoughScratch}
		n2 := ClusterNode{ID: "w2", Cores: 2.8, Start: 2.8, Memory: enoughMem, Scratch: enoughScratch}
		if adm := EvaluateEmptyCluster([]ClusterNode{n1}, heavy); adm.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("single 2.8-core node reason = %q, want %q", adm.Reason, playback.NoWorkerHoldsIt)
		}
		if adm := EvaluateEmptyCluster([]ClusterNode{n1, n2}, heavy); adm.Reason != "" || adm.How != AdmittedShared {
			t.Fatalf("pair of 2.8-core nodes = %+v, want shared admission", adm)
		}
	})

	t.Run("unconfirmed rehearsal flag is exposed on ClusterNode and Admission", func(t *testing.T) {
		unconf := ClusterNode{
			ID: "w-unc", Cores: 8, Start: 8, Memory: enoughMem, Scratch: enoughScratch,
			Classes: map[string]float64{rehearsalKey: 0.5, rehearsalUnconfirmedKey: 1},
		}
		if !unconf.UnconfirmedRehearsal() {
			t.Fatal("expected UnconfirmedRehearsal() = true")
		}
		adm := EvaluateEmptyCluster([]ClusterNode{unconf}, toneMap4K)
		if adm.Reason != playback.NoWorkerHoldsIt || !adm.UnconfirmedRehearsal {
			t.Fatalf("adm = %+v, want NoWorkerHoldsIt with UnconfirmedRehearsal=true", adm)
		}
	})
}

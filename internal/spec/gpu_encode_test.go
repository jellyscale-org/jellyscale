package spec

import (
	"math"
	"testing"
)

func TestGPUEncodeHashIsolation(t *testing.T) {
	base := Spec{
		Item:         "item1",
		Source:       "src1",
		ETag:         "etag1",
		AudioIndex:   1,
		VideoBitrate: 12_441_600,
		AudioBitrate: 192_000,
		Width:        1920,
		Height:       1080,
		Level:        40,
		SourceCodec:  "hevc",
		SourceHeight: 2160,
		ToneMap:      PQ,
	}

	cpuHash := base.Hash()

	vaapiVBR := base
	vaapiVBR.Encoder = EncoderH264VAAPI
	vaapiVBR.EncodeEntrypoint = EncodeEntrypointFull
	vaapiVBR.EncodeRC = EncodeRCVBR

	vaapiQVBR := vaapiVBR
	vaapiQVBR.EncodeRC = EncodeRCQVBR

	vaapiLP := vaapiVBR
	vaapiLP.EncodeEntrypoint = EncodeEntrypointLP

	vaapiCBR := vaapiVBR
	vaapiCBR.EncodeRC = EncodeRCCBR

	vaapiCQP := vaapiVBR
	vaapiCQP.EncodeRC = EncodeRCCQP

	vaapiVPP := vaapiVBR
	vaapiVPP.GPUVPPScale = true

	vaapiFull := vaapiVPP
	vaapiFull.GPUToneMap = true

	vaapiPrepared := base
	vaapiPrepared.Prepared = true
	if vaapiPrepared.Hash() == cpuHash {
		t.Fatal("prepared spec must hash separately from live CPU spec")
	}

	seen := map[string]string{
		cpuHash: "cpu-x264",
	}
	for _, tc := range []struct {
		name string
		spec Spec
	}{
		{"vaapi-full-qvbr-soft", vaapiQVBR},
		{"vaapi-full-vbr-soft", vaapiVBR},
		{"vaapi-lp-vbr-soft", vaapiLP},
		{"vaapi-full-cbr-soft", vaapiCBR},
		{"vaapi-full-cqp-soft", vaapiCQP},
		{"vaapi-full-vbr-vpp", vaapiVPP},
		{"vaapi-full-vbr-full", vaapiFull},
		{"cpu-prepared", vaapiPrepared},
	} {
		h := tc.spec.Hash()
		if prev, dup := seen[h]; dup {
			t.Fatalf("%s collides with %s on hash %s", tc.name, prev, h)
		}
		seen[h] = tc.name
	}
}

func TestGPUEncodeCostUnitsAndCapacityClass(t *testing.T) {
	hdr4K := Spec{
		SourceCodec:  "hevc",
		SourceHeight: 2160,
		Width:        1920,
		Height:       1080,
		ToneMap:      PQ,
		GPUDecode:    DecodeHEVC10,
	}
	if got := hdr4K.Cost(); got != 3.6 {
		t.Fatalf("CPU 4K HDR cost = %v, want 3.6", got)
	}
	if got := hdr4K.GPUEncodeUnits(); got != 0 {
		t.Fatalf("CPU GPU encode units = %d, want 0", got)
	}

	fullGPU4K := hdr4K
	fullGPU4K.Encoder = EncoderH264VAAPI
	fullGPU4K.EncodeRC = EncodeRCVBR
	fullGPU4K.GPUVPPScale = true
	fullGPU4K.GPUToneMap = true
	// Cost() is the hybrid CPU-decode + VAAPI price when hardware decode is unavailable.
	if got := fullGPU4K.Cost(); got != 3.5 {
		t.Fatalf("hybrid CPU-decode GPU 4K HDR cost = %v, want 3.5", got)
	}
	if got := fullGPU4K.GPUCost(DecodeHEVC10); got != 1.0 {
		t.Fatalf("full GPU 4K HDR GPUCost = %v, want 1.0", got)
	}
	if got := fullGPU4K.RestartGPUCost(DecodeHEVC10); got != 1.0 {
		t.Fatalf("full GPU 4K HDR RestartGPUCost = %v, want 1.0", got)
	}
	if got := fullGPU4K.GPUCost(DecodeH264); got != 3.5 {
		t.Fatalf("mismatched decode profile GPU 4K HDR GPUCost = %v, want hybrid 3.5", got)
	}
	if got := fullGPU4K.GPUEncodeUnits(); got != 2 {
		t.Fatalf("full GPU 4K HDR units = %d, want 2", got)
	}
	if got := fullGPU4K.CapacityClass(); got != "" {
		t.Fatalf("GPU-encoded job CapacityClass = %q, want empty", got)
	}

	// Provisional codec (AV1/VP9) with no GPU decode profile uses higher hybrid cost.
	av1GPU4K := fullGPU4K
	av1GPU4K.SourceCodec = "av1"
	av1GPU4K.GPUDecode = ""
	if got := av1GPU4K.Cost(); got != 4.5 {
		t.Fatalf("AV1 4K HDR hybrid VAAPI cost = %v, want 4.5", got)
	}
	if got := av1GPU4K.GPUCost(DecodeHEVC10); got != 4.5 {
		t.Fatalf("AV1 4K HDR without GPUDecode must keep hybrid cost 4.5, got %v", got)
	}

	// Software tone-map + GPU encode never beats pure CPU libx264 (3.6 for 4K, 2.0 for HD).
	softToneMapGPU4K := fullGPU4K
	softToneMapGPU4K.GPUToneMap = false
	if got := softToneMapGPU4K.Cost(); got < 3.6 {
		t.Fatalf("software tonemap + GPU encode 4K HDR CPU-decode cost = %v, want >= 3.6", got)
	}
	if got := softToneMapGPU4K.GPUCost(DecodeHEVC10); got < 3.6 {
		t.Fatalf("software tonemap + GPU encode 4K HDR HW-decode cost = %v, want >= 3.6", got)
	}
	softToneMapGPUHD := softToneMapGPU4K
	softToneMapGPUHD.SourceHeight = 1080
	if got := softToneMapGPUHD.Cost(); got < 2.0 {
		t.Fatalf("software tonemap + GPU encode HD HDR CPU-decode cost = %v, want >= 2.0", got)
	}
	if got := softToneMapGPUHD.GPUCost(DecodeHEVC10); got < 2.0 {
		t.Fatalf("software tonemap + GPU encode HD HDR HW-decode cost = %v, want >= 2.0", got)
	}

	fullGPUHDToneMap := fullGPU4K
	fullGPUHDToneMap.SourceHeight = 1080
	if got := fullGPUHDToneMap.Cost(); got != 1.8 {
		t.Fatalf("hybrid HD HDR cost = %v, want 1.8", got)
	}
	if got := fullGPUHDToneMap.GPUCost(DecodeHEVC10); got != 0.7 {
		t.Fatalf("full GPU 1080p HDR GPUCost = %v, want 0.7", got)
	}
	if got := fullGPUHDToneMap.GPUEncodeUnits(); got != 1 {
		t.Fatalf("full GPU 1080p HDR units = %d, want 1", got)
	}

	gpu4KSDR := Spec{
		SourceCodec:  "hevc",
		SourceHeight: 2160,
		Width:        1920,
		Height:       1080,
		GPUDecode:    DecodeHEVC,
		Encoder:      EncoderH264VAAPI,
		EncodeRC:     EncodeRCVBR,
		GPUVPPScale:  true,
	}
	if got := gpu4KSDR.Cost(); got != 2.2 {
		t.Fatalf("hybrid GPU 4K SDR cost = %v, want 2.2", got)
	}
	if got := gpu4KSDR.GPUCost(DecodeHEVC); got != 0.7 {
		t.Fatalf("full GPU 4K SDR GPUCost = %v, want 0.7", got)
	}
	if got := gpu4KSDR.GPUEncodeUnits(); got != 2 {
		t.Fatalf("GPU 4K SDR units = %d, want 2", got)
	}

	gpuHDSDR := gpu4KSDR
	gpuHDSDR.SourceHeight = 1080
	gpuHDSDR.AudioEncode = "aac"
	gpuHDSDR.AudioEncodeChannels = 6
	if got := gpuHDSDR.Cost(); got != 1.22 {
		t.Fatalf("hybrid GPU 1080p SDR + AAC 5.1 cost = %v, want 1.22", got)
	}
	if got := gpuHDSDR.GPUCost(DecodeHEVC); got != 0.52 {
		t.Fatalf("full GPU 1080p SDR + AAC 5.1 GPUCost = %v, want 0.52", got)
	}
	if got := gpuHDSDR.GPUEncodeUnits(); got != 1 {
		t.Fatalf("GPU 1080p SDR units = %d, want 1", got)
	}
}

func TestFrameRateScalingAndGPUDecodeUnits(t *testing.T) {
	base := Spec{
		SourceCodec:     "hevc",
		SourceHeight:    2160,
		SourceFrameRate: 24,
		Width:           1920,
		Height:          1080,
		ToneMap:         PQ,
		GPUDecode:       DecodeHEVC10,
	}
	hash24 := base.Hash()
	fps60 := base
	fps60.SourceFrameRate = 60
	if fps60.Hash() != hash24 {
		t.Fatal("SourceFrameRate must not change Spec.Hash()")
	}
	if got, want := fps60.Cost(), 3.6*2; got != want {
		t.Fatalf("60fps CPU 4K HDR cost = %v, want %v", got, want)
	}
	if got, want := fps60.GPUCost(DecodeHEVC10), 3.6*0.73*2; got != want {
		t.Fatalf("60fps GPU-decoded 4K HDR GPUCost = %v, want %v", got, want)
	}
	fps30 := base
	fps30.SourceFrameRate = 30
	if got := fps30.Cost(); got != 3.6 {
		t.Fatalf("30fps CPU 4K HDR cost = %v, want 3.6 (no scaling <= 30fps)", got)
	}

	// Audio encoding cost is not scaled by video frame rate.
	withAAC51 := fps60
	withAAC51.AudioEncode = "aac"
	withAAC51.AudioEncodeChannels = 6
	if got, want := withAAC51.Cost(), 3.6*2+0.02; got != want {
		t.Fatalf("60fps 4K HDR + AAC 5.1 cost = %v, want %v", got, want)
	}

	// GPU encode session units scale proportionally above 30 fps.
	gpu := base
	gpu.Encoder = EncoderH264VAAPI
	gpu.EncodeRC = EncodeRCVBR
	gpu.GPUVPPScale = true
	gpu.GPUToneMap = true
	if got := gpu.GPUEncodeUnits(); got != 2 {
		t.Fatalf("4K24 GPU units = %d, want 2", got)
	}
	gpu50 := gpu
	gpu50.SourceFrameRate = 50
	if got := gpu50.GPUEncodeUnits(); got != 4 {
		t.Fatalf("4K50 GPU units = %d, want 4", got)
	}
	gpu60 := gpu
	gpu60.SourceFrameRate = 60
	if got := gpu60.GPUEncodeUnits(); got != 4 {
		t.Fatalf("4K60 GPU units = %d, want 4", got)
	}
	if got := gpu60.GPUCost(DecodeHEVC10); got != 2.0 {
		t.Fatalf("4K60 full GPU HDR GPUCost = %v, want 2.0", got)
	}
	hd60 := gpu
	hd60.SourceHeight = 1080
	hd60.SourceFrameRate = 60
	if got := hd60.GPUEncodeUnits(); got != 2 {
		t.Fatalf("1080p60 GPU units = %d, want 2", got)
	}

	// VDBOX decode-only units for CPU-encoded VAAPI-decoded jobs.
	if got := base.GPUDecodeUnits(); got != 1 {
		t.Fatalf("4K24 decode-only units = %d, want 1", got)
	}
	if got := fps60.GPUDecodeUnits(); got != 2 {
		t.Fatalf("4K60 decode-only units = %d, want 2", got)
	}
	if got := gpu.GPUDecodeUnits(); got != 0 {
		t.Fatalf("GPU-encoded job decode-only units = %d, want 0", got)
	}

	// Non-finite frame rates fall back to 1.0x without overflowing GPUEncodeUnits.
	for _, badFPS := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -24} {
		bad := gpu
		bad.SourceFrameRate = badFPS
		if got := bad.GPUEncodeUnits(); got != 2 {
			t.Errorf("4K GPU units with SourceFrameRate=%v: got %d, want 2", badFPS, got)
		}
		if got := bad.GPUCost(DecodeHEVC10); got != 1.0 {
			t.Errorf("4K GPU cost with SourceFrameRate=%v: got %v, want 1.0", badFPS, got)
		}
	}
}

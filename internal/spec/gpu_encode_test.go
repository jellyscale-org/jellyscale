package spec

import "testing"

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
	if got := fullGPU4K.Cost(); got != 1.0 {
		t.Fatalf("full GPU 4K HDR cost = %v, want 1.0", got)
	}
	if got := fullGPU4K.GPUCost(DecodeHEVC10); got != 1.0 {
		t.Fatalf("full GPU 4K HDR GPUCost = %v, want 1.0 (no double discount)", got)
	}
	if got := fullGPU4K.RestartGPUCost(DecodeHEVC10); got != 1.0 {
		t.Fatalf("full GPU 4K HDR RestartGPUCost = %v, want 1.0 (no double discount)", got)
	}
	if got := fullGPU4K.GPUEncodeUnits(); got != 2 {
		t.Fatalf("full GPU 4K HDR units = %d, want 2", got)
	}
	if got := fullGPU4K.CapacityClass(); got != "" {
		t.Fatalf("GPU-encoded job CapacityClass = %q, want empty", got)
	}

	softToneMapGPU4K := fullGPU4K
	softToneMapGPU4K.GPUToneMap = false
	if got := softToneMapGPU4K.Cost(); got != 3.1 {
		t.Fatalf("software tonemap + GPU encode 4K HDR cost = %v, want 3.1", got)
	}

	fullGPUHDToneMap := fullGPU4K
	fullGPUHDToneMap.SourceHeight = 1080
	if got := fullGPUHDToneMap.Cost(); got != 0.7 {
		t.Fatalf("full GPU 1080p HDR cost = %v, want 0.7", got)
	}
	if got := fullGPUHDToneMap.GPUEncodeUnits(); got != 1 {
		t.Fatalf("full GPU 1080p HDR units = %d, want 1", got)
	}

	gpu4KSDR := Spec{
		SourceCodec:  "hevc",
		SourceHeight: 2160,
		Width:        1920,
		Height:       1080,
		Encoder:      EncoderH264VAAPI,
		EncodeRC:     EncodeRCVBR,
		GPUVPPScale:  true,
	}
	if got := gpu4KSDR.Cost(); got != 0.7 {
		t.Fatalf("GPU 4K SDR cost = %v, want 0.7", got)
	}
	if got := gpu4KSDR.GPUEncodeUnits(); got != 2 {
		t.Fatalf("GPU 4K SDR units = %d, want 2", got)
	}

	gpuHDSDR := gpu4KSDR
	gpuHDSDR.SourceHeight = 1080
	gpuHDSDR.AudioEncode = "aac"
	gpuHDSDR.AudioEncodeChannels = 6
	if got := gpuHDSDR.Cost(); got != 0.52 {
		t.Fatalf("GPU 1080p SDR + AAC 5.1 cost = %v, want 0.52", got)
	}
	if got := gpuHDSDR.GPUEncodeUnits(); got != 1 {
		t.Fatalf("GPU 1080p SDR units = %d, want 1", got)
	}
}

package playback

import (
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

func TestGPUFallbackEscalationAndSeparateAudio(t *testing.T) {
	gpuSpec := spec.Spec{
		Item: "item1", Source: "src1", ETag: "etag1", AudioIndex: 1,
		VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40,
		SourceCodec: "hevc", SourceHeight: 2160, ToneMap: spec.PQ,
		Encoder: spec.EncoderH264VAAPI, EncodeEntrypoint: spec.EncodeEntrypointFull,
		EncodeRC: spec.EncodeRCVBR, GPUVPPScale: true, GPUToneMap: true,
	}
	cpuSpec := gpuSpec
	cpuSpec.Encoder, cpuSpec.EncodeEntrypoint, cpuSpec.EncodeRC = "", "", ""
	cpuSpec.GPUVPPScale, cpuSpec.GPUToneMap = false, false

	cpuConv := &conversion{
		made:      cpuSpec,
		reencoded: true,
		layout:    spec.EncodedLayout(120_000 * ticksPerMs),
		lengthMs:  120_000,
		soundID:   "t1",
		sound:     SoundSent{Sent: "converted", Codec: "aac", Channels: 2},
		picture:   PictureSent{Codec: "h264", Width: 1920, Height: 1080, Shown: "sdr"},
	}
	gpuConv := &conversion{
		made:        gpuSpec,
		reencoded:   true,
		layout:      spec.EncodedLayout(120_000 * ticksPerMs),
		lengthMs:    120_000,
		soundID:     "t1",
		picture:     PictureSent{Codec: "h264", Width: 1920, Height: 1080, Shown: "sdr"},
		cpuFallback: cpuConv,
	}

	device := Device{
		Delivery: []string{"hls"},
		HLS: &HLSCapability{
			SeparateAudio: true,
			StreamMove:    true,
			Audio:         []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		},
	}

	// Verify blocked GPU hash allows escalation to the unblocked cpuFallback.
	blocked := map[string]bool{"hls:" + gpuSpec.Hash(): true}
	if blocked["hls:"+gpuConv.made.Hash()] && gpuConv.cpuFallback != nil && !blocked["hls:"+gpuConv.cpuFallback.made.Hash()] {
		gpuConv = gpuConv.cpuFallback
	}
	cand := candidate{
		version:    collection.Version{ID: "ver1"},
		conversion: gpuConv,
	}
	current := PlanStream{Reencoded: true, Spec: gpuSpec}
	if !escalationAllowed(cand, Plan{}, current, 120_000, streamLanguages{}, bottleneckStarvation, EscalationContext{Device: device}, blocked) {
		t.Fatal("escalationAllowed rejected unblocked cpuFallback after GPU hash was blocked")
	}

	// Verify planSeparateAudio works on cpuFallback conversions for declaring devices.
	lengthMs := int64(120_000)
	ver := collection.Version{
		ID:       "11111111-2222-3333-4444-555555555555",
		LengthMs: &lengthMs,
		Tracks: []collection.Track{
			{ID: "t1", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
		},
	}
	found := collection.Copy{
		ID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", Token: "tok1", Container: "mkv", Size: 1000,
		Reading: media.Reading{
			Picture: &media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: spec.PQ, FrameRate: 24},
			Tracks:  []media.Track{{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true}},
		},
	}
	sep, reason := planSeparateAudio(device, ver, found, cpuConv, 0)
	if sep == nil {
		t.Fatalf("expected cpuFallback to support separateAudio, got reason=%q", reason)
	}
	if sep.videoSpec.Encoder != "" {
		t.Fatalf("cpuFallback separate videoSpec kept encoder %q, want empty", sep.videoSpec.Encoder)
	}
}

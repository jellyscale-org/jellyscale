package spec

import (
	"math"
	"testing"
)

func TestAudioRenditionIdentityIndependence(t *testing.T) {
	base := Spec{
		Item:                "item-a",
		Source:              "src123",
		ETag:                "etag1",
		AudioIndex:          1,
		AudioBitrate:        128_000,
		AudioEncode:         "aac",
		AudioEncodeChannels: 2,
		AudioOnly:           true,
	}
	sub := 3
	otherVideoAndSubs := Spec{
		Item:                "item-different",
		Source:              "src123",
		ETag:                "etag1",
		AudioIndex:          1,
		AudioBitrate:        128_000,
		AudioEncode:         "aac",
		AudioEncodeChannels: 2,
		AudioOnly:           true,
		VideoBitrate:        8_000_000,
		Width:               1920,
		Height:              1080,
		Level:               41,
		SourceCodec:         "hevc",
		SourceHeight:        2160,
		ToneMap:             PQ,
		HDR:                 PQ,
		VideoCodec:          "hevc",
		Subtitle:            &sub,
		SubtitleFingerprint: "subfp",
		Copy:                true,
		StripDolbyVision:    true,
		Recode:              "h264",
		Prepared:            true,
		GPUDecode:           DecodeHEVC10,
	}
	if base.Hash() != otherVideoAndSubs.Hash() {
		t.Fatalf("audio hash changed when video/subtitle/item fields changed: %s vs %s", base.Hash(), otherVideoAndSubs.Hash())
	}

	// Default empty codec/channels canonicalizes to stereo AAC.
	implicitAAC := base
	implicitAAC.AudioEncode = ""
	implicitAAC.AudioEncodeChannels = 0
	if base.Hash() != implicitAAC.Hash() {
		t.Fatalf("implicit stereo AAC hash %s != explicit %s", implicitAAC.Hash(), base.Hash())
	}

	// Changing any audio output fact changes the hash.
	changed := []struct {
		name string
		mod  func(*Spec)
	}{
		{"source", func(s *Spec) { s.Source = "src999" }},
		{"etag", func(s *Spec) { s.ETag = "etag2" }},
		{"track", func(s *Spec) { s.AudioIndex = 2 }},
		{"codec", func(s *Spec) { s.AudioEncode = "eac3" }},
		{"channels", func(s *Spec) { s.AudioEncodeChannels = 6 }},
		{"bitrate", func(s *Spec) { s.AudioBitrate = 256_000 }},
		{"copy", func(s *Spec) { s.AudioCopy = "ac3" }},
	}
	for _, tc := range changed {
		s := base
		tc.mod(&s)
		if s.Hash() == base.Hash() {
			t.Errorf("changing %s did not change audio hash %s", tc.name, base.Hash())
		}
	}

	// Copied audio ignores URL bitrate caps and distinguishes codecs.
	copyA := Spec{Source: "src123", ETag: "etag1", AudioIndex: 1, AudioCopy: "ac3", AudioBitrate: 0, AudioOnly: true}
	copyB := Spec{Source: "src123", ETag: "etag1", AudioIndex: 1, AudioCopy: "ac3", AudioBitrate: 640_000, AudioOnly: true}
	copyE := Spec{Source: "src123", ETag: "etag1", AudioIndex: 1, AudioCopy: "eac3", AudioBitrate: 640_000, AudioOnly: true}
	if copyA.Hash() != copyB.Hash() {
		t.Errorf("copied audio hash depended on bitrate: %s vs %s", copyA.Hash(), copyB.Hash())
	}
	if copyA.Hash() == copyE.Hash() {
		t.Errorf("ac3 and eac3 audio copies share hash %s", copyA.Hash())
	}
}

func TestAudioOutputVersionSlotIsIndependentOfMuxed(t *testing.T) {
	if OutputVersion != 19 {
		t.Fatalf("OutputVersion = %d, want 19 unchanged", OutputVersion)
	}
	if AudioOutputVersion < 1 {
		t.Fatalf("AudioOutputVersion = %d, want >= 1", AudioOutputVersion)
	}

	muxed := Spec{Item: "i", Source: "s", ETag: "e", AudioIndex: 1, VideoBitrate: 1, AudioBitrate: 2, Width: 3, Height: 4}
	const wantMuxed = "af74e6a395c018424cf5de9fd69e851a"
	if got := muxed.Hash(); got != wantMuxed {
		t.Fatalf("muxed hash = %s, want %s", got, wantMuxed)
	}

	audio := Spec{Source: "s", ETag: "e", AudioIndex: 1, AudioBitrate: 128_000, AudioOnly: true}
	if audio.Hash() == muxed.Hash() {
		t.Fatalf("audio hash collided with muxed hash: %s", audio.Hash())
	}
}

func TestNewAudioSpecAndPricing(t *testing.T) {
	src := Source{
		ETag: "e1",
		Streams: []Stream{
			{Type: "Video", Index: 0, Codec: "hevc", Width: 3840, Height: 2160},
			{Type: "Audio", Index: 1, Codec: "eac3", Channels: 6, BitRate: 448_000},
		},
	}

	// Missing track fails clearly.
	if _, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 9, AudioBitrate: 128_000}, src); err == nil {
		t.Fatal("expected error for missing audio stream")
	}

	// Unsupported codec fails clearly.
	if _, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 1, AudioBitrate: 128_000, AudioEncode: "vorbis"}, src); err == nil {
		t.Fatal("expected error for unsupported encode codec")
	}

	// Copied track selected when client supports codec and channels.
	copied, err := NewAudioSpec("ITEM-1", AudioParams{
		SourceID:         "src1",
		AudioIndex:       1,
		AudioCodecs:      []string{"eac3"},
		MaxAudioChannels: 6,
	}, src)
	if err != nil {
		t.Fatal(err)
	}
	if !copied.AudioOnly || copied.AudioCopy != "eac3" || copied.AudioBitrate != 448_000 {
		t.Fatalf("unexpected copied audio spec: %+v", copied)
	}
	if copied.Cost() != AudioCopyCost {
		t.Errorf("copied audio cost = %v, want %v", copied.Cost(), AudioCopyCost)
	}
	if copied.CapacityClass() != "" || copied.Provisional() {
		t.Errorf("audio job must leave CapacityClass empty and Provisional false: class=%q provisional=%v", copied.CapacityClass(), copied.Provisional())
	}
	mem, scratch, err := copied.Price()
	if err != nil || mem != LightMemory || scratch <= 0 {
		t.Fatalf("copied audio Price = (%d, %d, %v), want LightMemory and positive scratch", mem, scratch, err)
	}

	// A bitrate cap below the source track's rate falls back to re-encoding.
	capped, err := NewAudioSpec("item-1", AudioParams{
		SourceID:         "src1",
		AudioIndex:       1,
		AudioBitrate:     128_000,
		AudioCodecs:      []string{"eac3"},
		MaxAudioChannels: 6,
	}, src)
	if err != nil {
		t.Fatal(err)
	}
	if capped.AudioCopy != "" || capped.AudioEncode != "aac" || capped.AudioBitrate != 128_000 {
		t.Fatalf("capped audio spec = %+v, want re-encoded 128k aac", capped)
	}

	// Re-encoded stereo AAC vs 5.1 AAC.
	aacStereo, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 1, AudioBitrate: 128_000}, src)
	if err != nil {
		t.Fatal(err)
	}
	if aacStereo.AudioCopy != "" || aacStereo.AudioEncode != "aac" || aacStereo.AudioEncodeChannels != 2 {
		t.Fatalf("unexpected stereo audio spec: %+v", aacStereo)
	}
	if math.Abs(aacStereo.Cost()-AudioEncodeCost) > 1e-9 {
		t.Errorf("stereo AAC cost = %v, want %v", aacStereo.Cost(), AudioEncodeCost)
	}

	aac51, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 1, AudioBitrate: 384_000, AudioEncode: "aac", AudioChannels: 6}, src)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(aac51.Cost()-(AudioEncodeCost+0.02)) > 1e-9 {
		t.Errorf("5.1 AAC cost = %v, want %v", aac51.Cost(), AudioEncodeCost+0.02)
	}

	// Unknown bitrate on re-encoded audio is refused.
	unpriced := Spec{AudioOnly: true, AudioIndex: 1, AudioEncode: "aac", AudioEncodeChannels: 2}
	if _, _, err := unpriced.Price(); err == nil {
		t.Fatal("expected error pricing audio spec with zero bitrate")
	}
}

func TestAudioCopyAligned(t *testing.T) {
	aacFrame := float64(1024) / 48000
	eac3Frame := float64(1536) / 48000

	if !AudioCopyAligned(7.050, 7.049, "aac", 48000) {
		t.Error("1 ms AAC offset should be aligned")
	}
	if !AudioCopyAligned(7.049+aacFrame, 7.049, "aac", 48000) {
		t.Error("exactly 1 AAC frame offset should be aligned")
	}
	if AudioCopyAligned(7.049+aacFrame+0.001, 7.049, "aac", 48000) {
		t.Error("more than 1 AAC frame offset must not be aligned")
	}
	if AudioCopyAligned(7.508, 7.049, "eac3", 48000) {
		t.Error("459 ms late E-AC-3 offset must not be aligned")
	}
	if !AudioCopyAligned(7.049+eac3Frame-0.001, 7.049, "eac3", 48000) {
		t.Error("offset under 1 E-AC-3 frame should be aligned")
	}
	// Sample-rate and codec-specific frame sizes (44.1 kHz AAC, MP3, FLAC).
	if !AudioCopyAligned(-0.023220, 0, "aac", 44100) {
		t.Error("1-frame early 44.1 kHz AAC should be aligned")
	}
	if !AudioCopyAligned(-0.023, 0, "mp3", 48000) {
		t.Error("23 ms early 48 kHz MP3 (24 ms frame) should be aligned")
	}
	if !AudioCopyAligned(-0.085, 0, "flac", 48000) {
		t.Error("85 ms early 48 kHz FLAC (85.3 ms frame) should be aligned")
	}
}

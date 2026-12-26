package spec

import (
	"encoding/json"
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

func TestLayoutFingerprintDeterminismAndSensitivity(t *testing.T) {
	if got := (Layout{}).Fingerprint(); got != "" {
		t.Fatalf("empty layout fingerprint = %q, want empty", got)
	}

	regA := EncodedLayout(20 * ticksPerSecond)
	regB := EncodedLayout(20 * ticksPerSecond)
	if regA.Fingerprint() == "" || regA.Fingerprint() != regB.Fingerprint() {
		t.Fatalf("identical regular layouts produced %q vs %q", regA.Fingerprint(), regB.Fingerprint())
	}

	// Regular copied-video layout with identical boundaries shares the exact fingerprint.
	sameAsReg, ok := CopyLayout([]int64{0, 4 * ticksPerSecond, 8 * ticksPerSecond, 12 * ticksPerSecond, 16 * ticksPerSecond}, 20*ticksPerSecond)
	if !ok {
		t.Fatal("expected regular CopyLayout to succeed")
	}
	if sameAsReg.Fingerprint() != regA.Fingerprint() {
		t.Fatalf("matching regular copy layout fingerprint %s != encode layout fingerprint %s", sameAsReg.Fingerprint(), regA.Fingerprint())
	}

	// Irregular keyframes produce a distinct fingerprint from regular grid and from each other.
	irrA, ok := CopyLayout([]int64{0, 5 * ticksPerSecond, 11 * ticksPerSecond, 16 * ticksPerSecond}, 20*ticksPerSecond)
	if !ok {
		t.Fatal("expected irrA CopyLayout to succeed")
	}
	irrB, ok := CopyLayout([]int64{0, 6 * ticksPerSecond, 11 * ticksPerSecond, 16 * ticksPerSecond}, 20*ticksPerSecond)
	if !ok {
		t.Fatal("expected irrB CopyLayout to succeed")
	}
	if irrA.Fingerprint() == regA.Fingerprint() {
		t.Fatalf("irregular layout collided with regular layout fingerprint %s", regA.Fingerprint())
	}
	if irrA.Fingerprint() == irrB.Fingerprint() {
		t.Fatalf("distinct irregular layouts collided on fingerprint %s", irrA.Fingerprint())
	}

	// Tail length change (same Starts, different whole-millisecond End) produces a distinct fingerprint.
	tailDiff := EncodedLayout(20*ticksPerSecond + 5_000_000)
	if tailDiff.Fingerprint() == regA.Fingerprint() {
		t.Fatalf("different End with identical Starts collided on fingerprint %s", regA.Fingerprint())
	}

	// Sub-millisecond End differences (e.g., 23.976 fps MP4 measured length vs
	// millisecond LengthMs) produce the exact same fingerprint, while a 1 ms
	// difference produces a distinct fingerprint.
	raw23976 := EncodedLayout(208_541_660)   // 20.854166 s
	ms23976 := EncodedLayout(20_854 * 10000) // 20.854 s
	msNext := EncodedLayout(20_855 * 10000)  // 20.855 s
	if raw23976.Fingerprint() != ms23976.Fingerprint() {
		t.Fatalf("sub-millisecond End mismatch: %s vs %s", raw23976.Fingerprint(), ms23976.Fingerprint())
	}
	if msNext.Fingerprint() == ms23976.Fingerprint() {
		t.Fatalf("distinct whole-millisecond End collided on fingerprint %s", ms23976.Fingerprint())
	}
}

func TestNewAudioSpecUsesLengthMsAndSetsSpecLengthMs(t *testing.T) {
	// Source whose declared container duration is 27 s (audio outlasts video),
	// while the planned picture length is 20 s.
	src := Source{
		ETag:         "etag-len",
		RunTimeTicks: 27 * ticksPerSecond,
		Streams: []Stream{
			{Type: "Video", Index: 0, Codec: "h264", Width: 1920, Height: 1080},
			{Type: "Audio", Index: 1, Codec: "ac3", Channels: 2, BitRate: 192_000},
		},
	}
	s, err := NewAudioSpec("item-1", AudioParams{
		SourceID:     "src1",
		AudioIndex:   1,
		AudioBitrate: 128_000,
		LengthMs:     20_000,
	}, src)
	if err != nil {
		t.Fatal(err)
	}
	if s.LengthMs != 20_000 {
		t.Fatalf("LengthMs = %d, want 20000", s.LengthMs)
	}
	wantLayout := EncodedLayout(20_000 * ticksPerMs).Fingerprint()
	if s.AudioLayout != wantLayout {
		t.Fatalf("AudioLayout = %s, want %s (from LengthMs)", s.AudioLayout, wantLayout)
	}
	// AudioEncodedLayout prefers LengthMs even if source declares a shorter video duration.
	shorter := src
	shorter.RunTimeTicks = 12 * ticksPerSecond
	if got := AudioEncodedLayout(s.LengthMs, shorter).Fingerprint(); got != wantLayout {
		t.Fatalf("AudioEncodedLayout(LengthMs, shorter) = %s, want %s", got, wantLayout)
	}
	// Without LengthMs, NewAudioSpec falls back to source.Ticks() and sets LengthMs.
	fallback, err := NewAudioSpec("item-1", AudioParams{
		SourceID:     "src1",
		AudioIndex:   1,
		AudioBitrate: 128_000,
	}, src)
	if err != nil {
		t.Fatal(err)
	}
	if fallback.LengthMs != 27_000 {
		t.Fatalf("fallback LengthMs = %d, want 27000", fallback.LengthMs)
	}
	if fallback.AudioLayout != EncodedLayout(27_000*ticksPerMs).Fingerprint() {
		t.Fatalf("fallback AudioLayout = %s, want 27 s layout", fallback.AudioLayout)
	}
	if fallback.Hash() == s.Hash() {
		t.Fatalf("27 s layout collided with 20 s layout hash %s", s.Hash())
	}

	// CopyLayout ending at a sub-millisecond fraction matches the regular layout
	// truncated to the same whole millisecond when Starts and origin match.
	copySubMs := Source{
		ETag:         "etag-subms",
		RunTimeTicks: 208_541_660,
		Keyframes:    []int64{0, 4 * ticksPerSecond, 8 * ticksPerSecond, 12 * ticksPerSecond, 16 * ticksPerSecond},
		VideoEnd:     208_541_660,
		Streams:      src.Streams,
	}
	zero := int64(0)
	regSpec, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 1, AudioBitrate: 128_000, LengthMs: 20_854, OriginTicks: &zero}, copySubMs)
	if err != nil {
		t.Fatal(err)
	}
	copySpec, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 1, AudioBitrate: 128_000, CopyLayout: true}, copySubMs)
	if err != nil {
		t.Fatal(err)
	}
	if regSpec.Hash() != copySpec.Hash() {
		t.Fatalf("matching sub-ms copy and ms-truncated regular re-encode differed: %s vs %s", copySpec.Hash(), regSpec.Hash())
	}
}

func TestAudioLayoutIdentityCompatibilityAndSeparation(t *testing.T) {
	const duration = 20 * ticksPerSecond
	baseSource := Source{
		ETag:         "etag1",
		RunTimeTicks: duration,
		Streams: []Stream{
			{Type: "Video", Index: 0, Codec: "h264", Width: 1920, Height: 1080},
			{Type: "Audio", Index: 1, Codec: "ac3", Channels: 6, BitRate: 384_000},
		},
	}

	// Compatible regular-grid audio specs across different video resolutions,
	// codecs, bitrates, and encoder families produce the exact same audio hash.
	h264CPU, err := NewAudioSpec("item-1", AudioParams{
		SourceID:     "src1",
		AudioIndex:   1,
		AudioBitrate: 128_000,
	}, baseSource)
	if err != nil {
		t.Fatal(err)
	}
	if h264CPU.AudioLayout == "" {
		t.Fatal("expected NewAudioSpec to populate AudioLayout for source with duration")
	}

	// Simulate 720p H.264 VAAPI and 4K HEVC/AV1 video contexts on the same regular grid.
	vaapi720 := h264CPU
	vaapi720.Item = "item-2"
	vaapi720.Width, vaapi720.Height, vaapi720.VideoBitrate, vaapi720.GPUDecode = 1280, 720, 4_000_000, DecodeH264

	hevc4K := h264CPU
	hevc4K.Item = "item-3"
	hevc4K.Width, hevc4K.Height, hevc4K.VideoBitrate, hevc4K.VideoCodec, hevc4K.HDR, hevc4K.SourceHeight = 3840, 2160, 25_000_000, "hevc", PQ, 2160

	av11080 := h264CPU
	av11080.Item = "item-4"
	av11080.Width, av11080.Height, av11080.VideoBitrate, av11080.VideoCodec, av11080.HDR = 1920, 1080, 8_000_000, "av1", PQ

	for name, other := range map[string]Spec{
		"720p H.264 VAAPI": vaapi720,
		"4K HEVC":          hevc4K,
		"1080p AV1":        av11080,
	} {
		if other.Hash() != h264CPU.Hash() {
			t.Errorf("%s audio hash %s != 1080p H.264 CPU hash %s", name, other.Hash(), h264CPU.Hash())
		}
	}

	// A copied video anchored explicitly at 0 ticks does NOT collide with an
	// unpinned-origin re-encode (nil means probe first video frame), and does
	// share with a re-encode explicitly pinned to origin 0.
	regCopySrc := baseSource
	regCopySrc.Keyframes = []int64{0, 4 * ticksPerSecond, 8 * ticksPerSecond, 12 * ticksPerSecond, 16 * ticksPerSecond}
	regCopySrc.VideoEnd = duration
	regCopyAudio, err := NewAudioSpec("item-1", AudioParams{
		SourceID:     "src1",
		AudioIndex:   1,
		AudioBitrate: 128_000,
		CopyLayout:   true,
	}, regCopySrc)
	if err != nil {
		t.Fatal(err)
	}
	if regCopyAudio.AudioOriginTicks == nil || *regCopyAudio.AudioOriginTicks != 0 {
		t.Fatalf("regCopyAudio.AudioOriginTicks = %v, want non-nil pointer to 0", regCopyAudio.AudioOriginTicks)
	}
	if h264CPU.AudioOriginTicks != nil {
		t.Fatalf("unpinned re-encode AudioOriginTicks = %v, want nil", h264CPU.AudioOriginTicks)
	}
	if regCopyAudio.Hash() == h264CPU.Hash() {
		t.Fatalf("explicit zero-origin copy collided with unpinned-origin re-encode hash %s", h264CPU.Hash())
	}
	zero := int64(0)
	explicitZeroReencode, err := NewAudioSpec("item-1", AudioParams{
		SourceID:     "src1",
		AudioIndex:   1,
		AudioBitrate: 128_000,
		OriginTicks:  &zero,
	}, baseSource)
	if err != nil {
		t.Fatal(err)
	}
	if explicitZeroReencode.Hash() != regCopyAudio.Hash() {
		t.Fatalf("explicit zero-origin re-encode hash %s != zero-origin copy hash %s", explicitZeroReencode.Hash(), regCopyAudio.Hash())
	}
	if h264CPU.WithAudioLayout(EncodedLayout(duration), 0).Hash() != regCopyAudio.Hash() {
		t.Fatalf("WithAudioLayout(reg, 0) hash != zero-origin copy hash %s", regCopyAudio.Hash())
	}
	// JSON round-trip preserves nil (unpinned) vs non-nil 0 (explicit zero origin).
	for name, tc := range map[string]struct {
		spec       Spec
		wantKey    bool
		wantOrigin int64
	}{
		"unpinned nil":  {spec: h264CPU, wantKey: false},
		"explicit zero": {spec: regCopyAudio, wantKey: true, wantOrigin: 0},
	} {
		data, err := json.Marshal(tc.spec)
		if err != nil {
			t.Fatalf("%s marshal: %v", name, err)
		}
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil {
			t.Fatalf("%s unmarshal map: %v", name, err)
		}
		_, hasKey := obj["AudioOriginTicks"]
		if hasKey != tc.wantKey {
			t.Errorf("%s JSON hasKey=%v, want %v (%s)", name, hasKey, tc.wantKey, data)
		}
		var decoded Spec
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("%s unmarshal spec: %v", name, err)
		}
		if decoded.Hash() != tc.spec.Hash() {
			t.Errorf("%s round-trip hash %s != original %s", name, decoded.Hash(), tc.spec.Hash())
		}
		if tc.wantKey && (decoded.AudioOriginTicks == nil || *decoded.AudioOriginTicks != tc.wantOrigin) {
			t.Errorf("%s round-trip AudioOriginTicks=%v, want %d", name, decoded.AudioOriginTicks, tc.wantOrigin)
		}
		if !tc.wantKey && decoded.AudioOriginTicks != nil {
			t.Errorf("%s round-trip AudioOriginTicks=%v, want nil", name, decoded.AudioOriginTicks)
		}
	}

	// Irregular copied-video layout vs regular re-encode grid produce distinct hashes.
	irrSrc := baseSource
	irrSrc.Keyframes = []int64{0, 5 * ticksPerSecond, 11 * ticksPerSecond, 16 * ticksPerSecond}
	irrSrc.VideoEnd = duration
	irrAudio, err := NewAudioSpec("item-1", AudioParams{
		SourceID:     "src1",
		AudioIndex:   1,
		AudioBitrate: 128_000,
		CopyLayout:   true,
	}, irrSrc)
	if err != nil {
		t.Fatal(err)
	}
	if irrAudio.Hash() == h264CPU.Hash() {
		t.Fatalf("irregular copied-video audio collided with regular re-encode hash %s", h264CPU.Hash())
	}

	// Distinct irregular keyframe layouts produce distinct hashes.
	irrSrc2 := baseSource
	irrSrc2.Keyframes = []int64{0, 6 * ticksPerSecond, 11 * ticksPerSecond, 16 * ticksPerSecond}
	irrSrc2.VideoEnd = duration
	irrAudio2, err := NewAudioSpec("item-1", AudioParams{
		SourceID:     "src1",
		AudioIndex:   1,
		AudioBitrate: 128_000,
		CopyLayout:   true,
	}, irrSrc2)
	if err != nil {
		t.Fatal(err)
	}
	if irrAudio2.Hash() == irrAudio.Hash() {
		t.Fatalf("distinct irregular layouts collided on audio hash %s", irrAudio.Hash())
	}

	// Same layout boundaries with distinct timeline origins produce distinct hashes.
	const lateOrigin = 70_550_000 // 7.055 s
	shiftedReg := h264CPU.WithAudioLayout(EncodedLayout(duration), lateOrigin)
	shiftedReg2 := h264CPU.WithAudioLayout(EncodedLayout(duration), lateOrigin+10_000)
	if shiftedReg.Hash() == h264CPU.Hash() {
		t.Fatalf("shifted timeline origin collided with unpinned origin hash %s", h264CPU.Hash())
	}
	if shiftedReg.Hash() == regCopyAudio.Hash() {
		t.Fatalf("shifted timeline origin collided with explicit zero origin hash %s", regCopyAudio.Hash())
	}
	if shiftedReg2.Hash() == shiftedReg.Hash() {
		t.Fatalf("distinct non-zero timeline origins collided on hash %s", shiftedReg.Hash())
	}

	// Copied layout with non-zero first keyframe pins AudioOriginTicks and matches
	// a re-encode pinned to the same layout and origin.
	lateCopySrc := baseSource
	lateCopySrc.Keyframes = []int64{lateOrigin, lateOrigin + 5*ticksPerSecond, lateOrigin + 11*ticksPerSecond, lateOrigin + 16*ticksPerSecond}
	lateCopySrc.VideoEnd = lateOrigin + duration
	lateCopyAudio, err := NewAudioSpec("item-1", AudioParams{
		SourceID:     "src1",
		AudioIndex:   1,
		AudioBitrate: 128_000,
		CopyLayout:   true,
	}, lateCopySrc)
	if err != nil {
		t.Fatal(err)
	}
	if lateCopyAudio.AudioOriginTicks == nil || *lateCopyAudio.AudioOriginTicks != lateOrigin {
		t.Fatalf("lateCopyAudio.AudioOriginTicks = %v, want %d", lateCopyAudio.AudioOriginTicks, lateOrigin)
	}
	if lateCopyAudio.Hash() == irrAudio.Hash() {
		t.Fatalf("late-origin irregular copy collided with zero-origin irregular copy hash %s", irrAudio.Hash())
	}

	// Spec with AudioLayout set does not collide with an un-pinned spec.
	unpinned := h264CPU
	unpinned.AudioLayout = ""
	if unpinned.Hash() == h264CPU.Hash() {
		t.Fatalf("unpinned audio spec collided with layout-pinned hash %s", h264CPU.Hash())
	}

	// CopyLayout fails clearly when keyframes are missing or OriginTicks disagrees (including explicit 0).
	if _, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 1, AudioBitrate: 128_000, CopyLayout: true}, baseSource); err == nil {
		t.Fatal("expected error when CopyLayout is requested without keyframes")
	}
	badOrigin := int64(123)
	if _, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 1, AudioBitrate: 128_000, CopyLayout: true, OriginTicks: &badOrigin}, lateCopySrc); err == nil {
		t.Fatal("expected error when OriginTicks disagrees with first keyframe")
	}
	if _, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 1, AudioBitrate: 128_000, CopyLayout: true, OriginTicks: &zero}, lateCopySrc); err == nil {
		t.Fatal("expected error when explicit zero OriginTicks disagrees with non-zero first keyframe")
	}

	// Mutating the caller's OriginTicks pointer does not mutate the returned Spec.
	callerOrigin := int64(5_000_000)
	pinned, err := NewAudioSpec("item-1", AudioParams{SourceID: "src1", AudioIndex: 1, AudioBitrate: 128_000, OriginTicks: &callerOrigin}, baseSource)
	if err != nil {
		t.Fatal(err)
	}
	pinnedHash := pinned.Hash()
	callerOrigin = 9_999_999
	if pinned.Hash() != pinnedHash {
		t.Fatalf("mutating caller OriginTicks pointer changed spec hash from %s to %s", pinnedHash, pinned.Hash())
	}

	// Muxed Spec.Hash() ignores AudioLayout and AudioOriginTicks and omits them from JSON.
	muxedBase := Spec{Item: "i", Source: "s", ETag: "e", AudioIndex: 1, VideoBitrate: 1, AudioBitrate: 2, Width: 3, Height: 4}
	muxedWithFields := muxedBase
	latePtr := int64(lateOrigin)
	muxedWithFields.AudioLayout = h264CPU.AudioLayout
	muxedWithFields.AudioOriginTicks = &latePtr
	if muxedWithFields.Hash() != muxedBase.Hash() {
		t.Fatalf("muxed hash changed when audio layout fields were set: %s vs %s", muxedWithFields.Hash(), muxedBase.Hash())
	}
	raw, err := json.Marshal(muxedBase)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["AudioLayout"]; ok {
		t.Errorf("muxed JSON unexpectedly included AudioLayout: %s", raw)
	}
	if _, ok := m["AudioOriginTicks"]; ok {
		t.Errorf("muxed JSON unexpectedly included AudioOriginTicks: %s", raw)
	}
}

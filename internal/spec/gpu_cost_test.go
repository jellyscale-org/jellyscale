package spec

import (
	"strings"
	"testing"

	"jellyscale/internal/media"
)

// Only the two shapes whose saving was measured end to end on Intel VAAPI are
// discounted. The fractions are rounded up, and the sound's price is never
// discounted because no GPU touches it.
func TestGPUCostPricesOnlyMeasuredShapes(t *testing.T) {
	hd264 := Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080}
	if got, want := hd264.GPUCost(DecodeH264), 1.4*0.89; !near(got, want) {
		t.Errorf("1080p H.264 on a GPU costs %v cores, want %v", got, want)
	}
	if got := hd264.GPUCost(DecodeHEVC10); got != hd264.Cost() {
		t.Errorf("a profile the worker does not use was discounted: %v, want %v", got, hd264.Cost())
	}

	hdr4K := Spec{SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080, ToneMap: PQ}
	if got, want := hdr4K.GPUCost(DecodeHEVC10), 3.6*0.73; !near(got, want) {
		t.Errorf("4K HDR tone map on a GPU costs %v cores, want %v", got, want)
	}
	if got := hdr4K.GPUCost(DecodeH264); got != hdr4K.Cost() {
		t.Errorf("a profile the worker does not use was discounted: %v, want %v", got, hdr4K.Cost())
	}

	// Shapes GPU decode can handle but that were not measured keep the CPU price.
	sd4K := Spec{SourceCodec: "h264", SourceHeight: 2160, Width: 1920, Height: 1080}
	if got := sd4K.GPUCost(DecodeH264); got != sd4K.Cost() {
		t.Errorf("an unmeasured 4K H.264 job was discounted: %v, want %v", got, sd4K.Cost())
	}
	hdHDR := Spec{SourceCodec: "hevc", SourceHeight: 1080, Width: 1920, Height: 1080, ToneMap: PQ}
	if got := hdHDR.GPUCost(DecodeHEVC10); got != hdHDR.Cost() {
		t.Errorf("an unmeasured 1080p HDR job was discounted: %v, want %v", got, hdHDR.Cost())
	}

	// AAC 5.1 encodes beside the picture keep their price.
	withSound := hdr4K
	withSound.AudioEncode, withSound.AudioEncodeChannels = "aac", 6
	if got, want := withSound.GPUCost(DecodeHEVC10), 3.6*0.73+0.02; !near(got, want) {
		t.Errorf("a job with converted sound costs %v cores on a GPU, want %v", got, want)
	}
}

// A restart decodes and discards frames before the cut, so it saves less than
// a run from the start: 0.91 on the worst measured 4K HDR row and no discount
// on 1080p. The other shapes keep their CPU price.
func TestRestartGPUCostPricesOnlyMeasuredShapes(t *testing.T) {
	hd264 := Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080}
	if got, want := hd264.RestartGPUCost(DecodeH264), 1.4; !near(got, want) {
		t.Errorf("1080p H.264 restart costs %v cores, want the CPU price %v", got, want)
	}

	hdr4K := Spec{SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080, ToneMap: PQ}
	if got, want := hdr4K.RestartGPUCost(DecodeHEVC10), 3.6*0.91; !near(got, want) {
		t.Errorf("4K HDR restart costs %v cores, want %v", got, want)
	}
	if got := hdr4K.RestartGPUCost(DecodeH264); got != hdr4K.Cost() {
		t.Errorf("a profile the worker does not use was discounted: %v, want %v", got, hdr4K.Cost())
	}

	withSound := hdr4K
	withSound.AudioEncode, withSound.AudioEncodeChannels = "aac", 6
	if got, want := withSound.RestartGPUCost(DecodeHEVC10), 3.6*0.91+0.02; !near(got, want) {
		t.Errorf("a restart with converted sound costs %v cores, want %v", got, want)
	}
}

// Prepared renditions use a slower preset and lower CRF, so their GPU-decoded
// prices carry preparedCostFactor just as Cost does (e.g. when a viewer resumes
// an evicted prepared rendition on a GPU worker).
func TestPreparedGPUCostIncludesPreparedFactor(t *testing.T) {
	hdr4K := Spec{SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080, ToneMap: PQ, Prepared: true}
	if got, want := hdr4K.GPUCost(DecodeHEVC10), 3.6*preparedCostFactor*0.73; !near(got, want) {
		t.Errorf("prepared 4K HDR GPUCost = %v, want %v", got, want)
	}
	if got, want := hdr4K.RestartGPUCost(DecodeHEVC10), 3.6*preparedCostFactor*0.91; !near(got, want) {
		t.Errorf("prepared 4K HDR RestartGPUCost = %v, want %v", got, want)
	}
	withSound := hdr4K
	withSound.AudioEncode, withSound.AudioEncodeChannels = "aac", 6
	if got, want := withSound.GPUCost(DecodeHEVC10), 3.6*preparedCostFactor*0.73+0.02; !near(got, want) {
		t.Errorf("prepared 4K HDR with 5.1 AAC GPUCost = %v, want %v", got, want)
	}
}

// Only the stream the job decodes (the first video, ffmpeg's 0:v:0) decides
// the profile; a proved shape on a later video stream advertises nothing.
func TestDecodeProfileUsesOnlyTheFirstVideoStream(t *testing.T) {
	source := film("mkv", "h264")
	source.Streams[0].Profile = "Baseline"
	source.Streams = append(source.Streams, media.MediaStream{Index: 2, Type: "Video", Codec: "h264", Profile: "High", BitDepth: 8})
	if got := source.DecodeProfile(); got != "" {
		t.Errorf("a later video stream advertised %q, want no GPU profile", got)
	}
}

// Only the shapes whose GPU decode was proved name a profile; one that is near
// a proved shape, and a source with no video at all, name none.
func TestVideoProfileNamesOnlyTheProvedShapes(t *testing.T) {
	for _, test := range []struct {
		name, codec, profile string
		depth                int
		want                 DecodeProfile
	}{
		{"h264 high", "h264", "High", 8, DecodeH264},
		{"h264 high 10", "h264", "High 10", 10, ""},
		{"hevc main", "hevc", "Main", 8, DecodeHEVC},
		{"hevc main 10", "hevc", "Main 10", 10, DecodeHEVC10},
		{"hevc main 10 at 8 bits", "hevc", "Main 10", 8, ""},
		{"hevc rext", "hevc", "Rext", 10, ""},
		{"av1 main", "av1", "Main", 10, ""},
	} {
		if got := VideoProfile(Stream{Codec: test.codec, Profile: test.profile, BitDepth: test.depth}); got != test.want {
			t.Errorf("%s: profile %q, want %q", test.name, got, test.want)
		}
	}
	if got := (Source{}).DecodeProfile(); got != "" {
		t.Errorf("a source with no video named %q", got)
	}
}

// The profile is taken from the source at planning time and carried on the
// spec through Framing, so admission and the worker read the same shape. A
// source outside the proved shapes carries none and keeps the CPU price.
func TestNewSpecCarriesTheProvedProfile(t *testing.T) {
	source := film("mkv", "h264")
	params := Params{SourceID: strings.Repeat("a", 32), PlaySessionID: strings.Repeat("b", 32),
		VideoBitrate: 2_000_000, AudioBitrate: 128_000}
	made, err := NewSpec("item", params, source)
	if err != nil {
		t.Fatal(err)
	}
	if made.GPUDecode != DecodeH264 {
		t.Fatalf("the spec carries %q, want the H.264 decode profile", made.GPUDecode)
	}
	framed := made.Framed(1920, 1080, 40, "h264")
	if framed.GPUDecode != DecodeH264 {
		t.Fatalf("Framed dropped the decode profile: %q", framed.GPUDecode)
	}
	if got, want := framed.GPUCost(framed.GPUDecode), 1.4*0.89; !near(got, want) {
		t.Errorf("a framed job on a GPU costs %v cores, want %v", got, want)
	}

	source.Streams[0].Profile = "Baseline"
	other, err := NewSpec("item", params, source)
	if err != nil {
		t.Fatal(err)
	}
	if other.GPUDecode != "" {
		t.Errorf("an unproved source carries a decode profile %q", other.GPUDecode)
	}
}

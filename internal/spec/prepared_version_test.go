package spec

import "testing"

// Copies already made are found by these hashes, taken from the release before
// copies had a number of their own. One that changes orphans them all.
func TestPreparedCopiesKeepTheHashesTheyHad(t *testing.T) {
	sdr := Spec{Item: "i", Source: "s", ETag: "e", AudioIndex: 1, VideoBitrate: 12_441_600, AudioBitrate: 192_000,
		Width: 1920, Height: 1080, Level: 40, SourceHeight: 2160, SourceCodec: "hevc", Prepared: true}
	video := sdr
	video.AudioIndex, video.AudioBitrate = -1, 0
	mapped := sdr
	mapped.ToneMap = PQ
	hdr := sdr
	hdr.Width, hdr.Height, hdr.Level, hdr.HDR, hdr.VideoCodec = 3840, 2160, 153, PQ, "hevc"
	av1 := hdr
	av1.Level, av1.VideoCodec = 12, "av1"
	for _, each := range []struct {
		name string
		spec Spec
		want string
	}{
		{"1080p", sdr, "2b06c8900e44a507cacd381eb0c84708"},
		{"1080p video only", video, "7696eab5a19c74fa61c4714c5857713e"},
		{"1080p tone mapped", mapped, "993d860c9ac451a971fb97cf6117023b"},
		{"4K HDR HEVC", hdr, "0943bf963bae9569841d5d9dc4d50002"},
		{"4K HDR AV1", av1, "d1bacde7fabf5af98d79162fe120fd74"},
	} {
		if got := each.spec.Hash(); got != each.want {
			t.Errorf("%s: hash %s, want %s", each.name, got, each.want)
		}
	}
}

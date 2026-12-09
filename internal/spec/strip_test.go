package spec

import "testing"

// A copy that removes the Dolby Vision layers is different bytes from the same
// copy that keeps them, so the two must never share stored segments.
func TestACopyThatStripsDolbyVisionHasItsOwnSegments(t *testing.T) {
	plain := Spec{Item: "i", Source: "s", ETag: "e", AudioIndex: 1,
		VideoBitrate: 1_000_000, AudioBitrate: 128_000, Width: 640, Height: 360, Copy: true}
	stripped := plain
	stripped.StripDolbyVision = true
	if plain.Hash() == stripped.Hash() {
		t.Error("a copy with and without its Dolby Vision layers share a hash")
	}
}

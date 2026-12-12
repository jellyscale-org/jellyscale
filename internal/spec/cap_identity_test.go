package spec

import "testing"

// A cap names no spec of its own: its box does. Two caps that snap to the same
// picture share segments, a capped spec is the spec of a device whose own limit
// is that box with its sound converted, and only a different output hashes
// differently.
func TestACappedSpecIsTheSpecOfItsBox(t *testing.T) {
	source := Source{ID: "s", ETag: "e", Streams: []Stream{
		{Type: "Video", Index: 0, Codec: "h264", Width: 1920, Height: 1080, AverageFrameRate: 24},
		{Type: "Audio", Index: 1, Codec: "aac", Profile: "LC", Channels: 2, BitRate: 128_000, IsDefault: true},
	}}
	// framed is a re-encode as Play makes it, inside maxWidth×maxHeight, its
	// sound copied when copySound says so.
	framed := func(maxWidth, maxHeight int, copySound bool) Spec {
		t.Helper()
		params := Params{SourceID: "s", AudioIndex: 1, VideoBitrate: Unlimited - 192_000, AudioBitrate: 192_000}
		if copySound {
			params.AudioCodecs, params.MaxAudioChannels = []string{"aac"}, 2
		}
		made, err := NewSpec("item", params, source)
		if err != nil {
			t.Fatal(err)
		}
		width, height := Fitted(1920, 1080, 1, maxWidth, maxHeight)
		level, _ := LevelFor(width, height, 24, int64(width)*int64(height)*6)
		return made.Framed(width, height, level, "h264")
	}
	capped := func(maxBitrate int64) Spec {
		t.Helper()
		width, height, ok := CapBox(maxBitrate, 192_000)
		if !ok {
			t.Fatalf("cap %d holds no box", maxBitrate)
		}
		return framed(width, height, false)
	}

	if capped(7_152_000).Hash() != capped(7_900_000).Hash() {
		t.Error("two caps that snap to the 720 box hash differently")
	}
	if capped(7_152_000).Hash() != framed(1280, 720, false).Hash() {
		t.Error("a cap that snaps to 720 hashes unlike a 720 device whose sound is converted")
	}
	if capped(7_152_000).Hash() == framed(1280, 720, true).Hash() {
		t.Error("a capped spec hashes like one whose sound is copied, though its output differs")
	}
	if capped(7_152_000).Hash() == capped(7_151_999).Hash() {
		t.Error("caps that snap to 720 and 540 hash alike, though their pictures differ")
	}
}

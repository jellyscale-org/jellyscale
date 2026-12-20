package spec

import "testing"

// Copying both is its own output: it never shares segments with a copy whose
// audio is re-encoded or with a re-encode that copies the audio, and a copy
// with the audio re-encoded keeps the hash it had.
func TestCopyOfBothIsItsOwnOutput(t *testing.T) {
	base := Spec{Item: "i", Source: "s", ETag: "e", AudioIndex: 1, VideoBitrate: 1, AudioBitrate: 2, Width: 3, Height: 4}
	videoOnly, audioOnly, both := base, base, base
	videoOnly.Copy = true
	audioOnly.AudioCopy = "aac"
	both.Copy, both.AudioCopy = true, "aac"
	hashes := map[string]string{"plain": base.Hash(), "video copy": videoOnly.Hash(), "audio copy": audioOnly.Hash(), "both": both.Hash()}
	for a, x := range hashes {
		for b, y := range hashes {
			if a < b && x == y {
				t.Errorf("%s and %s share a hash", a, b)
			}
		}
	}
	// Pinned so only a deliberate output-version change alters it.
	if got, want := videoOnly.Hash(), "62a9f49d50ceb79d746c08749013833e"; got != want {
		t.Errorf("a video copy's hash is %s, was %s", got, want)
	}
	ac3, eac3 := both, both
	ac3.AudioCopy, eac3.AudioCopy = "ac3", "eac3"
	if ac3.Hash() == eac3.Hash() || ac3.Hash() == both.Hash() {
		t.Error("two codecs of copied audio share segments")
	}
}

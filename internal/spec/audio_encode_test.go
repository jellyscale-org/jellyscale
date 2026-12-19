package spec

import (
	"strings"
	"testing"
)

// The codec and channels converted sound is encoded to are part of the
// output: specs that differ only there never share segments, and the same
// choice hashes the same wherever it is made. A spec with no choice (a
// picture re-encode, or one stored before the field) keeps the hash it had
// at this output version.
func TestEncodedAudioIsInTheHash(t *testing.T) {
	base := Spec{Item: "i", Source: "s", ETag: "e", AudioIndex: 1, VideoBitrate: 1_500_000, AudioBitrate: 192_000, Width: 640, Height: 360}
	eac3 := base
	eac3.AudioEncode, eac3.AudioEncodeChannels, eac3.AudioBitrate = "eac3", 6, 640_000
	ac3 := eac3
	ac3.AudioEncode = "ac3"
	aacSurround := eac3
	aacSurround.AudioEncode, aacSurround.AudioBitrate = "aac", 384_000
	stereo := base
	stereo.AudioEncode, stereo.AudioEncodeChannels = "aac", 2
	hashes := map[string]string{"plain": base.Hash(), "eac3": eac3.Hash(), "ac3": ac3.Hash(), "aac 5.1": aacSurround.Hash(), "aac stereo": stereo.Hash()}
	for name, hash := range hashes {
		for other, otherHash := range hashes {
			if name != other && hash == otherHash {
				t.Errorf("%s and %s share hash %s", name, other, hash)
			}
		}
	}
	again := eac3
	if again.Hash() != eac3.Hash() {
		t.Errorf("the same encoded choice hashes %s and %s", again.Hash(), eac3.Hash())
	}
	// A copy's fallback encode goes on with the copy's sound choice.
	if fallback := eac3.Recoded("h264", ""); fallback.AudioEncode != "eac3" || fallback.AudioEncodeChannels != 6 {
		t.Errorf("the fallback encodes %s %d, want the copy's eac3 6", fallback.AudioEncode, fallback.AudioEncodeChannels)
	}
}

// The playlist names the encoded sound's codec as RFC 6381 names it, as it
// names a copied track's.
func TestEncodedAudioIsNamedInThePlaylist(t *testing.T) {
	source := film("mkv", "h264", "dts")
	for _, c := range []struct{ encode, want string }{
		{"eac3", "ec-3"},
		{"ac3", "ac-3"},
		{"aac", "mp4a.40.2"},
	} {
		returned := StreamInf(Spec{Copy: true, AudioEncode: c.encode, AudioEncodeChannels: 6, Width: 1280, Height: 720}, source)
		if !strings.Contains(returned, `CODECS="avc1.640029,`+c.want+`"`) {
			t.Errorf("%s in %q, want its CODECS to name %s", c.encode, returned, c.want)
		}
	}
	if returned := StreamInf(Spec{Copy: true, Width: 1280, Height: 720}, source); !strings.Contains(returned, "mp4a.40.2") {
		t.Errorf("no encoded choice in %q, want stereo AAC named", returned)
	}
}

// Encoding converted sound costs what it was measured to cost, past what a
// copy's price already covers: AAC surround adds its measured excess over
// stereo AAC, and E-AC-3, AC-3 and stereo AAC add nothing.
func TestEncodedAudioCostsAreInThePrice(t *testing.T) {
	copyWith := func(encode string, channels int) Spec {
		return Spec{Copy: true, AudioEncode: encode, AudioEncodeChannels: channels}
	}
	for _, c := range []struct {
		name string
		spec Spec
		want float64
	}{
		{"copied audio", Spec{Copy: true, AudioCopy: "ac3"}, CopyCost},
		{"no choice recorded", Spec{Copy: true}, CopyCost},
		{"eac3", copyWith("eac3", 6), CopyCost},
		{"ac3", copyWith("ac3", 6), CopyCost},
		{"aac surround", copyWith("aac", 6), CopyCost + 0.02},
		{"stereo aac", copyWith("aac", 2), CopyCost},
	} {
		if got := c.spec.Cost(); !near(got, c.want) {
			t.Errorf("%s costs %v, want %v", c.name, got, c.want)
		}
	}
}

// What a viewer's data carries for the sound is the track's own rate when it is copied (counted as the copy rule counts
// a track the file gives no rate), the encoder's when it is converted, and nothing for a film without sound.
func TestTheSoundTakesWhatItsSpecCarries(t *testing.T) {
	for _, c := range []struct {
		name string
		spec Spec
		want int64
	}{
		{"converted to stereo aac", Spec{AudioIndex: 1, AudioBitrate: 192_000}, 192_000},
		{"converted to surround", Spec{AudioIndex: 1, AudioBitrate: 640_000, AudioEncode: "eac3", AudioEncodeChannels: 6}, 640_000},
		{"a copied track", Spec{AudioIndex: 1, AudioBitrate: 448_000, AudioCopy: "ac3"}, 448_000},
		{"a copied track whose file gives no rate", Spec{AudioIndex: 1, AudioCopy: "ac3"}, unknownAudioBitrate},
		{"a film without sound", Spec{AudioIndex: -1, AudioBitrate: 192_000}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := c.spec.SoundBitrate(); got != c.want {
				t.Errorf("sound takes %d, want %d", got, c.want)
			}
		})
	}
}

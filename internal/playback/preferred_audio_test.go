package playback

import (
	"slices"
	"testing"

	"jellyscale/internal/collection"
)

// Only an exact language beats a default of its base: a tie keeps the file, and
// commentary never counts.
func TestPreferredSoundBesideTheDefault(t *testing.T) {
	track := func(id, language string, isDefault bool) collection.Track {
		return collection.Track{ID: id, Kind: "audio", Language: language, Codec: "aac", Channels: 2, Default: isDefault}
	}
	commentary := track("list.1", "por", false)
	commentary.Commentary = true
	cases := []struct {
		name, wanted, want string
		tracks             []collection.Track
	}{
		{"another track of the language", "fra", "list.1", []collection.Track{track("list.0", "eng", true), track("list.1", "fra", false)}},
		{"the default has it", "eng", "", []collection.Track{track("list.0", "eng", true), track("list.1", "eng", false)}},
		{"an exact language beats the default's base", "por-BR", "list.1", []collection.Track{track("list.0", "por", true), track("list.1", "por-BR", false)}},
		{"the default's exact language beats a base", "por-BR", "", []collection.Track{track("list.0", "por-BR", true), track("list.1", "por", false)}},
		{"two bases tie at the default", "por-BR", "", []collection.Track{track("list.0", "por", true), track("list.1", "por-PT", false)}},
		{"only commentary", "por", "", []collection.Track{track("list.0", "eng", true), commentary}},
		{"no track", "ita", "", []collection.Track{track("list.0", "eng", true)}},
	}
	for _, each := range cases {
		version := collection.Version{ID: "version", Tracks: each.tracks}
		got, _ := preferredBesideDefault(Device{}, version, collection.Copy{}, each.wanted)
		if got.ID != each.want {
			t.Errorf("%s: %q, want %q", each.name, got.ID, each.want)
		}
	}
}

// A version that has the preferred language ranks above a better one without
// it, as long as its own picture is sent: the language never brings a re-encode
// forward.
func TestAVersionWithThePreferredSoundRanksFirstOnlyWithItsOwnPicture(t *testing.T) {
	device := renditionDevice(renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"))
	larger := playsAsItIs(hevcPicture(1920, 1080, ""), "sdr")
	wished := copiedCandidate(hevcPicture(854, 480, ""))
	wished.hintAudio = true
	reencoded := reencodedCandidate(hevcPicture(3840, 2160, ""), 1920, 1080)
	reencoded.hintAudio = true
	if got := bestPictureFirst(device, []candidate{larger, wished}); !slices.Equal(got, []int{1, 0}) {
		t.Errorf("kept pictures: %v, want the one with the language first", got)
	}
	if got := bestPictureFirst(device, []candidate{reencoded, larger}); !slices.Equal(got, []int{1, 0}) {
		t.Errorf("a re-encode with the language: %v, want the untouched picture first", got)
	}
}

// The playback's record says the language is why a version with a lesser
// picture was sent.
func TestARecordSaysThePreferredLanguageDecided(t *testing.T) {
	request := Request{Device: renditionDevice(renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr"))}
	larger := playsAsItIs(hevcPicture(1920, 1080, ""), "sdr")
	larger.version.ID = "larger"
	wished := copiedCandidate(hevcPicture(854, 480, ""))
	wished.version.ID, wished.hintAudio = "wished", true
	if got := (&notes{}).below(request, wished, larger); got != "preferred-language" {
		t.Errorf("reason %q, want preferred-language", got)
	}
}

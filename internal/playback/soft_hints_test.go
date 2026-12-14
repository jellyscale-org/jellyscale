package playback

import (
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

// softFixture is a version that plays as it is: a default English sound, a
// French sound, an English subtitle the player shows and a French one it can't.
func softFixture() (Request, candidate) {
	version := collection.Version{ID: "version", State: "read", Tracks: []collection.Track{
		{ID: "list.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
		{ID: "list.1", Kind: "audio", Codec: "aac", Channels: 2, Language: "fra"},
		{ID: "list.2", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		{ID: "list.3", Kind: "subtitle", Codec: "ass", Text: true, Language: "fra"},
	}}
	copy := collection.Copy{ID: "copy", VersionID: version.ID, TrackList: "list", Container: "mkv",
		Reading: media.Reading{
			Picture: &media.Picture{Codec: "h264", Width: 320, Height: 180, FrameRate: 24},
			Tracks: []media.Track{
				{Index: 0, Kind: "audio", Codec: "aac", Channels: 2, Default: true},
				{Index: 1, Kind: "audio", Codec: "aac", Channels: 2},
				{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true},
				{Index: 3, Kind: "subtitle", Codec: "ass", Text: true},
			},
		}}
	device := Device{
		Delivery: []string{"file"},
		File:     FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true, Subtitles: []string{"subrip"}},
		Video:    []VideoCapability{{Codec: "h264", MaxLevel: 52, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	request := Request{TitleID: "title", Versions: []collection.Version{version}, Device: device}
	each := assess(request, version, []collection.Copy{copy})
	return request, each
}

// A soft hint names only a declared track the device can have, and the Play
// answer reports the honored track. Anything else leaves Play as it was.
func TestSoftHintsHonorOnlyDeclaredPlayableTracks(t *testing.T) {
	request, each := softFixture()
	if each.refusal != "" {
		t.Fatalf("the fixture does not play as it is: %s", each.refusal)
	}
	request.PreferredAudioLanguage, request.PreferredSubtitleLanguage = "fra", "eng"
	softPicks(request, &each)
	if each.picks.audio.ID != "list.1" || each.picks.subtitle.ID != "list.2" {
		t.Fatalf("the honored tracks are %q and %q, want list.1 and list.2", each.picks.audio.ID, each.picks.subtitle.ID)
	}
	started := answer(request, each, nil, 0)
	if started.SelectedAudioTrackID != "list.1" || started.SelectedSubtitleTrackID != "list.2" {
		t.Errorf("the Play answer reports %q and %q, want the honored tracks", started.SelectedAudioTrackID, started.SelectedSubtitleTrackID)
	}
	if !slices.ContainsFunc(started.Subtitles, func(track TrackSent) bool {
		return track.TrackID == "list.2" && track.Delivery == "in-file" && track.FileOrder != nil
	}) {
		t.Errorf("the answer's subtitles are %+v, want list.2 in-file at its fileOrder", started.Subtitles)
	}
}

func TestSoftHintsChangeNothingWhenUnmet(t *testing.T) {
	for _, item := range []struct {
		name, audio, subtitle string
	}{
		{"no declared audio of that language", "deu", ""},
		{"a subtitle the device cannot show", "", "fra"},
		{"an audio codec the device cannot play", "fra", ""},
		{"no language", "", ""},
	} {
		t.Run(item.name, func(t *testing.T) {
			request, each := softFixture()
			if item.name == "an audio codec the device cannot play" {
				each.version.Tracks[1].Codec = "eac3"
			}
			request.PreferredAudioLanguage, request.PreferredSubtitleLanguage = item.audio, item.subtitle
			softPicks(request, &each)
			if each.picks.audio.ID != "" || each.picks.subtitle.ID != "" {
				t.Errorf("an unmet hint picked %q and %q", each.picks.audio.ID, each.picks.subtitle.ID)
			}
			started := answer(request, each, nil, 0)
			if started.SelectedAudioTrackID != "" || started.SelectedSubtitleTrackID != "" {
				t.Errorf("the Play answer reports %q and %q, want no honored tracks", started.SelectedAudioTrackID, started.SelectedSubtitleTrackID)
			}
		})
	}
}

func TestAnExplicitPickWinsOverSoftHints(t *testing.T) {
	request, base := softFixture()
	strict := "list.0"
	request.AudioTrackID = &strict
	request.PreferredAudioLanguage, request.PreferredSubtitleLanguage = "fra", "eng"
	each := assess(request, request.Versions[0], []collection.Copy{base.copy})
	if each.refusal != "" {
		t.Fatalf("the explicit pick was refused: %s", each.refusal)
	}
	softPicks(request, &each)
	if each.picks.audio.ID != strict || each.picks.subtitle.ID != "" {
		t.Errorf("with an explicit pick, the picks are %q and %q", each.picks.audio.ID, each.picks.subtitle.ID)
	}
}

func TestASoftHintNeverNamesATrackTheCheckedCopyLacks(t *testing.T) {
	request, each := softFixture()
	request.Device.File.Subtitles = append(request.Device.File.Subtitles, "ass")
	each.copy.Reading.Tracks = each.copy.Reading.Tracks[:3]
	request.PreferredSubtitleLanguage = "fra"
	softPicks(request, &each)
	if each.picks.subtitle.ID != "" {
		t.Errorf("a track the checked copy lacks was honored: %q", each.picks.subtitle.ID)
	}
}

func TestASoftHintNeverStartsAConversion(t *testing.T) {
	request, each := softFixture()
	each.refusal = DeviceCannotPlay
	request.PreferredAudioLanguage = "fra"
	softPicks(request, &each)
	if each.picks.audio.ID != "" || each.conversion != nil {
		t.Errorf("a refused candidate picked %q or converted", each.picks.audio.ID)
	}
}

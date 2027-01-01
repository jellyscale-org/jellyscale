package playback

import (
	"fmt"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

func soundTrack(language string, isDefault bool) collection.Track {
	return collection.Track{Kind: "audio", Codec: "aac", Channels: 2, Language: language, Default: isDefault}
}

func textSubtitle(language string) collection.Track {
	return collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: language}
}

func pictureSubtitle(language string) collection.Track {
	return collection.Track{Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: language}
}

func forced(track collection.Track) collection.Track { track.Forced = true; return track }

func hearingImpaired(track collection.Track) collection.Track {
	track.HearingImpaired = true
	return track
}

func commentaryTrack(track collection.Track) collection.Track {
	track.Commentary = true
	return track
}

func titled(title string, track collection.Track) collection.Track {
	track.Title = title
	return track
}

func besideFilm(track collection.Track) collection.Track { track.Beside = true; return track }

// wishVersion is a version of the given height that plays as its file, its
// tracks named <id>.0, <id>.1 and so on in order.
func wishVersion(id string, height int, tracks ...collection.Track) (collection.Version, collection.Copy) {
	version := collection.Version{ID: id, State: "read"}
	found := collection.Copy{ID: "copy-" + id, VersionID: id, TrackList: id, Container: "mkv",
		Reading: media.Reading{Picture: &media.Picture{Codec: "h264", Width: height * 16 / 9, Height: height, FrameRate: 24}}}
	for index, track := range tracks {
		track.ID = fmt.Sprintf("%s.%d", id, index)
		version.Tracks = append(version.Tracks, track)
		if !track.Beside {
			found.Reading.Tracks = append(found.Reading.Tracks, media.Track{Index: index, Kind: track.Kind, Codec: track.Codec,
				Channels: track.Channels, Default: track.Default, Text: track.Text, Image: track.Image})
		}
	}
	return version, found
}

// wishDevice chooses sounds inside a file, shows SubRip from inside it, takes
// every text subtitle as WebVTT and no picture subtitle as cues.
func wishDevice() Device {
	return Device{
		Delivery: []string{"file"},
		File: FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true,
			SubtitlesByContainer: map[string][]string{"mkv": {"subrip"}}},
		Video:     []VideoCapability{{Codec: "h264", MaxLevel: 52, MaxWidth: 4096, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}},
	}
}

// decideWishes runs Play's own decision over file versions: each assessed and
// hinted, the best-looking first, then the subtitle settled against its sound.
func decideWishes(t *testing.T, request Request, copies ...collection.Copy) Started {
	t.Helper()
	var all []candidate
	for _, version := range request.Versions {
		each := assess(request, version, copies)
		if each.refusal != "" {
			t.Fatalf("version %s is refused: %s", version.ID, each.refusal)
		}
		originalDefault(request, &each)
		softPicks(request, &each)
		all = append(all, each)
	}
	chosen := all[bestPictureFirst(request.Device, all)[0]]
	chosen.settleSubtitle(request, false)
	return answer(request, chosen, nil, 0)
}

func wishesText(wishes *SubtitleWishes) string {
	if wishes == nil {
		return "none"
	}
	return fmt.Sprintf("language=%s:%s signs=%s:%s", wishes.Language, wishes.LanguageTrackID, wishes.Signs, wishes.SignsTrackID)
}

// Every line a viewer is promised about subtitles and signs.
func TestSubtitleWishes(t *testing.T) {
	eng, por, porBR := soundTrack("eng", true), soundTrack("por", true), soundTrack("por-BR", true)
	cases := []struct {
		name         string
		tracks       []collection.Track
		sound        string // preferredAudioLanguage
		language     string
		mode         string
		signs        bool
		pick         string
		want, wishes string
	}{
		{name: "always shows the language even over a sound in it",
			tracks: []collection.Track{eng, textSubtitle("eng")}, language: "eng", mode: "always",
			want: "v.1", wishes: "language=shown: signs=:"},
		{name: "an omitted mode means always",
			tracks: []collection.Track{eng, textSubtitle("eng")}, language: "eng",
			want: "v.1", wishes: "language=shown: signs=:"},
		{name: "when needed, a sound in the language needs none",
			tracks: []collection.Track{eng, textSubtitle("eng")}, language: "eng", mode: "when-needed",
			want: "", wishes: "language=not-needed: signs=:"},
		{name: "a regional sound is the same language",
			tracks: []collection.Track{porBR, textSubtitle("por")}, language: "por", mode: "when-needed",
			want: "", wishes: "language=not-needed: signs=:"},
		{name: "a regional wish is the same language",
			tracks: []collection.Track{por, textSubtitle("por-BR")}, language: "por-BR", mode: "when-needed",
			want: "", wishes: "language=not-needed: signs=:"},
		{name: "when needed, another language shows it",
			tracks: []collection.Track{eng, textSubtitle("por")}, language: "por", mode: "when-needed",
			want: "v.1", wishes: "language=shown: signs=:"},
		{name: "a sound of unknown language needs subtitles",
			tracks: []collection.Track{soundTrack("", true), textSubtitle("eng")}, language: "eng", mode: "when-needed",
			want: "v.1", wishes: "language=shown: signs=:"},
		{name: "a sound other than the default decides",
			tracks: []collection.Track{eng, soundTrack("por", false), textSubtitle("por")},
			sound:  "por", language: "por", mode: "when-needed",
			want: "", wishes: "language=not-needed: signs=:"},
		{name: "full subtitles are ranked as before",
			tracks:   []collection.Track{eng, forced(textSubtitle("por")), hearingImpaired(textSubtitle("por")), textSubtitle("por")},
			language: "por", mode: "when-needed", signs: true,
			want: "v.3", wishes: "language=shown: signs=:"},
		{name: "signs are not chosen beside another subtitle",
			tracks:   []collection.Track{eng, textSubtitle("por"), forced(textSubtitle("eng"))},
			language: "por", signs: true,
			want: "v.1", wishes: "language=shown: signs=:"},
		{name: "signs show when the language is not needed",
			tracks:   []collection.Track{eng, textSubtitle("eng"), forced(textSubtitle("eng"))},
			language: "eng", mode: "when-needed", signs: true,
			want: "v.2", wishes: "language=not-needed: signs=shown:"},
		{name: "signs show when no track has the language",
			tracks:   []collection.Track{eng, forced(textSubtitle("eng"))},
			language: "por", signs: true,
			want: "v.1", wishes: "language=no-track: signs=shown:"},
		{name: "signs alone",
			tracks: []collection.Track{eng, textSubtitle("eng"), forced(textSubtitle("eng"))}, signs: true,
			want: "v.2", wishes: "language=: signs=shown:"},
		{name: "a title alone never makes signs",
			tracks: []collection.Track{eng, titled("Signs & Songs", textSubtitle("eng")), titled("Forced", textSubtitle("eng"))}, signs: true,
			want: "", wishes: "language=: signs=no-track:"},
		{name: "signs are in the sound's language only",
			tracks: []collection.Track{eng, forced(textSubtitle("por"))}, signs: true,
			want: "", wishes: "language=: signs=no-track:"},
		{name: "text signs before picture ones",
			tracks: []collection.Track{porBR, forced(pictureSubtitle("por-BR")), forced(textSubtitle("por"))}, signs: true,
			want: "v.2", wishes: "language=: signs=shown:"},
		{name: "the exact language before the base one",
			tracks: []collection.Track{porBR, forced(textSubtitle("por")), forced(textSubtitle("por-BR"))}, signs: true,
			want: "v.2", wishes: "language=: signs=shown:"},
		{name: "signs that are not for the hearing impaired first",
			tracks: []collection.Track{eng, hearingImpaired(forced(textSubtitle("eng"))), forced(textSubtitle("eng"))}, signs: true,
			want: "v.2", wishes: "language=: signs=shown:"},
		{name: "then the first listed",
			tracks: []collection.Track{eng, forced(textSubtitle("eng")), forced(textSubtitle("eng"))}, signs: true,
			want: "v.1", wishes: "language=: signs=shown:"},
		{name: "a commentary's signs are never chosen",
			tracks: []collection.Track{eng, commentaryTrack(forced(textSubtitle("eng")))}, signs: true,
			want: "", wishes: "language=: signs=no-track:"},
		{name: "a file beside the film is no track a wish can choose",
			tracks: []collection.Track{soundTrack("jpn", true), besideFilm(textSubtitle("eng"))}, language: "eng",
			want: "", wishes: "language=no-track: signs=:"},
		{name: "a file beside the film is never signs",
			tracks: []collection.Track{eng, besideFilm(forced(textSubtitle("eng")))}, signs: true,
			want: "", wishes: "language=: signs=no-track:"},
		{name: "forced picture signs no one can show are not swapped for their text copy",
			tracks: []collection.Track{eng, forced(pictureSubtitle("eng"))}, signs: true,
			want: "", wishes: "language=: signs=not-delivered:v.1"},
		{name: "signs that cannot be shown are skipped for ones that can",
			tracks: []collection.Track{eng, forced(pictureSubtitle("eng")), hearingImpaired(forced(textSubtitle("eng")))}, signs: true,
			want: "v.2", wishes: "language=: signs=shown:"},
		{name: "no signs over an unknown sound",
			tracks: []collection.Track{soundTrack("", true), forced(textSubtitle("")), forced(textSubtitle("eng"))}, signs: true,
			want: "", wishes: "language=: signs=no-track:"},
		{name: "no signs over a commentary",
			tracks: []collection.Track{commentaryTrack(eng), forced(textSubtitle("eng"))}, signs: true,
			want: "", wishes: "language=: signs=no-track:"},
		{name: "a language that cannot be shown is told apart from a missing one",
			tracks: []collection.Track{eng, pictureSubtitle("por")}, language: "por",
			want: "", wishes: "language=not-delivered:v.1 signs=:"},
		{name: "a missing language",
			tracks: []collection.Track{eng, textSubtitle("eng")}, language: "por",
			want: "", wishes: "language=no-track: signs=:"},
		{name: "a picked track wins",
			tracks:   []collection.Track{eng, textSubtitle("por"), forced(textSubtitle("eng"))},
			language: "por", mode: "when-needed", signs: true, pick: "v.2",
			want: "v.2", wishes: "none"},
		{name: "no wish gets none",
			tracks: []collection.Track{eng, textSubtitle("eng"), forced(textSubtitle("eng"))},
			want:   "", wishes: "none"},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			version, found := wishVersion("v", 1080, item.tracks...)
			request := Request{Versions: []collection.Version{version}, Device: wishDevice(),
				PreferredAudioLanguage: item.sound, PreferredSubtitleLanguage: item.language,
				SubtitleMode: item.mode, ShowSigns: item.signs}
			if item.pick != "" {
				request.SubtitleTrackID = &item.pick
			}
			started := decideWishes(t, request, found)
			if started.SelectedSubtitleTrackID != item.want {
				t.Errorf("selected subtitle %q, want %q", started.SelectedSubtitleTrackID, item.want)
			}
			if got := wishesText(started.SubtitleWishes); got != item.wishes {
				t.Errorf("wishes %s, want %s", got, item.wishes)
			}
		})
	}
}

// One Play answers for the version it sends, not another version's tracks.
func TestSubtitleWishesFollowTheVersionSent(t *testing.T) {
	small, smallCopy := wishVersion("small", 480, soundTrack("eng", true), textSubtitle("por"))
	large, largeCopy := wishVersion("large", 1080, soundTrack("eng", true), forced(textSubtitle("eng")))
	request := Request{Versions: []collection.Version{small, large}, Device: wishDevice(),
		PreferredSubtitleLanguage: "por", SubtitleMode: "when-needed", ShowSigns: true}
	started := decideWishes(t, request, smallCopy, largeCopy)
	if started.VersionID != "large" || started.SelectedSubtitleTrackID != "large.1" {
		t.Errorf("sent %s with %q, want the larger version with its signs", started.VersionID, started.SelectedSubtitleTrackID)
	}
	if got := wishesText(started.SubtitleWishes); got != "language=no-track: signs=shown:" {
		t.Errorf("wishes %s", got)
	}
}

// Each sound the player can switch to says which subtitle the same rules give
// it, and whether that one can be shown without a new Play.
func TestEachSoundNamesItsAutomaticSubtitle(t *testing.T) {
	version, found := wishVersion("v", 1080,
		soundTrack("eng", true), soundTrack("por", false), soundTrack("fra", false),
		textSubtitle("por"), forced(textSubtitle("por")))
	for _, unselectedText := range []bool{true, false} {
		device := wishDevice()
		device.Subtitles.UnselectedText = unselectedText
		device.File.SubtitlesByContainer = nil
		request := Request{Versions: []collection.Version{version}, Device: device,
			PreferredSubtitleLanguage: "por", SubtitleMode: "when-needed", ShowSigns: true}
		started := decideWishes(t, request, found)
		// Over the English and French sounds the full subtitle, which this Play
		// selected; over the Portuguese one the signs, which it did not.
		want := map[string]string{"v.0": "v.3 false", "v.1": fmt.Sprintf("v.4 %t", !unselectedText), "v.2": "v.3 false"}
		for _, sent := range started.Audio {
			got := fmt.Sprintf("%s %t", sent.AutomaticSubtitleTrackID, sent.AutomaticSubtitleNeedsNewPlay)
			if got != want[sent.TrackID] {
				t.Errorf("unselectedText %t: %s gives %q, want %q", unselectedText, sent.TrackID, got, want[sent.TrackID])
			}
		}
	}
}

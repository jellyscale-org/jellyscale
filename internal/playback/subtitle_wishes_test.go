package playback

import (
	"fmt"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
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

// unreadableMark is the title wishVersion takes to mean the file can't be read.
const unreadableMark = "can't be read"

// wishVersion is a version of the given height that plays as its file, its
// tracks named <id>.0, <id>.1 and so on in order; one beside the film is the
// only track of its own file, <id>-file<n>.0.
func wishVersion(id string, height int, tracks ...collection.Track) (collection.Version, collection.Copy) {
	version := collection.Version{ID: id, State: "read"}
	found := collection.Copy{ID: "copy-" + id, VersionID: id, TrackList: id, Container: "mkv",
		Reading: media.Reading{Picture: &media.Picture{Codec: "h264", Width: height * 16 / 9, Height: height, FrameRate: 24}}}
	for index, track := range tracks {
		track.ID = fmt.Sprintf("%s.%d", id, index)
		stored := media.Track{Index: index, Kind: track.Kind, Codec: track.Codec,
			Channels: track.Channels, Default: track.Default, Text: track.Text, Image: track.Image}
		if track.Beside {
			list := fmt.Sprintf("%s-file%d", id, index)
			track.ID = list + ".0"
			stored.Beside, stored.Unreadable = true, track.Title == unreadableMark
			found.Besides = append(found.Besides, library.Besides{{Usable: true, TrackList: list, Numbers: []int{1025 + index},
				Reading: &media.Reading{Tracks: []media.Track{stored}}}}...)
			// The film's own streams keep the numbers their places give them.
			found.Reading.Tracks = append(found.Reading.Tracks, media.Track{Index: index})
		} else {
			found.Reading.Tracks = append(found.Reading.Tracks, stored)
		}
		version.Tracks = append(version.Tracks, track)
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
		{name: "a text file beside the film stands in for the language",
			tracks: []collection.Track{soundTrack("jpn", true), besideFilm(textSubtitle("eng"))}, language: "eng",
			want: "v-file1.0", wishes: "language=shown: signs=:"},
		{name: "full subtitles inside the film come before the file",
			tracks: []collection.Track{eng, besideFilm(textSubtitle("por")), textSubtitle("por")}, language: "por",
			want: "v.2", wishes: "language=shown: signs=:"},
		{name: "subtitles for the hard of hearing inside are full dialogue",
			tracks: []collection.Track{eng, hearingImpaired(textSubtitle("por")), besideFilm(textSubtitle("por"))}, language: "por",
			want: "v.1", wishes: "language=shown: signs=:"},
		{name: "a base-language full track inside comes before an exact file",
			tracks: []collection.Track{eng, textSubtitle("por"), besideFilm(textSubtitle("por-BR"))}, language: "por-BR",
			want: "v.1", wishes: "language=shown: signs=:"},
		{name: "the file comes before a forced track inside",
			tracks: []collection.Track{eng, forced(textSubtitle("por")), besideFilm(textSubtitle("por"))}, language: "por",
			want: "v-file2.0", wishes: "language=shown: signs=:"},
		{name: "even before a forced track of the exact language",
			tracks: []collection.Track{eng, forced(textSubtitle("por-BR")), besideFilm(textSubtitle("por"))}, language: "por-BR",
			want: "v-file2.0", wishes: "language=shown: signs=:"},
		{name: "the file comes before a track titled signs and songs",
			tracks: []collection.Track{eng, titled("Signs & Songs", textSubtitle("por")), besideFilm(textSubtitle("por"))}, language: "por",
			want: "v-file2.0", wishes: "language=shown: signs=:"},
		// Tracks inside the film keep their own order, so here the file isn't
		// reached: a full track is inside, and a forced one outranks it.
		{name: "a forced exact track still beats a full base-language one inside, and the file is not used",
			tracks:   []collection.Track{eng, textSubtitle("por"), forced(textSubtitle("por-BR")), besideFilm(textSubtitle("por-BR"))},
			language: "por-BR",
			want:     "v.2", wishes: "language=shown: signs=:"},
		{name: "a track inside that can't be sent gives way to the file",
			tracks: []collection.Track{eng, pictureSubtitle("por"), besideFilm(textSubtitle("por"))}, language: "por",
			want: "v-file2.0", wishes: "language=shown: signs=:"},
		{name: "a file that can't be read gives way to the forced track",
			tracks:   []collection.Track{eng, forced(textSubtitle("por")), titled(unreadableMark, besideFilm(textSubtitle("por")))},
			language: "por",
			want:     "v.1", wishes: "language=shown: signs=:"},
		{name: "a file that can't be read leaves the wish unmet",
			tracks: []collection.Track{eng, titled(unreadableMark, besideFilm(textSubtitle("por")))}, language: "por",
			want: "", wishes: "language=not-delivered:v-file1.0 signs=:"},
		{name: "a file for the hard of hearing is full dialogue",
			tracks: []collection.Track{eng, forced(textSubtitle("por")), hearingImpaired(besideFilm(textSubtitle("por")))}, language: "por",
			want: "v-file2.0", wishes: "language=shown: signs=:"},
		{name: "a plain file before one for the hard of hearing",
			tracks: []collection.Track{eng, hearingImpaired(besideFilm(textSubtitle("por"))), besideFilm(textSubtitle("por"))}, language: "por",
			want: "v-file2.0", wishes: "language=shown: signs=:"},
		{name: "the file of the exact language first",
			tracks: []collection.Track{eng, besideFilm(textSubtitle("por")), besideFilm(textSubtitle("por-BR"))}, language: "por-BR",
			want: "v-file2.0", wishes: "language=shown: signs=:"},
		{name: "a file of no known language is never chosen",
			tracks: []collection.Track{eng, besideFilm(textSubtitle(""))}, language: "por",
			want: "", wishes: "language=no-track: signs=:"},
		{name: "a file named forced is never full dialogue",
			tracks: []collection.Track{eng, forced(besideFilm(textSubtitle("por")))}, language: "por",
			want: "", wishes: "language=no-track: signs=:"},
		{name: "a file titled forced is never full dialogue",
			tracks: []collection.Track{eng, titled("Forced", besideFilm(textSubtitle("por")))}, language: "por",
			want: "", wishes: "language=no-track: signs=:"},
		{name: "a file named as commentary is never chosen",
			tracks: []collection.Track{eng, commentaryTrack(besideFilm(textSubtitle("por")))}, language: "por",
			want: "", wishes: "language=no-track: signs=:"},
		{name: "a picture file beside the film is never chosen",
			tracks: []collection.Track{eng, besideFilm(pictureSubtitle("por"))}, language: "por",
			want: "", wishes: "language=no-track: signs=:"},
		{name: "when needed, no file over a sound in the language",
			tracks: []collection.Track{eng, besideFilm(textSubtitle("eng"))}, language: "eng", mode: "when-needed",
			want: "", wishes: "language=not-needed: signs=:"},
		{name: "when needed, the file over another language",
			tracks: []collection.Track{eng, besideFilm(textSubtitle("por"))}, language: "por", mode: "when-needed",
			want: "v-file1.0", wishes: "language=shown: signs=:"},
		{name: "the file shows in place of signs",
			tracks:   []collection.Track{eng, forced(textSubtitle("eng")), besideFilm(textSubtitle("por"))},
			language: "por", signs: true,
			want: "v-file2.0", wishes: "language=shown: signs=:"},
		{name: "with no file, an unmet wish names the best track inside as before",
			tracks: []collection.Track{eng, pictureSubtitle("por"), forced(pictureSubtitle("por-BR"))}, language: "por-BR",
			want: "", wishes: "language=not-delivered:v.2 signs=:"},
		{name: "a picked track wins over the file",
			tracks:   []collection.Track{eng, textSubtitle("eng"), besideFilm(textSubtitle("por"))},
			language: "por", pick: "v.1",
			want: "v.1", wishes: "none"},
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

// The version ranking reads whether the language wish was met, and a file
// beside the film meets it as a track inside does.
func TestAFileBesideTheFilmCountsInTheChoiceOfVersionAsATrackInsideDoes(t *testing.T) {
	for name, track := range map[string]collection.Track{"inside": textSubtitle("por"), "beside": besideFilm(textSubtitle("por"))} {
		version, found := wishVersion("v", 1080, soundTrack("eng", true), track)
		request := Request{Versions: []collection.Version{version}, Device: wishDevice(), PreferredSubtitleLanguage: "por"}
		each := assess(request, version, []collection.Copy{found})
		softPicks(request, &each)
		if !deliveredBy(request.Device, each).subtitleHintMet {
			t.Errorf("%s: the ranking is told the wish is unmet", name)
		}
	}
}

// A file belongs to one stored copy, and a wish never moves the Play to it.
func TestAWishNeverChangesWhichCopyIsPlayed(t *testing.T) {
	version, found := wishVersion("v", 1080, soundTrack("eng", true), besideFilm(textSubtitle("por")))
	without := withoutFiles(found)
	request := Request{Versions: []collection.Version{version}, Device: wishDevice(), PreferredSubtitleLanguage: "por"}
	each := assess(request, version, []collection.Copy{without, found})
	softPicks(request, &each)
	each.settleSubtitle(request, false)
	if each.copy.ID != without.ID || each.picks.subtitle.ID != "" {
		t.Errorf("played copy %q with subtitle %q, want the first copy and none", each.copy.ID, each.picks.subtitle.ID)
	}
	if each.wishes.Language != wishNotDelivered {
		t.Errorf("language wish %q, want it unmet", each.wishes.Language)
	}
}

// Each sound gives a file beside the film the answer a new Play with that sound
// would.
func TestEachSoundGivesAFileBesideTheFilmTheAnswerANewPlayWould(t *testing.T) {
	version, found := wishVersion("v", 1080,
		soundTrack("eng", true), soundTrack("por", false), soundTrack("fra", false),
		forced(textSubtitle("por")), besideFilm(textSubtitle("por")))
	for _, unselectedText := range []bool{true, false} {
		device := wishDevice()
		device.Subtitles.UnselectedText = unselectedText
		request := Request{Versions: []collection.Version{version}, Device: device,
			PreferredSubtitleLanguage: "por", SubtitleMode: "when-needed", ShowSigns: true}
		started := decideWishes(t, request, found)
		for _, sent := range started.Audio {
			again := request
			again.AudioTrackID = &sent.TrackID
			each := assess(again, version, []collection.Copy{found})
			softPicks(again, &each)
			each.settleSubtitle(again, false)
			if sent.AutomaticSubtitleTrackID != each.picks.subtitle.ID {
				t.Errorf("unselectedText %t: %s says %q, a Play with it shows %q",
					unselectedText, sent.TrackID, sent.AutomaticSubtitleTrackID, each.picks.subtitle.ID)
			}
		}
		// The file is what this Play shows over the English sound, so only a
		// sound that would call for another needs a new Play.
		if started.SelectedSubtitleTrackID != "v-file4.0" || started.Audio[0].AutomaticSubtitleNeedsNewPlay {
			t.Errorf("unselectedText %t: shows %q, entry %+v", unselectedText, started.SelectedSubtitleTrackID, started.Audio[0])
		}
	}
}

// A film converted for its default sound may be sent as it is for another, and
// then a track inside it shows where the converted playback has only the file
// beside it. The entry for that sound says what the new Play would.
func TestASoundTheFileItselfCanBeSentForNamesWhatThatPlayWouldShow(t *testing.T) {
	version, found := wishVersion("v", 1080,
		collection.Track{Kind: "audio", Codec: "dts", Channels: 6, Language: "eng", Default: true},
		soundTrack("jpn", false), pictureSubtitle("por"), besideFilm(textSubtitle("por")))
	device := wishDevice()
	device.File.SubtitlesByContainer = map[string][]string{"mkv": {"hdmv_pgs_subtitle"}}
	request := Request{Versions: []collection.Version{version}, Device: device, PreferredSubtitleLanguage: "por"}

	chosen := assess(request, version, []collection.Copy{found})
	chosen.refusal, chosen.conversion = "", &conversion{soundID: "v.0"}
	chosen.settleSubtitle(request, true)
	if chosen.picks.subtitle.ID != "v-file3.0" {
		t.Fatalf("the converted playback shows %q, want the file", chosen.picks.subtitle.ID)
	}
	started := Started{Audio: []TrackSent{{TrackID: "v.0"}, {TrackID: "v.1"}},
		Subtitles: []TrackSent{{TrackID: "v.2", Delivery: "unavailable"}, {TrackID: "v-file3.0", Delivery: "webvtt"}}}
	markAutomaticSubtitles(request, chosen, &started)
	for at, want := range []string{"v-file3.0 false", "v.2 true"} {
		sent := started.Audio[at]
		if got := fmt.Sprintf("%s %t", sent.AutomaticSubtitleTrackID, sent.AutomaticSubtitleNeedsNewPlay); got != want {
			t.Errorf("sound %s says %q, want %q", sent.TrackID, got, want)
		}
	}
}

// A player that takes subtitles it did not select can show the file after a
// switch of sound; another needs a new Play for it.
func TestAFileNamedForAnotherSoundSaysWhetherItNeedsANewPlay(t *testing.T) {
	version, found := wishVersion("v", 1080,
		soundTrack("por", true), soundTrack("eng", false), besideFilm(textSubtitle("por")))
	for _, unselectedText := range []bool{true, false} {
		device := wishDevice()
		device.Subtitles.UnselectedText = unselectedText
		request := Request{Versions: []collection.Version{version}, Device: device,
			PreferredSubtitleLanguage: "por", SubtitleMode: "when-needed"}
		english := decideWishes(t, request, found).Audio[1]
		if english.AutomaticSubtitleTrackID != "v-file2.0" || english.AutomaticSubtitleNeedsNewPlay == unselectedText {
			t.Errorf("unselectedText %t: the English sound says %q, needs a new Play %t",
				unselectedText, english.AutomaticSubtitleTrackID, english.AutomaticSubtitleNeedsNewPlay)
		}
	}
}

// With no worker to make WebVTT, the file is passed over and Play carries on.
func TestNoWorkerPassesOverAFileBesideTheFilm(t *testing.T) {
	version, found := wishVersion("v", 1080,
		soundTrack("eng", true), forced(textSubtitle("por")), besideFilm(textSubtitle("por")))
	request := Request{Versions: []collection.Version{version}, Device: wishDevice(), PreferredSubtitleLanguage: "por"}
	each := assess(request, version, []collection.Copy{found})
	softPicks(request, &each)
	if each.picks.subtitle.ID != "v-file2.0" {
		t.Fatalf("chose %q, want the file", each.picks.subtitle.ID)
	}
	each.fallbackHintSubtitleWithoutWebVTT(request)
	if each.refusal != "" || each.picks.subtitle.ID != "v.1" || each.webVTT != nil {
		t.Errorf("without a worker: %q with WebVTT %v (refused %q), want the forced track inside",
			each.picks.subtitle.ID, each.webVTT, each.refusal)
	}
}

// The same where the app named a track inside as one it can't play: the
// converted playback still sends it as WebVTT, and a new Play that sends the
// film as it is doesn't, so that Play would show the file.
func TestASoundSentAsItIsNamesTheFileThatPlayWouldShow(t *testing.T) {
	version, found := wishVersion("v", 1080,
		collection.Track{Kind: "audio", Codec: "dts", Channels: 6, Language: "eng", Default: true},
		soundTrack("jpn", false), textSubtitle("por"), besideFilm(textSubtitle("por")))
	device := wishDevice()
	failed := "v.2"
	device.CannotPlay = []CannotPlay{{VersionID: "v", TrackID: &failed}}
	request := Request{Versions: []collection.Version{version}, Device: device, PreferredSubtitleLanguage: "por"}

	chosen := assess(request, version, []collection.Copy{found})
	chosen.refusal, chosen.conversion = "", &conversion{soundID: "v.0"}
	chosen.settleSubtitle(request, true)
	if chosen.picks.subtitle.ID != "v.2" {
		t.Fatalf("the converted playback shows %q, want the track inside", chosen.picks.subtitle.ID)
	}
	started := Started{Audio: []TrackSent{{TrackID: "v.0"}, {TrackID: "v.1"}},
		Subtitles: []TrackSent{{TrackID: "v.2", Delivery: "webvtt"}, {TrackID: "v-file3.0", Delivery: "unavailable"}}}
	markAutomaticSubtitles(request, chosen, &started)
	for at, want := range []string{"v.2 false", "v-file3.0 true"} {
		sent := started.Audio[at]
		if got := fmt.Sprintf("%s %t", sent.AutomaticSubtitleTrackID, sent.AutomaticSubtitleNeedsNewPlay); got != want {
			t.Errorf("sound %s says %q, want %q", sent.TrackID, got, want)
		}
	}
}

// The sound playing keeps what this Play selected, and another sound is sent as
// it is only where a new Play for it would be: not with a rendition picked, nor
// under a cap the file is too slow to start at.
func TestEachSoundNamesWhatItsOwnPlayWouldShow(t *testing.T) {
	version, found := wishVersion("v", 1080,
		soundTrack("eng", true), soundTrack("jpn", false), pictureSubtitle("por"), besideFilm(textSubtitle("por")))
	device := wishDevice()
	device.File.SubtitlesByContainer = map[string][]string{"mkv": {"hdmv_pgs_subtitle"}}
	rendition := "original"
	cases := []struct {
		name      string
		rendition *string
		cap, init int64
		other     string // what the sound not playing is named
	}{
		{name: "the film sent as it is for the other sound", other: "v.2"},
		{name: "a picked rendition", rendition: &rendition, other: "v-file3.0"},
		{name: "under a cap the file fits", cap: 8_000_000, init: 1_000, other: "v.2"},
		{name: "under a cap the file starts too slowly", cap: 8_000_000, init: 20_000_000, other: "v-file3.0"},
	}
	for _, test := range cases {
		request := Request{Versions: []collection.Version{version}, Device: device, PreferredSubtitleLanguage: "por",
			RenditionID: test.rendition, MaxBitrate: test.cap}
		copied := found
		copied.Peak = media.Peak{Bps: 1_000_000, VideoBps: 900_000, InitBytes: test.init}
		chosen := assess(Request{Versions: request.Versions, Device: device}, version, []collection.Copy{copied})
		chosen.refusal, chosen.conversion = "", &conversion{soundID: "v.0"}
		chosen.settleSubtitle(request, true)
		started := Started{Audio: []TrackSent{{TrackID: "v.0"}, {TrackID: "v.1"}}}
		markAutomaticSubtitles(request, chosen, &started)
		if playing := started.Audio[0].AutomaticSubtitleTrackID; playing != chosen.picks.subtitle.ID || playing != "v-file3.0" {
			t.Errorf("%s: the sound playing is named %q, this Play shows %q", test.name, playing, chosen.picks.subtitle.ID)
		}
		if other := started.Audio[1].AutomaticSubtitleTrackID; other != test.other {
			t.Errorf("%s: the other sound is named %q, want %q", test.name, other, test.other)
		}
	}
}

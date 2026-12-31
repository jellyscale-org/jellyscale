package collection

import (
	"encoding/json"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
)

func TestMatchingEmbeddedTextIndex(t *testing.T) {
	reading := media.Reading{
		Tracks: []media.Track{
			{Index: 0, Kind: "video", Codec: "h264"},
			{Index: 1, Kind: "audio", Codec: "aac", Language: "eng"},
			{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Commentary: true, Title: "Director commentary"},
			{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
			{Index: 4, Kind: "subtitle", Codec: "subrip", Text: true, Language: "fre", Unreadable: true},
			{Index: 5, Kind: "subtitle", Codec: "subrip", Text: true, Language: "spa", Beside: true},
			{Index: 6, Kind: "subtitle", Codec: "subrip", Text: true, Language: "jpn"},
		},
	}

	tests := []struct {
		name            string
		preferredLang   string
		includeDefault  bool
		allowCommentary bool
		want            int
	}{
		{name: "exact language skips commentary", preferredLang: "en", want: 3},
		{name: "commentary allowed returns first match", preferredLang: "en", allowCommentary: true, want: 2},
		{name: "base tag matches region variant", preferredLang: "ja-JP", want: 6},
		{name: "unreadable track skipped", preferredLang: "fre", want: -1},
		{name: "beside track ignored for embedded pass", preferredLang: "spa", want: -1},
		{name: "unmatched language queues nothing", preferredLang: "deu", want: -1},
		{name: "empty language with includeDefault returns first embedded text", includeDefault: true, want: 2},
		{name: "empty language without includeDefault queues nothing", want: -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchingEmbeddedTextIndex(reading, tc.preferredLang, tc.includeDefault, tc.allowCommentary); got != tc.want {
				t.Fatalf("matchingEmbeddedTextIndex(%q, %v, %v) = %d, want %d",
					tc.preferredLang, tc.includeDefault, tc.allowCommentary, got, tc.want)
			}
		})
	}
}

func TestNeedsEpisodeImages(t *testing.T) {
	reading := media.Reading{
		Tracks: []media.Track{
			{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng", Commentary: true},
			{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "jpn"},
			{Index: 4, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "fre"},
			{Index: 5, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "spa", Default: true},
		},
	}
	indexed := library.ImageCues{
		4: {Points: [][4]int64{{1000 * 10_000, 4096, 0, 0}}},
	}

	if needsEpisodeImages("mkv", reading, indexed, "eng", false, false) {
		t.Fatal("commentary-only bitmap matched without allowCommentary")
	}
	if !needsEpisodeImages("mkv", reading, indexed, "eng", false, true) {
		t.Fatal("commentary bitmap did not match when allowCommentary=true")
	}
	if !needsEpisodeImages("mkv", reading, indexed, "ja", false, false) {
		t.Fatal("cue-less matching bitmap track did not qualify")
	}
	if needsEpisodeImages("mkv", reading, indexed, "fre", false, false) {
		t.Fatal("indexed MKV bitmap track qualified unexpectedly")
	}
	if !needsEpisodeImages("ts", reading, indexed, "fre", false, false) {
		t.Fatal("non-MKV bitmap track should qualify")
	}
	if needsEpisodeImages("mkv", reading, indexed, "deu", false, false) {
		t.Fatal("unmatched preferred language should not qualify")
	}
	if !needsEpisodeImages("mkv", reading, indexed, "", true, false) {
		t.Fatal("includeDefault should match default cue-less bitmap track")
	}
	if needsEpisodeImages("mkv", reading, indexed, "", false, false) {
		t.Fatal("no language and includeDefault=false should not qualify")
	}
}

func TestMatchingAudioTrackIndex(t *testing.T) {
	reading := media.Reading{
		Tracks: []media.Track{
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng"},
			{Index: 2, Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Commentary: true, Title: "Director commentary"},
			{Index: 3, Kind: "audio", Codec: "eac3", Channels: 6, Language: "en-GB"},
			{Index: 4, Kind: "audio", Codec: "eac3", Channels: 6, Language: "en-US"},
			{Index: 5, Kind: "audio", Codec: "flac", Channels: 2, Language: "jpn", AudioDescription: true},
			{Index: 6, Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn", Beside: true},
		},
	}

	if got := matchingAudioTrackIndex(reading, "en-US"); got != 4 {
		t.Fatalf("en-US matched %d, want exact tag 4", got)
	}
	if got := matchingAudioTrackIndex(reading, "en"); got != 1 {
		t.Fatalf("en matched %d, want exact tag 1", got)
	}
	if got := matchingAudioTrackIndex(reading, "en-AU"); got != 3 {
		t.Fatalf("en-AU matched %d, want higher-channel base match 3", got)
	}
	if got := matchingAudioTrackIndex(reading, "jpn"); got != -1 {
		t.Fatalf("jpn matched %d, want -1 (skipping AD and beside)", got)
	}
	if got := matchingAudioTrackIndex(reading, ""); got != -1 {
		t.Fatalf("empty preference matched %d, want -1", got)
	}
}

func TestBesideMatchesPreference(t *testing.T) {
	makeRaw := func(track media.Track) []byte {
		b, err := json.Marshal(media.Reading{Tracks: []media.Track{track}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	eng := makeRaw(media.Track{Kind: "subtitle", Text: true, Language: "eng"})
	comm := makeRaw(media.Track{Kind: "subtitle", Text: true, Language: "eng", Title: "Director Commentary"})
	unreadable := makeRaw(media.Track{Kind: "subtitle", Text: true, Language: "eng", Unreadable: true})
	image := makeRaw(media.Track{Kind: "subtitle", Image: true, Language: "eng"})

	if !besideMatchesPreference(eng, "en", false, false) {
		t.Fatal("eng beside track should match en")
	}
	if besideMatchesPreference(eng, "fre", false, false) {
		t.Fatal("eng beside track should not match fre")
	}
	if besideMatchesPreference(comm, "en", false, false) {
		t.Fatal("commentary beside track should not match without allowCommentary")
	}
	if !besideMatchesPreference(comm, "en", false, true) {
		t.Fatal("commentary beside track should match when allowCommentary=true")
	}
	if !besideMatchesPreference(eng, "", true, false) {
		t.Fatal("eng beside track should match includeDefault=true")
	}
	if besideMatchesPreference(unreadable, "en", true, true) {
		t.Fatal("unreadable beside track should not match")
	}
	if besideMatchesPreference(image, "en", true, true) {
		t.Fatal("image beside track should not match")
	}
}

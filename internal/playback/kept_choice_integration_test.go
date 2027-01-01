//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// titledTracks is a 4 s H.264 film with an AAC sound for each of sounds and, beside
// them inside, a text subtitle for each of lines. Each is "language" or
// "language title"; the first sound is the default.
func titledTracks(t *testing.T, ext, size string, sounds, lines []string) []byte {
	t.Helper()
	srt := filepath.Join(t.TempDir(), "lines.srt")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\nwords\n")
	args := []string{"-f", "lavfi", "-i", "color=c=teal:size=" + size + ":rate=24:duration=4"}
	for range sounds {
		args = append(args, "-f", "lavfi", "-i", "sine=duration=4")
	}
	for range lines {
		args = append(args, "-i", srt)
	}
	for input := range 1 + len(sounds) + len(lines) {
		args = append(args, "-map", strconv.Itoa(input))
	}
	tagged := func(kind string, described []string) {
		for index, each := range described {
			stream := kind + ":" + strconv.Itoa(index)
			language, title, _ := strings.Cut(each, " ")
			args = append(args, "-metadata:s:"+stream, "language="+language, "-metadata:s:"+stream, "title="+title,
				"-metadata:s:"+stream, "handler_name="+title, "-disposition:"+stream, map[bool]string{true: "default", false: "0"}[kind == "a" && index == 0])
		}
	}
	tagged("a", sounds)
	tagged("s", lines)
	text := "copy"
	if ext == ".mp4" {
		text = "mov_text"
	}
	return made(t, ext, append(args, "-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48",
		"-sc_threshold", "0", "-c:a", "aac", "-c:s", text)...)
}

type keptPlay struct {
	ID                      string            `json:"id"`
	VersionID               string            `json:"versionId"`
	Delivery                string            `json:"delivery"`
	SelectedAudioTrackID    string            `json:"selectedAudioTrackId"`
	SelectedSubtitleTrackID string            `json:"selectedSubtitleTrackId"`
	SubtitleWishes          map[string]string `json:"subtitleWishes"`
	KeptChoice              map[string]string `json:"keptChoice"`
}

// playsKept plays the title with the fields, ends the playback and answers what
// was said of it.
func (deploy *rig) playsKept(title string, device map[string]any, fields map[string]any) keptPlay {
	deploy.t.Helper()
	request := map[string]any{"titleId": title, "device": device}
	for field, value := range fields {
		request[field] = value
	}
	var got keptPlay
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	deploy.finish(got.ID)
	return got
}

// keeps stores the profile's choice for the title.
func (deploy *rig) keeps(title string, picks map[string]any) map[string]any {
	deploy.t.Helper()
	var kept map[string]any
	deploy.decode(deploy.send(http.MethodPut, "/api/v1/titles/"+title+"/track-picks", deploy.credential, picks), http.StatusOK, &kept)
	return kept
}

// trackIDs are the ids of the title's one version's sounds and subtitles, in the
// file's order.
func (deploy *rig) trackIDs(title string) (sounds, lines []string) {
	deploy.t.Helper()
	for _, track := range deploy.onlyVersion(title).Tracks {
		switch track.Kind {
		case "audio":
			sounds = append(sounds, track.ID)
		case "subtitle":
			lines = append(lines, track.ID)
		}
	}
	return sounds, lines
}

func wantKept(t *testing.T, what string, got keptPlay, sound, subtitle string, choice map[string]string) {
	t.Helper()
	if got.SelectedAudioTrackID != sound || got.SelectedSubtitleTrackID != subtitle || !reflect.DeepEqual(got.KeptChoice, choice) {
		t.Errorf("%s: sound %q subtitle %q keptChoice %v, want %q %q %v",
			what, got.SelectedAudioTrackID, got.SelectedSubtitleTrackID, got.KeptChoice, sound, subtitle, choice)
	}
}

var bothUsed = map[string]string{"audio": "used", "subtitles": "used"}

// Play applies the profile's kept choice itself: after a track the request
// names, before the saved languages, for that profile alone.
func TestPlayAppliesTheKeptChoice(t *testing.T) {
	deploy := started(t, map[string][]byte{"Signed Tide (2004).mkv": signedFilm(t)})
	title, eng, por, subEng, signs, subPor := wishedFilm(t, deploy)
	saved := map[string]any{"preferredAudioLanguage": "eng", "preferredSubtitleLanguage": "eng", "showSigns": true}

	if got := deploy.playsKept(title, phone(), nil); got.KeptChoice != nil {
		t.Errorf("nothing kept: keptChoice %v", got.KeptChoice)
	}
	deploy.keeps(title, map[string]any{"audioTrackId": por, "subtitleTrackId": subPor})
	got := deploy.playsKept(title, phone(), saved)
	wantKept(t, "the kept choice", got, por, subPor, bothUsed)
	if got.SubtitleWishes != nil {
		t.Errorf("a kept subtitle was used, so nothing is wished: %v", got.SubtitleWishes)
	}
	wantKept(t, "a sound named on Play", deploy.playsKept(title, phone(), map[string]any{"audioTrackId": eng}),
		eng, subPor, map[string]string{"subtitles": "used"})
	wantKept(t, "a subtitle named on Play", deploy.playsKept(title, phone(), map[string]any{"subtitleTrackId": subEng}),
		por, subEng, map[string]string{"audio": "used"})
	wantKept(t, "off said on Play", deploy.playsKept(title, phone(), map[string]any{"subtitlesOff": true}),
		por, "", map[string]string{"audio": "used"})
	// A kept sound alone leaves the saved languages to choose the subtitle.
	deploy.keeps(title, map[string]any{"audioTrackId": por})
	wantKept(t, "a kept sound alone", deploy.playsKept(title, phone(), saved), por, subEng, map[string]string{"audio": "used"})
	wantKept(t, "signs of the kept sound", deploy.playsKept(title, phone(), map[string]any{"showSigns": true}),
		por, "", map[string]string{"audio": "used"})

	// Kept Off shows nothing, signs included, and stands apart from no choice.
	kept := deploy.keeps(title, map[string]any{"subtitlesOff": true})
	if kept["subtitlesOff"] != true || kept["subtitleTrackId"] != nil {
		t.Errorf("a kept Off reads back %v", kept)
	}
	got = deploy.playsKept(title, phone(), saved)
	wantKept(t, "kept off", got, eng, "", map[string]string{"subtitles": "used"})
	if got.SubtitleWishes != nil {
		t.Errorf("kept off wishes nothing: %v", got.SubtitleWishes)
	}
	wantKept(t, "a subtitle named over a kept off", deploy.playsKept(title, phone(), map[string]any{"subtitleTrackId": signs}),
		"", signs, nil)
	refused := deploy.send(http.MethodPut, "/api/v1/titles/"+title+"/track-picks", deploy.credential,
		map[string]any{"subtitlesOff": true, "subtitleTrackId": subPor})
	wantRefused(t, "off beside a subtitle", refused, http.StatusBadRequest, "invalid-request", "update-app")

	// No other profile is given it, and a choice can be taken back.
	deploy.keeps(title, map[string]any{"audioTrackId": por})
	first, second := profilePair(t, deploy, deploy.credential)
	selectProfileTo(t, deploy.base, deploy.credential, second)
	if got := deploy.playsKept(title, phone(), nil); got.KeptChoice != nil || got.SelectedAudioTrackID != "" {
		t.Errorf("another profile: %q %v", got.SelectedAudioTrackID, got.KeptChoice)
	}
	selectProfileTo(t, deploy.base, deploy.credential, first)
	deploy.keeps(title, map[string]any{})
	if got := deploy.playsKept(title, phone(), nil); got.KeptChoice != nil {
		t.Errorf("taken back: %v", got.KeptChoice)
	}
}

// A Play read before the device moved to another profile applies the choice of
// the profile it starts as.
func TestAPlayThatChangesProfileAppliesThatProfilesKeptChoice(t *testing.T) {
	deploy := started(t, map[string][]byte{"Signed Tide (2004).mkv": signedFilm(t)}, withOptions(rigOptions{deleteEvery: time.Hour}))
	title, _, por, _, _, subPor := wishedFilm(t, deploy)
	deploy.keeps(title, map[string]any{"audioTrackId": por})
	who := whoOf(t, deploy, deploy.credential)
	_, second := profilePair(t, deploy, deploy.credential)
	selectProfileTo(t, deploy.base, deploy.credential, second)
	deploy.keeps(title, map[string]any{"subtitleTrackId": subPor})

	got, err := deploy.apiService.Start(context.Background(), who, playOf(t, deploy, title, phone()))
	if err != nil {
		t.Fatal(err)
	}
	if got.SelectedAudioTrackID != "" || got.SelectedSubtitleTrackID != subPor || got.KeptChoice == nil ||
		got.KeptChoice.Audio != "" || got.KeptChoice.Subtitles != "used" {
		t.Errorf("sound %q subtitle %q keptChoice %+v, want the second profile's subtitle alone",
			got.SelectedAudioTrackID, got.SelectedSubtitleTrackID, got.KeptChoice)
	}
}

// A show's choice is kept under the show and follows to its other episodes by
// language and purpose; a film keeps no commentary.
func TestAKeptChoiceFollowsAShowAndAFilmKeepsNoCommentary(t *testing.T) {
	const show = "Kept Reef (2004)/Season 01/Kept Reef S01E0"
	first := titledTracks(t, ".mkv", "320x180",
		[]string{"eng", "por", "eng Commentary by the cast"}, []string{"eng", "por"})
	deploy := started(t, map[string][]byte{
		show + "1 - One.mkv": first,
		show + "2 - Two.mkv": titledTracks(t, ".mkv", "320x180",
			[]string{"eng", "eng Commentary by the director", "eng Commentary by the cast", "por"}, []string{"por", "eng"}),
		"Remarked Reef (2004).mkv": first,
	})
	reef, episodes := deploy.showID("Kept Reef"), deploy.episodeIDs("Kept Reef")
	oneSounds, oneLines := deploy.trackIDs(episodes["One"])
	twoSounds, twoLines := deploy.trackIDs(episodes["Two"])

	deploy.keeps(reef, map[string]any{"audioTrackId": oneSounds[1], "subtitleTrackId": oneLines[1]})
	wantKept(t, "the episode picked in", deploy.playsKept(episodes["One"], phone(), nil), oneSounds[1], oneLines[1], bothUsed)
	wantKept(t, "the next episode", deploy.playsKept(episodes["Two"], phone(), nil), twoSounds[3], twoLines[0], bothUsed)
	deploy.keeps(reef, map[string]any{"audioTrackId": oneSounds[2]})
	wantKept(t, "a show's commentary", deploy.playsKept(episodes["Two"], phone(), nil), twoSounds[2], "",
		map[string]string{"audio": "used"})

	film := deploy.filmID("Remarked Reef")
	sounds, _ := deploy.trackIDs(film)
	if got := deploy.keeps(film, map[string]any{"audioTrackId": sounds[2]}); got["audioTrackId"] != nil {
		t.Errorf("a film kept its commentary: %v", got)
	}
	deploy.keeps(film, map[string]any{"audioTrackId": sounds[1]})
	if got := deploy.keeps(film, map[string]any{"audioTrackId": sounds[2]}); got["audioTrackId"] != sounds[1] {
		t.Errorf("a film's commentary replaced the sound kept before: %v", got)
	}
	wantKept(t, "a film", deploy.playsKept(film, phone(), nil), sounds[1], "", map[string]string{"audio": "used"})
}

// A kept choice never refuses a Play: where it cannot be sent, the Play goes on
// without it and names the track.
func TestAKeptChoiceThatCannotBeSentDoesNotRefusePlay(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Direct Reef (2004).mp4": titledTracks(t, ".mp4", "320x180", []string{"eng", "por"}, []string{"eng"}),
	})
	title := deploy.filmID("Direct Reef")
	sounds, lines := deploy.trackIDs(title)
	deploy.keeps(title, map[string]any{"audioTrackId": sounds[1], "subtitleTrackId": lines[0]})
	got := deploy.playsKept(title, mp4Browser(), nil)
	if got.Delivery != "hls" {
		t.Errorf("sent as %s, want a copy with the kept sound", got.Delivery)
	}
	wantKept(t, "with a worker", got, sounds[1], lines[0], bothUsed)

	deploy.stopWorker()
	got = deploy.playsKept(title, mp4Browser(), map[string]any{"preferredAudioLanguage": "eng"})
	if got.Delivery != "file" {
		t.Errorf("without a worker sent as %s", got.Delivery)
	}
	want := map[string]string{"audio": "not-delivered", "audioTrackId": sounds[1], "subtitles": "not-delivered", "subtitleTrackId": lines[0]}
	if got.SelectedSubtitleTrackID != "" || !reflect.DeepEqual(got.KeptChoice, want) {
		t.Errorf("without a worker: subtitle %q keptChoice %v, want none and %v", got.SelectedSubtitleTrackID, got.KeptChoice, want)
	}
	decodePicks(t, "the choice that could not be sent",
		deploy.send(http.MethodGet, "/api/v1/titles/"+title+"/track-picks", deploy.credential, nil).body, sounds[1], lines[0])
}

// The kept sound chooses among versions, and is matched against the version a
// Play ends up with when the file of the one it chose is gone.
func TestAKeptChoiceIsMatchedAgainstTheVersionPlayChoosesAgain(t *testing.T) {
	const name = "Twice Reef (2004)/Twice Reef (2004) - "
	deploy := started(t, map[string][]byte{
		name + "180p.mkv":       titledTracks(t, ".mkv", "320x180", []string{"eng"}, nil),
		name + "120p.mkv":       titledTracks(t, ".mkv", "214x120", []string{"eng", "por"}, nil),
		"Other Reef (2004).mkv": clip(t, ".mkv", "green", 180),
	}, patient())
	title := deploy.filmID("Twice Reef")
	larger, smaller := deploy.versionOfHeight(title, 180), deploy.versionOfHeight(title, 120)
	var por string
	for _, each := range deploy.versions(title) {
		for _, track := range each.Tracks {
			if track.Language == "por" {
				por = track.ID
			}
		}
	}
	deploy.keeps(title, map[string]any{"audioTrackId": por})
	got := deploy.playsKept(title, phone(), nil)
	if got.VersionID != smaller {
		t.Errorf("played %s, want the version with the kept sound, %s", got.VersionID, smaller)
	}
	wantKept(t, "the version with it", got, por, "", map[string]string{"audio": "used"})

	deploy.stopWorker()
	deploy.remove(name + "120p.mkv")
	got = deploy.playsKept(title, phone(), nil)
	if got.VersionID != larger {
		t.Errorf("played %s, want the version whose file is there, %s", got.VersionID, larger)
	}
	wantKept(t, "the version chosen again", got, "", "", map[string]string{"audio": "no-match"})
}

// getUnconvertedPictures counts the kept sound: where only a re-encode sends it,
// no picture is said to reach the device unconverted.
func TestUnconvertedPicturesCountTheKeptSound(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Held Reef (2004).mp4": titledTracks(t, ".mp4", "320x180", []string{"eng", "por"}, nil),
	}, patient())
	title := deploy.filmID("Held Reef")
	sounds, _ := deploy.trackIDs(title)
	// With nowhere to cut a copy, only a re-encode sends the second sound.
	deploy.sql(`UPDATE readings SET keyframes = NULL`)
	unconverted := func() string {
		got := deploy.send(http.MethodPost, "/api/v1/unconverted-pictures", deploy.credential,
			map[string]any{"titleIds": []string{title}, "device": mp4Browser()})
		if got.status != http.StatusOK {
			t.Fatalf("unconverted pictures: %d %s", got.status, got.body)
		}
		return string(got.body)
	}
	if before := unconverted(); !strings.Contains(before, `"pictureFormats":[{`) {
		t.Fatalf("with nothing kept the file is sent as it is: %s", before)
	}

	deploy.keeps(title, map[string]any{"audioTrackId": sounds[1]})
	got := deploy.playsKept(title, mp4Browser(), nil)
	wantKept(t, "the kept sound", got, sounds[1], "", map[string]string{"audio": "used"})
	if after := unconverted(); !strings.Contains(after, `"pictureFormats":[]`) {
		t.Errorf("Play re-encodes it for the kept sound, yet: %s", after)
	}

	// With no worker for that re-encode, Play gives the kept sound up and sends
	// the file as it is.
	deploy.stopWorker()
	got = deploy.playsKept(title, mp4Browser(), nil)
	wantKept(t, "no worker", got, "", "", map[string]string{"audio": "not-delivered", "audioTrackId": sounds[1]})
	if after := unconverted(); !strings.Contains(after, `"pictureFormats":[{`) {
		t.Errorf("Play sends it as it is, yet: %s", after)
	}
}

// A kept sound that only a re-encode would carry, and that re-encode losing to
// a smaller version without it, must not cost the better picture as well.
func TestAKeptSoundThatIsNotSentCostsNoPicture(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Twin Reef (2004)/Twin Reef (2004) - large.mp4": titledTracks(t, ".mp4", "640x360", []string{"eng", "por"}, []string{"eng"}),
		"Twin Reef (2004)/Twin Reef (2004) - small.mp4": titledTracks(t, ".mp4", "480x270", []string{"eng"}, nil),
	})
	// With no keyframe index no picture is copied, so a sound the file cannot
	// send as it is takes a re-encode.
	deploy.sql("UPDATE readings SET keyframes = NULL")
	title := deploy.filmID("Twin Reef")
	var large, por, line string
	for _, version := range deploy.versions(title) {
		if version.Picture.Height != 360 {
			continue
		}
		large = version.ID
		for _, track := range version.Tracks {
			switch {
			case track.Kind == "audio" && track.Language == "por":
				por = track.ID
			case track.Kind == "subtitle":
				line = track.ID
			}
		}
	}
	device := with(phone(), "delivery", []string{"file", "hls"})
	device["file"] = map[string]any{"containers": []string{"mp4"}, "choosesAudio": false,
		"subtitlesByContainer": map[string][]string{}}
	playsLarge := func(what string, choice map[string]string) {
		t.Helper()
		got := deploy.playsKept(title, device, nil)
		if got.VersionID != large || got.Delivery != "file" || !reflect.DeepEqual(got.KeptChoice, choice) {
			t.Errorf("%s: version %q delivery %q keptChoice %v, want %q as a file %v",
				what, got.VersionID, got.Delivery, got.KeptChoice, large, choice)
		}
	}
	playsLarge("nothing kept", nil)
	deploy.keeps(title, map[string]any{"subtitleTrackId": line})
	playsLarge("a kept subtitle", map[string]string{"subtitles": "used"})
	deploy.keeps(title, map[string]any{"audioTrackId": por})
	playsLarge("a kept sound", map[string]string{"audio": "not-delivered", "audioTrackId": por})
}

// A move off a version keeps what the kept sound is for, not just its language.
func TestAMoveKeepsWhatTheKeptSoundIsFor(t *testing.T) {
	const played = "Told Tide (2004)/Told Tide (2004) - 180p.mkv"
	sounds := []string{"eng", "eng Audio Description"}
	// With no watching, no scan gets to the deleted file before the job does.
	unwatched := func(deploy *rig) { deploy.lines = append(deploy.lines, "location.films.watch = off") }
	deploy := started(t, map[string][]byte{
		played: titledTracks(t, ".mkv", "320x180", sounds, nil),
		"Told Tide (2004)/Told Tide (2004) - 120p.mkv": titledTracks(t, ".mkv", "214x120", sounds, nil),
	}, patient(), unwatched)
	title := deploy.filmID("Told Tide")
	larger, smaller := deploy.versionOfHeight(title, 180), deploy.versionOfHeight(title, 120)
	var told string
	for _, each := range deploy.versions(title) {
		if each.ID == larger {
			told = each.Tracks[1].ID
		}
	}
	deploy.keeps(title, map[string]any{"audioTrackId": told})
	var playing struct {
		converted
		KeptChoice map[string]string `json:"keptChoice"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": title, "device": mp4Browser()}), http.StatusCreated, &playing)
	if playing.VersionID != larger || playing.KeptChoice["audio"] != "used" {
		t.Fatalf("Play started on version %s, keptChoice %v, want %s with the sound used", playing.VersionID, playing.KeptChoice, larger)
	}
	// The picture is stream 0, the plain sound 1 and the described one 2. With two sounds each is a stream
	// beside the picture's, and the player starts the kept one.
	sound := deploy.defaultSound(playing.converted)
	if len(sound) == 0 {
		t.Fatal("no sound stream beside the picture")
	}
	stored := readStoredPlan(t, openRigPool(t, deploy), playing.ID)
	if got := stored.Streams[path.Dir(sound[0])].Spec.AudioIndex; got != 2 {
		t.Errorf("the player starts sound stream %d, want the described one, 2", got)
	}
	deploy.remove(played)

	// A player follows the move. Where the sound is a stream of its own, the first stream moved to still reads
	// the deleted file, so it moves twice.
	if got := deploy.segmentAfterMoves(playing.converted, "init.mp4"); got.status != http.StatusOK {
		t.Fatalf("a segment after the file is gone: %d %s", got.status, got.body)
	}
	if delivery, _ := fetchDeliveryJSON(t, deploy, playing.ID); delivery.VersionID != smaller {
		t.Fatalf("moved to version %s, want %s", delivery.VersionID, smaller)
	}
	moved := readStoredPlan(t, openRigPool(t, deploy), playing.ID)
	if got := moved.Streams[moved.ActiveStream].Spec.AudioIndex; got != 2 {
		t.Errorf("the move plays sound stream %d, want the described one, 2", got)
	}
}

// A preview is Play's own choice: for the same request it names the version,
// sound and subtitle Play then uses, for that profile alone, and starts nothing.
func TestAPreviewNamesWhatPlayThenUses(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Direct Reef (2004).mp4": titledTracks(t, ".mp4", "320x180", []string{"eng", "por"}, []string{"eng"}),
	}, withOptions(rigOptions{deleteEvery: time.Hour}))
	title := deploy.filmID("Direct Reef")
	sounds, lines := deploy.trackIDs(title)
	previews := func(what, language, sound, subtitle string, choice map[string]string) {
		t.Helper()
		request := playOf(t, deploy, title, mp4Browser())
		request.PreferredAudioLanguage = language
		got, err := deploy.apiService.Preview(context.Background(), whoOf(t, deploy, deploy.credential), request)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		var said map[string]string
		if got.KeptChoice != nil {
			encoded, err := json.Marshal(got.KeptChoice)
			if err == nil {
				err = json.Unmarshal(encoded, &said)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if got.SelectedAudioTrackID != sound || got.SelectedSubtitleTrackID != subtitle || !reflect.DeepEqual(said, choice) {
			t.Errorf("%s: previews sound %q subtitle %q keptChoice %v, want %q %q %v",
				what, got.SelectedAudioTrackID, got.SelectedSubtitleTrackID, said, sound, subtitle, choice)
		}
		fields := map[string]any{}
		if language != "" {
			fields["preferredAudioLanguage"] = language
		}
		played := deploy.playsKept(title, mp4Browser(), fields)
		// Play's answer leaves the file's default sound unnamed.
		if played.SelectedAudioTrackID == "" {
			played.SelectedAudioTrackID = sounds[0]
		}
		if played.VersionID != got.VersionID {
			t.Errorf("%s: previews version %s, plays %s", what, got.VersionID, played.VersionID)
		}
		wantKept(t, what+", played", played, sound, subtitle, choice)
	}

	// Asking about a choice that takes a conversion makes none.
	deploy.keeps(title, map[string]any{"audioTrackId": sounds[1], "subtitleTrackId": lines[0]})
	if _, err := deploy.apiService.Preview(context.Background(), whoOf(t, deploy, deploy.credential),
		playOf(t, deploy, title, mp4Browser())); err != nil {
		t.Fatal(err)
	}
	if made := deploy.count(`SELECT (SELECT count(*) FROM playbacks) + (SELECT count(*) FROM transcode_jobs)`); made != 0 {
		t.Errorf("a preview left %d playbacks and jobs", made)
	}
	previews("a kept sound and subtitle", "", sounds[1], lines[0], bothUsed)
	deploy.keeps(title, map[string]any{"subtitlesOff": true})
	previews("a kept off", "", sounds[0], "", map[string]string{"subtitles": "used"})
	deploy.keeps(title, map[string]any{})
	previews("nothing kept", "", sounds[0], "", nil)
	previews("a saved language", "por", sounds[1], "", nil)

	deploy.keeps(title, map[string]any{"audioTrackId": sounds[1]})
	first, second := profilePair(t, deploy, deploy.credential)
	selectProfileTo(t, deploy.base, deploy.credential, second)
	previews("another profile", "", sounds[0], "", nil)
	selectProfileTo(t, deploy.base, deploy.credential, first)

	deploy.keeps(title, map[string]any{"audioTrackId": sounds[1], "subtitleTrackId": lines[0]})
	deploy.stopWorker()
	previews("a choice that cannot be sent", "", sounds[0], "", map[string]string{
		"audio": "not-delivered", "audioTrackId": sounds[1], "subtitles": "not-delivered", "subtitleTrackId": lines[0]})
}

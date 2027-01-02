//go:build integration

package playback_test

import (
	"net/http"
	"strings"
	"testing"
)

func (deploy *rig) asksPlayability(title string, body map[string]any) answer {
	deploy.t.Helper()
	return deploy.send(http.MethodPost, "/api/v1/titles/"+title+"/playability", deploy.credential, body)
}

// wouldPlay is what getTitlePlayability says Play would use with the wishes, or
// nil where it says nothing of it.
func (deploy *rig) wouldPlay(title string, device, wishes map[string]any) *keptPlay {
	deploy.t.Helper()
	if wishes == nil {
		wishes = map[string]any{}
	}
	var got struct {
		WouldPlay *keptPlay `json:"wouldPlay"`
	}
	deploy.decode(deploy.asksPlayability(title, map[string]any{"device": device, "wouldPlay": wishes}), http.StatusOK, &got)
	return got.WouldPlay
}

// wantPreviewed asks what Play would use, plays with the same wishes, and fails
// unless both name the same version and the wanted tracks.
func (deploy *rig) wantPreviewed(what, title string, device, wishes map[string]any, sound, subtitle string, choice map[string]string) {
	deploy.t.Helper()
	previewed := deploy.wouldPlay(title, device, wishes)
	if previewed == nil {
		deploy.t.Errorf("%s: no wouldPlay", what)
		return
	}
	wantKept(deploy.t, what+", previewed", *previewed, sound, subtitle, choice)
	played := deploy.playsKept(title, device, wishes)
	if played.VersionID != previewed.VersionID {
		deploy.t.Errorf("%s: previews version %s, plays %s", what, previewed.VersionID, played.VersionID)
	}
	// Play's answer leaves the file's default sound unnamed.
	if played.SelectedAudioTrackID == "" {
		played.SelectedAudioTrackID = deploy.firstSound(title, played.VersionID)
	}
	wantKept(deploy.t, what+", played", played, sound, subtitle, choice)
}

func (deploy *rig) firstSound(title, versionID string) string {
	deploy.t.Helper()
	for _, version := range deploy.versions(title) {
		for _, track := range version.Tracks {
			if version.ID == versionID && track.Kind == "audio" {
				return track.ID
			}
		}
	}
	deploy.t.Fatalf("version %s has no sound", versionID)
	return ""
}

// wouldPlay is Play's own choice for the same wishes: a named track first, then
// the profile's kept choice, then the saved languages, and asking keeps nothing.
func TestPlayabilityPreviewsWhatPlayThenUses(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Direct Reef (2004).mp4": titledTracks(t, ".mp4", "320x180", []string{"eng", "por"}, []string{"eng"}),
	})
	title := deploy.filmID("Direct Reef")
	sounds, lines := deploy.trackIDs(title)
	eng, por, line := sounds[0], sounds[1], lines[0]
	preview := func(what string, wishes map[string]any, sound, subtitle string, choice map[string]string) {
		t.Helper()
		deploy.wantPreviewed(what, title, mp4Browser(), wishes, sound, subtitle, choice)
	}

	// Asking about a choice that takes a conversion makes none.
	deploy.keeps(title, map[string]any{"audioTrackId": por, "subtitleTrackId": line})
	deploy.wouldPlay(title, mp4Browser(), map[string]any{"audioTrackId": eng, "subtitlesOff": true})
	if made := deploy.count(`SELECT (SELECT count(*) FROM playbacks) + (SELECT count(*) FROM transcode_jobs)`); made != 0 {
		t.Errorf("a preview left %d playbacks and jobs", made)
	}
	decodePicks(t, "after a preview with named tracks",
		deploy.send(http.MethodGet, "/api/v1/titles/"+title+"/track-picks", deploy.credential, nil).body, por, line)

	preview("a kept sound and subtitle", nil, por, line, bothUsed)
	preview("a sound named", map[string]any{"audioTrackId": eng}, eng, line, map[string]string{"subtitles": "used"})
	preview("a subtitle named", map[string]any{"subtitleTrackId": line}, por, line, map[string]string{"audio": "used"})
	preview("off named", map[string]any{"subtitlesOff": true}, por, "", map[string]string{"audio": "used"})
	// A player that only takes the file as it is cannot be sent the kept sound.
	deploy.wantPreviewed("a sound this player cannot be sent", title, with(mp4Browser(), "delivery", []string{"file"}), nil,
		eng, line, map[string]string{"audio": "not-delivered", "audioTrackId": por, "subtitles": "used"})
	deploy.keeps(title, map[string]any{"subtitlesOff": true})
	preview("a kept off", nil, eng, "", map[string]string{"subtitles": "used"})
	deploy.keeps(title, map[string]any{})
	preview("nothing kept", nil, eng, "", nil)
	preview("a saved language", map[string]any{"preferredAudioLanguage": "por"}, por, "", nil)

	deploy.keeps(title, map[string]any{"audioTrackId": por})
	first, second := profilePair(t, deploy, deploy.credential)
	selectProfileTo(t, deploy.base, deploy.credential, second)
	preview("another profile", nil, eng, "", nil)
	selectProfileTo(t, deploy.base, deploy.credential, first)

	// Without wouldPlay the answer is as before, and with it the versions are too.
	plain := deploy.asksPlayability(title, map[string]any{"device": mp4Browser()})
	asked := deploy.asksPlayability(title, map[string]any{"device": mp4Browser(), "wouldPlay": map[string]any{"maxPicture": map[string]int{"width": 256, "height": 144}}})
	if plain.status != http.StatusOK || strings.Contains(string(plain.body), "wouldPlay") {
		t.Errorf("not asked: %d %s", plain.status, plain.body)
	}
	versions := strings.TrimRight(string(plain.body), "}\n")
	if !strings.HasPrefix(string(asked.body), versions) {
		t.Errorf("asking changed the versions list: %s, was %s", asked.body, plain.body)
	}
}

// Where another version has the kept sound the preview takes it, and a version
// named without it says so.
func TestPlayabilityPreviewsTheVersionPlayWouldTake(t *testing.T) {
	const name = "Twice Reef (2004)/Twice Reef (2004) - "
	deploy := started(t, map[string][]byte{
		name + "180p.mkv": titledTracks(t, ".mkv", "320x180", []string{"eng"}, nil),
		name + "120p.mkv": titledTracks(t, ".mkv", "214x120", []string{"eng", "por"}, nil),
	})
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

	deploy.wantPreviewed("the version with the kept sound", title, phone(), nil, por, "", map[string]string{"audio": "used"})
	if got := deploy.wouldPlay(title, phone(), nil); got == nil || got.VersionID != smaller {
		t.Errorf("previews %+v, want version %s", got, smaller)
	}
	deploy.wantPreviewed("a version named without it", title, phone(), map[string]any{"versionId": larger},
		deploy.firstSound(title, larger), "", map[string]string{"audio": "no-match"})
}

// The sound decides which subtitle shows, so naming a commentary on a film
// previews what Play would show with it.
func TestPlayabilityPreviewsTheSubtitleOfTheNamedSound(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Told Reef (2004).mkv": titledTracks(t, ".mkv", "320x180",
			[]string{"eng", "eng Commentary by the cast"}, []string{"eng", "eng Forced"}),
	})
	title := deploy.filmID("Told Reef")
	sounds, lines := deploy.trackIDs(title)
	film, commentary, full, signs := sounds[0], sounds[1], lines[0], lines[1]
	preview := func(what string, wishes map[string]any, sound, subtitle string) {
		t.Helper()
		deploy.wantPreviewed(what, title, phone(), wishes, sound, subtitle, nil)
	}

	preview("signs of the film's sound", map[string]any{"showSigns": true}, film, signs)
	preview("no signs for a commentary", map[string]any{"showSigns": true, "audioTrackId": commentary}, commentary, "")
	preview("a saved subtitle language", map[string]any{"preferredSubtitleLanguage": "eng"}, film, full)
	preview("not needed for the sound's language",
		map[string]any{"preferredSubtitleLanguage": "eng", "subtitleMode": "when-needed"}, film, "")
}

// Live capacity and the account's running playbacks are not looked at: a server
// that cannot take the Play now still says what it would use.
func TestPlayabilityPreviewsOnABusyServer(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Direct Reef (2004).mp4": titledTracks(t, ".mp4", "320x180", []string{"eng", "por"}, []string{"eng"}),
	})
	title := deploy.filmID("Direct Reef")
	sounds, lines := deploy.trackIDs(title)
	deploy.keeps(title, map[string]any{"audioTrackId": sounds[1], "subtitleTrackId": lines[0]})
	deploy.stopWorker()

	smaller := map[string]any{"maxPicture": map[string]int{"width": 256, "height": 144}}
	refused := deploy.play(deploy.credential, map[string]any{"titleId": title, "device": mp4Browser(), "maxPicture": smaller["maxPicture"]})
	if refused.status == http.StatusCreated {
		t.Fatalf("with no worker a smaller picture plays: %d %s", refused.status, refused.body)
	}
	for what, wishes := range map[string]map[string]any{"a conversion": nil, "a re-encode": smaller} {
		got := deploy.wouldPlay(title, mp4Browser(), wishes)
		if got == nil {
			t.Errorf("%s with no worker: no wouldPlay", what)
			continue
		}
		wantKept(t, what+" with no worker", *got, sounds[1], lines[0], bothUsed)
	}

	// A file sent as it is takes no worker, so another device can fill the limit.
	deploy.apiLimitedTo(1)
	var running keptPlay
	deploy.decode(deploy.play(deploy.signIn(), map[string]any{"titleId": title, "device": phone()}), http.StatusCreated, &running)
	wantAccountLimitRefused(t, "at the account's limit",
		deploy.play(deploy.credential, map[string]any{"titleId": title, "device": phone()}))
	if got := deploy.wouldPlay(title, phone(), nil); got == nil {
		t.Error("at the account's limit: no wouldPlay")
	}
}

// Where Play would refuse whatever the load, and for a show, there is no
// preview; a wish Play would call invalid is invalid here.
func TestPlayabilityWithNothingToPreview(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Direct Reef (2004).mp4":                                titledTracks(t, ".mp4", "320x180", []string{"eng"}, []string{"eng"}),
		"Kept Reef (2004)/Season 01/Kept Reef S01E01 - One.mkv": titledTracks(t, ".mkv", "320x180", []string{"eng"}, nil),
	})
	title := deploy.filmID("Direct Reef")
	_, lines := deploy.trackIDs(title)

	for what, wishes := range map[string]map[string]any{
		"a version that is not there":  {"versionId": "none"},
		"a subtitle that is not there": {"subtitleTrackId": "none"},
		"a data cap nothing meets":     {"maxBitrate": 1},
	} {
		if got := deploy.wouldPlay(title, mp4Browser(), wishes); got != nil {
			t.Errorf("%s: previews %+v", what, got)
		}
	}
	if got := deploy.wouldPlay(deploy.showID("Kept Reef"), mp4Browser(), nil); got != nil {
		t.Errorf("a show: previews %+v", got)
	}
	for what, wishes := range map[string]any{
		"off beside a subtitle": map[string]any{"subtitlesOff": true, "subtitleTrackId": lines[0]},
		"a data cap of nothing": map[string]any{"maxBitrate": 0},
		"a picture of no width": map[string]any{"maxPicture": map[string]int{"width": 0, "height": 144}},
		"not an object":         "yes",
	} {
		wantRefused(t, what, deploy.asksPlayability(title, map[string]any{"device": mp4Browser(), "wouldPlay": wishes}),
			http.StatusBadRequest, "invalid-request", "update-app")
	}
}

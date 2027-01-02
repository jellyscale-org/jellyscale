//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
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
	// Play's answer leaves the default unnamed; its plan names what the link sends.
	played.SelectedAudioTrackID = deploy.soundSent(played.ID)
	wantKept(deploy.t, what+", played", played, sound, subtitle, choice)
}

// soundSent is the sound the playback's link sends.
func (deploy *rig) soundSent(playbackID string) (sound string) {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	if err := conn.QueryRow(context.Background(),
		`SELECT plan->>'selectedAudioTrackId' FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&sound); err != nil {
		deploy.t.Fatal(err)
	}
	return sound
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

// A sound sent in place of the file's default is named by Play's answer, as by
// the preview and the delivery, though nothing asked for it.
func TestPlayNamesASecondSoundItSendsUnasked(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Second Reef (2004).mkv": titledTracks(t, ".mkv", "320x180", []string{"eng", "eng"}, nil,
			"-c:a:0", "ac3", "-c:a:1", "aac", "-ac", "2"),
	})
	title := deploy.filmID("Second Reef")
	sounds, _ := deploy.trackIDs(title)
	second := sounds[1]

	previewed := deploy.wouldPlay(title, mp4Browser(), nil)
	if previewed == nil || previewed.SelectedAudioTrackID != second {
		t.Fatalf("previews %+v, want sound %s", previewed, second)
	}
	var played, delivered keptPlay
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": title, "device": mp4Browser()}), http.StatusCreated, &played)
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/playbacks/"+played.ID+"/delivery", deploy.credential, nil), http.StatusOK, &delivered)
	for what, got := range map[string]string{"Play": played.SelectedAudioTrackID,
		"the delivery": delivered.SelectedAudioTrackID, "the plan": deploy.soundSent(played.ID)} {
		if got != second {
			t.Errorf("%s names sound %q, want %s", what, got, second)
		}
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

// Play makes a 4K HDR prepared rendition itself where a machine holds it, and
// that one stream sends the default sound converted, not the one the live
// conversion copies. The preview names what an idle server of each kind would
// play.
func TestPlayabilityPreviewsTheSoundAnIdleServerOfItsKindSends(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Quiet Harbour (2004).mp4": titledTracks(t, ".mp4", "3840x2160", []string{"eng Surround", "eng Stereo"}, nil,
			"-ac", "2", "-c:a:0", "ac3", "-c:v", "libx265", "-tag:v", "hvc1", "-pix_fmt", "yuv420p10le",
			"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1"),
	}, onDemandOptions(2)...)
	deploy.apiService.PrepareHDR = []string{"films"}
	deploy.sql(`UPDATE readings SET keyframes = NULL`) // A copy of the picture would need them.
	title := deploy.filmID("Quiet Harbour")
	sounds, _ := deploy.trackIDs(title)
	surround, stereo := sounds[0], sounds[1]
	device := hlsHDRDevice(capVideo("hevc", []string{"main-10"}, 156, 3840, 2160, "hdr10", "hlg"))
	deploy.worker.Terminate()

	for _, server := range []struct {
		kind  string
		cores float64
		sound string
	}{
		{"a machine that holds the prepared rendition", 64, surround},
		{"a machine too slow for it", 18, stereo},
	} {
		deploy.sql(`DELETE FROM transcode_jobs`)
		deploy.sql(`DELETE FROM transcode_nodes WHERE roles = 'worker'`)
		deploy.sql(`INSERT INTO transcode_nodes (id, roles, cores, slots, start_cores, seen_at, output_version, memory_budget, scratch_budget)
			VALUES ('fake-worker', 'worker', $1, 4, $1, now(), $2, 8589934592, 8589934592)`, server.cores, spec.OutputVersion)
		deploy.wantPreviewed(server.kind, title, device, nil, server.sound, "", nil)
	}
}

// logged is what an in-process server says to the operator while run runs.
func logged(run func()) string {
	previous := slog.Default()
	var out bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	defer slog.SetDefault(previous)
	run()
	return out.String()
}

// A preview is no play, so it tells the operator of none.
func TestPlayabilityPreviewTellsTheOperatorOfNoPlay(t *testing.T) {
	// In process, so that what it logs is read without waiting on a pipe.
	deploy := started(t, map[string][]byte{"Static Sea (2004).mp4": detailed(t)}, onDemandOptions(2)...)
	title := deploy.filmID("Static Sea")
	capped := map[string]any{"maxBitrate": 1_968_000}
	previewed := logged(func() { deploy.wouldPlay(title, mp4Browser(), capped) })
	played := logged(func() { deploy.playsKept(title, mp4Browser(), capped) })
	for _, line := range []string{"a film plays re-encoded", "a capped film's own picture is not sent"} {
		if strings.Contains(previewed, line) {
			t.Errorf("a preview logged %q", line)
		}
		if !strings.Contains(played, line) {
			t.Errorf("Play did not log %q:\n%s", line, played)
		}
	}
}

// The server's largest picture holds a preview as it holds Play: the version, the
// sound, what became of the kept choice, and a refusal that names the limit.
func TestPlayabilityPreviewsUnderTheServersSizeLimit(t *testing.T) {
	const name = "Twin Bay (2004)/Twin Bay (2004) - "
	// In process, so that what it logs is read without waiting on a pipe.
	options := append(onDemandOptions(2), func(deploy *rig) { deploy.lines = append(deploy.lines, "playback.maxPicture = 214x120") })
	deploy := started(t, map[string][]byte{
		name + "180p.mkv":     titledTracks(t, ".mkv", "320x180", []string{"eng", "por"}, nil),
		name + "120p.mkv":     titledTracks(t, ".mkv", "214x120", []string{"eng"}, nil),
		"Wide Bay (2004).mkv": titledTracks(t, ".mkv", "320x180", []string{"eng"}, nil),
	}, options...)
	title := deploy.filmID("Twin Bay")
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

	// A device that takes only files gets no smaller picture made for it.
	deploy.wantPreviewed("the version within the limit", title, phone(), nil,
		deploy.firstSound(title, smaller), "", map[string]string{"audio": "no-match"})
	if got := deploy.wouldPlay(title, phone(), nil); got == nil || got.VersionID != smaller {
		t.Errorf("previews %+v, want version %s", got, smaller)
	}
	deploy.wantPreviewed("the larger version, made small enough", title, mp4Browser(),
		map[string]any{"versionId": larger}, por, "", map[string]string{"audio": "used"})

	wide := deploy.filmID("Wide Bay")
	var previewed *keptPlay
	said := logged(func() { previewed = deploy.wouldPlay(wide, phone(), nil) })
	if previewed != nil {
		t.Errorf("a film only over the limit previews %+v", previewed)
	}
	if strings.Contains(said, "a Play was refused") {
		t.Errorf("a preview logged a refused Play:\n%s", said)
	}
	said = logged(func() {
		wantRefused(t, "a film only over the limit", deploy.play(deploy.credential, map[string]any{"titleId": wide, "device": phone()}),
			http.StatusUnprocessableEntity, "server-picture-limit-not-met", "ask-operator")
	})
	if !strings.Contains(said, "a Play was refused") {
		t.Errorf("Play logged no refusal:\n%s", said)
	}
}

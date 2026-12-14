//go:build integration

package playback_test

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// languageTagged is a 2 s H.264 MKV with an English default AAC sound, a French
// AAC sound, an English SubRip subtitle and a French ASS subtitle.
func languageTagged(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	srt := filepath.Join(dir, "one.srt")
	ass := filepath.Join(dir, "two.ass")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\ninside\n")
	writeText(t, ass, "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.10,0:00:01.50,Default,,0,0,0,,styled\n")
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-i", srt, "-i", ass,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3", "-map", "4",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=fra",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=fra",
		"-disposition:a:0", "default", "-disposition:a:1", "0")
}

type hintTrackDelivery struct {
	TrackID   string `json:"trackId"`
	Delivery  string `json:"delivery"`
	FileOrder *int   `json:"fileOrder"`
	Link      string `json:"link"`
}

func inFile(tracks []hintTrackDelivery, id string) bool {
	for _, track := range tracks {
		if track.TrackID == id && track.Delivery == "in-file" && track.FileOrder != nil {
			return true
		}
	}
	return false
}

// A soft language hint is honored only where a declared, playable track of the
// playing version matches it, the Play answer names the honored track, and an
// unmet hint neither refuses nor substitutes. An explicit pick stays strict.
func TestPlayHonorsSoftLanguageHintsWithoutRefusal(t *testing.T) {
	deploy := started(t, map[string][]byte{"Two Languages (2004).mkv": languageTagged(t)})
	titleID := deploy.filmID("Two Languages")
	var details struct {
		Versions []struct {
			Tracks []struct {
				ID, Kind, Language string
				Default            bool
			} `json:"tracks"`
		} `json:"versions"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+titleID, deploy.credential, nil), http.StatusOK, &details)
	if len(details.Versions) != 1 {
		t.Fatalf("the title has %d versions", len(details.Versions))
	}
	var englishDefault, frenchAudio, englishSubtitle string
	for _, track := range details.Versions[0].Tracks {
		switch {
		case track.Kind == "audio" && track.Default:
			englishDefault = track.ID
		case track.Kind == "audio" && track.Language == "fra":
			frenchAudio = track.ID
		case track.Kind == "subtitle" && track.Language == "eng":
			englishSubtitle = track.ID
		}
	}
	if englishDefault == "" || frenchAudio == "" || englishSubtitle == "" {
		t.Fatalf("the fixture's language facts are missing: %+v", details.Versions[0].Tracks)
	}

	type played struct {
		ID                      string `json:"id"`
		SelectedAudioTrackID    string `json:"selectedAudioTrackId"`
		SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
		Audio, Subtitles        []hintTrackDelivery
	}
	play := func(fields map[string]any) played {
		t.Helper()
		request := map[string]any{"titleId": titleID, "device": phone()}
		for field, value := range fields {
			request[field] = value
		}
		var got played
		deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
		return got
	}

	plain := play(nil)
	if plain.SelectedAudioTrackID != "" || plain.SelectedSubtitleTrackID != "" {
		t.Fatalf("a Play with no hint reports %q and %q", plain.SelectedAudioTrackID, plain.SelectedSubtitleTrackID)
	}
	hinted := play(map[string]any{"preferredAudioLanguage": "fra", "preferredSubtitleLanguage": "eng"})
	if hinted.SelectedAudioTrackID != frenchAudio || hinted.SelectedSubtitleTrackID != englishSubtitle {
		t.Fatalf("the hinted Play reports %q and %q, want %q and %q", hinted.SelectedAudioTrackID, hinted.SelectedSubtitleTrackID, frenchAudio, englishSubtitle)
	}
	if !inFile(hinted.Audio, frenchAudio) || !inFile(hinted.Subtitles, englishSubtitle) {
		t.Fatalf("the answer does not name the honored tracks in-file: %+v %+v", hinted.Audio, hinted.Subtitles)
	}
	for name, fields := range map[string]map[string]any{
		"no declared track":       {"preferredAudioLanguage": "zho", "preferredSubtitleLanguage": "zho"},
		"not a language":          {"preferredAudioLanguage": "not-a-language", "preferredSubtitleLanguage": "not-a-language"},
		"a language no track has": {"preferredSubtitleLanguage": "deu"},
	} {
		got := play(fields)
		if got.SelectedAudioTrackID != "" || got.SelectedSubtitleTrackID != "" {
			t.Errorf("%s: an unmet hint reports %q and %q", name, got.SelectedAudioTrackID, got.SelectedSubtitleTrackID)
		}
	}
	for name, item := range map[string]struct {
		fields                  map[string]any
		wantAudio, wantSubtitle string
	}{
		"audio pick plus subtitle hint": {
			fields:    map[string]any{"audioTrackId": englishDefault, "preferredSubtitleLanguage": "eng", "preferredAudioLanguage": "fra"},
			wantAudio: englishDefault, wantSubtitle: englishSubtitle,
		},
		"subtitle pick plus audio hint": {
			fields:    map[string]any{"subtitleTrackId": englishSubtitle, "preferredAudioLanguage": "fra", "preferredSubtitleLanguage": "fra"},
			wantAudio: frenchAudio, wantSubtitle: englishSubtitle,
		},
	} {
		got := play(item.fields)
		if got.SelectedAudioTrackID != item.wantAudio || got.SelectedSubtitleTrackID != item.wantSubtitle {
			t.Errorf("%s: the answer reports %q and %q, want %q and %q", name, got.SelectedAudioTrackID, got.SelectedSubtitleTrackID, item.wantAudio, item.wantSubtitle)
		}
	}

	// A browser that chooses only its default audio and shows no in-file
	// subtitles gets a subtitle hint delivered through WebVTT, as a pick is.
	browser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false, "subtitles": []string{}})
	request := map[string]any{"titleId": titleID, "device": browser, "preferredAudioLanguage": "fra", "preferredSubtitleLanguage": "eng"}
	var got played
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	if got.SelectedAudioTrackID != "" || got.SelectedSubtitleTrackID != englishSubtitle {
		t.Fatalf("the browser's hinted Play reports %q and %q", got.SelectedAudioTrackID, got.SelectedSubtitleTrackID)
	}
	var link string
	for _, track := range got.Subtitles {
		if track.TrackID == englishSubtitle && track.Delivery == "webvtt" {
			link = track.Link
		}
	}
	if link == "" {
		t.Fatalf("the answer has no WebVTT link for the honored subtitle: %+v", got.Subtitles)
	}
	answer := fetch(t, deploy.base, link, nil)
	if answer.status != http.StatusOK || !strings.HasPrefix(string(answer.body), "WEBVTT") {
		t.Errorf("the WebVTT link: status %d, body %q", answer.status, answer.body)
	}
}

func englishSubtitleID(t *testing.T, deploy *rig, titleID string) string {
	t.Helper()
	var details struct {
		Versions []struct {
			Tracks []struct {
				ID, Kind, Language string
			} `json:"tracks"`
		} `json:"versions"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+titleID, deploy.credential, nil), http.StatusOK, &details)
	var englishSubtitle string
	for _, track := range details.Versions[0].Tracks {
		if track.Kind == "subtitle" && track.Language == "eng" {
			englishSubtitle = track.ID
		}
	}
	if englishSubtitle == "" {
		t.Fatalf("the fixture's English subtitle is missing: %+v", details.Versions[0].Tracks)
	}
	return englishSubtitle
}

// hintWithoutAWorker checks the one liveness read of the chosen version: the
// hint is unmet with no refusal, and an explicit WebVTT pick still refuses.
func hintWithoutAWorker(t *testing.T, alive func(context.Context) (bool, error), checks *atomic.Int32) {
	t.Helper()
	deploy := started(t, map[string][]byte{"Two Languages (2004).mkv": languageTagged(t)},
		withOptions(rigOptions{workerAlive: func(ctx context.Context) (bool, error) {
			checks.Add(1)
			return alive(ctx)
		}}))
	titleID := deploy.filmID("Two Languages")
	englishSubtitle := englishSubtitleID(t, deploy, titleID)

	browser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false, "subtitles": []string{}})
	var got struct {
		SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
		Subtitles               []hintTrackDelivery
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "device": browser, "preferredSubtitleLanguage": "eng",
	}), http.StatusCreated, &got)
	if got.SelectedSubtitleTrackID != "" {
		t.Errorf("a hint without a worker reports subtitle %q", got.SelectedSubtitleTrackID)
	}
	for _, track := range got.Subtitles {
		if track.Delivery == "webvtt" {
			t.Errorf("a hint without a worker offers WebVTT for %q", track.TrackID)
		}
	}
	if checks.Load() != 1 {
		t.Errorf("liveness was read %d times for one Play, want the chosen version only", checks.Load())
	}

	wantRefused(t, "an explicit pick without a worker", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "device": browser, "subtitleTrackId": englishSubtitle,
	}), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")
	if checks.Load() != 2 {
		t.Errorf("liveness was read %d times for two Plays, want one each", checks.Load())
	}
}

// A missing worker leaves a subtitle hint unmet instead of refusing Play.
func TestAWebVTTHintNeverRefusesWithoutAWorker(t *testing.T) {
	var checks atomic.Int32
	hintWithoutAWorker(t, func(context.Context) (bool, error) { return false, nil }, &checks)
}

// A transient liveness error also leaves a subtitle hint unmet: only an
// explicit pick turns it into a capacity refusal.
func TestAWebVTTHintNeverRefusesWhenLivenessFails(t *testing.T) {
	var checks atomic.Int32
	hintWithoutAWorker(t, func(context.Context) (bool, error) {
		return false, errors.New("the liveness query failed")
	}, &checks)
}

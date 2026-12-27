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
	browser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}})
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

	browser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}})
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

// Saved audio and subtitle language hints apply under maxBitrate across capped
// Direct Play, capped HLS copy, capped re-encode, capped renditionId=original,
// and capped explicit re-encoded renditions, naming every honored track
// (including the container default for both choosesAudio true and false), while
// explicit picks win and unmet hints never refuse or force extra picture work.
func TestPlayHonorsSoftLanguageHintsUnderDataCap(t *testing.T) {
	marked := made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=fra",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
	dir := t.TempDir()
	srt := filepath.Join(dir, "one.srt")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\ninside\n")
	hd := made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=640x360:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-i", srt,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=fra",
		"-metadata:s:s:0", "language=eng",
		"-disposition:a:0", "default", "-disposition:a:1", "0")
	deploy := started(t, map[string][]byte{
		"Two Languages (2004).mkv":       languageTagged(t),
		"Marked Languages (2004).mkv":    marked,
		"Rendition Languages (2004).mkv": hd,
	})
	titleID := deploy.filmID("Two Languages")
	markedTitleID := deploy.filmID("Marked Languages")
	hdTitleID := deploy.filmID("Rendition Languages")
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
	var engAudio, fraAudio, engSub, fraSub string
	for _, track := range details.Versions[0].Tracks {
		switch {
		case track.Kind == "audio" && track.Default:
			engAudio = track.ID
		case track.Kind == "audio" && track.Language == "fra":
			fraAudio = track.ID
		case track.Kind == "subtitle" && track.Language == "eng":
			engSub = track.ID
		case track.Kind == "subtitle" && track.Language == "fra":
			fraSub = track.ID
		}
	}
	if engAudio == "" || fraAudio == "" || engSub == "" || fraSub == "" {
		t.Fatalf("missing fixture tracks: %+v", details.Versions[0].Tracks)
	}

	type played struct {
		converted
		SelectedAudioTrackID    string `json:"selectedAudioTrackId"`
		SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
		How                     struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		Audio       []hintTrackDelivery `json:"audio"`
		Subtitles   []hintTrackDelivery `json:"subtitles"`
		RenditionID string              `json:"renditionId"`
	}
	play := func(fields map[string]any) played {
		t.Helper()
		var got played
		deploy.decode(deploy.play(deploy.credential, fields), http.StatusCreated, &got)
		return got
	}

	// Capped Direct Play (file fits under cap).
	t.Run("capped direct play honors non-default audio and in-file subtitle", func(t *testing.T) {
		got := play(map[string]any{
			"titleId":                   titleID,
			"device":                    phone(),
			"maxBitrate":                int64(20_000_000),
			"preferredAudioLanguage":    "fra",
			"preferredSubtitleLanguage": "eng",
		})
		if got.Delivery != "file" || got.SelectedAudioTrackID != fraAudio || got.SelectedSubtitleTrackID != engSub {
			t.Fatalf("got delivery=%q audio=%q subtitle=%q, want file, %q, %q",
				got.Delivery, got.SelectedAudioTrackID, got.SelectedSubtitleTrackID, fraAudio, engSub)
		}
	})

	// Honored hint matching the container default reports selectedAudioTrackId
	// for both choosesAudio: true and choosesAudio: false.
	for _, choosesAudio := range []bool{true, false} {
		name := "capped direct play default match choosesAudio=true"
		if !choosesAudio {
			name = "capped direct play default match choosesAudio=false"
		}
		t.Run(name, func(t *testing.T) {
			dev := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": choosesAudio, "subtitlesByContainer": map[string][]string{"mkv": {"subrip"}, "mp4": {"subrip"}}})
			got := play(map[string]any{
				"titleId":                titleID,
				"device":                 dev,
				"maxBitrate":             int64(20_000_000),
				"preferredAudioLanguage": "eng",
			})
			if got.Delivery != "file" || got.SelectedAudioTrackID != engAudio {
				t.Fatalf("got delivery=%q audio=%q, want file with default %q", got.Delivery, got.SelectedAudioTrackID, engAudio)
			}
		})
	}

	// Unmet hints under a cap leave selected ids empty and never force a conversion.
	t.Run("capped direct play unmet hints change nothing", func(t *testing.T) {
		got := play(map[string]any{
			"titleId":                   titleID,
			"device":                    phone(),
			"maxBitrate":                int64(20_000_000),
			"preferredAudioLanguage":    "zho",
			"preferredSubtitleLanguage": "zho",
		})
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" || got.SelectedSubtitleTrackID != "" {
			t.Fatalf("got delivery=%q audio=%q subtitle=%q, want file with empty selections",
				got.Delivery, got.SelectedAudioTrackID, got.SelectedSubtitleTrackID)
		}
	})

	// Explicit picks still win over hints under a cap.
	t.Run("explicit picks win under a cap", func(t *testing.T) {
		got := play(map[string]any{
			"titleId":                   titleID,
			"device":                    phone(),
			"maxBitrate":                int64(20_000_000),
			"audioTrackId":              engAudio,
			"subtitleTrackId":           engSub,
			"preferredAudioLanguage":    "fra",
			"preferredSubtitleLanguage": "fra",
		})
		if got.Delivery != "file" || got.SelectedAudioTrackID != engAudio || got.SelectedSubtitleTrackID != engSub {
			t.Fatalf("got delivery=%q audio=%q subtitle=%q, want explicit %q and %q",
				got.Delivery, got.SelectedAudioTrackID, got.SelectedSubtitleTrackID, engAudio, engSub)
		}
	})

	// Capped HLS copy (MKV copied to mp4-only browser) honors both audio and WebVTT subtitle.
	t.Run("capped HLS copy honors audio and WebVTT subtitle", func(t *testing.T) {
		got := play(map[string]any{
			"titleId":                   titleID,
			"device":                    mp4Browser(),
			"maxBitrate":                int64(20_000_000),
			"preferredAudioLanguage":    "fra",
			"preferredSubtitleLanguage": "fra",
		})
		if got.Delivery != "hls" || got.How.Picture["sent"] != "as-it-is" {
			t.Fatalf("got delivery=%q picture=%v, want hls copy", got.Delivery, got.How.Picture)
		}
		if got.SelectedAudioTrackID != fraAudio || got.SelectedSubtitleTrackID != fraSub {
			t.Fatalf("got audio=%q subtitle=%q, want %q and %q", got.SelectedAudioTrackID, got.SelectedSubtitleTrackID, fraAudio, fraSub)
		}
		if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
			t.Fatalf("capped HLS copy streamed wrong tone: %d positive crossings/s (want ~880 fra)", crossings)
		}
		var vttLink string
		for _, sub := range got.Subtitles {
			if sub.TrackID == fraSub && sub.Delivery == "webvtt" {
				vttLink = sub.Link
			}
		}
		if vttLink == "" {
			t.Fatalf("missing WebVTT link for %q: %+v", fraSub, got.Subtitles)
		}
		res := fetch(t, deploy.base, vttLink, nil)
		if res.status != http.StatusOK || !strings.HasPrefix(string(res.body), "WEBVTT") {
			t.Fatalf("WebVTT link: status %d, body %q", res.status, res.body)
		}
	})

	// Capped renditionId=original honors hints on both Direct Play and HLS copy.
	t.Run("capped renditionId=original honors hints", func(t *testing.T) {
		direct := play(map[string]any{
			"titleId":                   titleID,
			"device":                    phone(),
			"renditionId":               "original",
			"maxBitrate":                int64(20_000_000),
			"preferredAudioLanguage":    "fra",
			"preferredSubtitleLanguage": "eng",
		})
		if direct.Delivery != "file" || direct.RenditionID != "original" ||
			direct.SelectedAudioTrackID != fraAudio || direct.SelectedSubtitleTrackID != engSub {
			t.Fatalf("capped original direct = %+v, want file original with %q and %q", direct, fraAudio, engSub)
		}
		copied := play(map[string]any{
			"titleId":                   titleID,
			"device":                    mp4Browser(),
			"renditionId":               "original",
			"maxBitrate":                int64(20_000_000),
			"preferredAudioLanguage":    "fra",
			"preferredSubtitleLanguage": "eng",
		})
		if copied.Delivery != "hls" || copied.RenditionID != "original" ||
			copied.SelectedAudioTrackID != fraAudio || copied.SelectedSubtitleTrackID != engSub {
			t.Fatalf("capped original HLS = %+v, want hls original with %q and %q", copied, fraAudio, engSub)
		}
	})

	// Mark the film's measured peak over cap to force a capped re-encode.
	deploy.weighHeavy()

	t.Run("capped re-encode honors audio and WebVTT subtitle", func(t *testing.T) {
		got := play(map[string]any{
			"titleId":                   titleID,
			"device":                    mp4Browser(),
			"maxBitrate":                int64(2_000_000),
			"preferredAudioLanguage":    "fra",
			"preferredSubtitleLanguage": "eng",
		})
		if got.Delivery != "hls" || got.How.Picture["sent"] != "re-encoded" {
			t.Fatalf("got delivery=%q picture=%v, want hls re-encoded", got.Delivery, got.How.Picture)
		}
		if got.SelectedAudioTrackID != fraAudio || got.SelectedSubtitleTrackID != engSub {
			t.Fatalf("got audio=%q subtitle=%q, want %q and %q", got.SelectedAudioTrackID, got.SelectedSubtitleTrackID, fraAudio, engSub)
		}
		if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
			t.Fatalf("capped re-encode streamed wrong tone: %d positive crossings/s (want ~880 fra)", crossings)
		}
		var vttLink string
		for _, sub := range got.Subtitles {
			if sub.TrackID == engSub && sub.Delivery == "webvtt" {
				vttLink = sub.Link
			}
		}
		if vttLink == "" {
			t.Fatalf("missing WebVTT link for %q: %+v", engSub, got.Subtitles)
		}
	})

	// Capped explicit re-encoded rendition honors hints.
	t.Run("capped explicit re-encoded rendition honors hints", func(t *testing.T) {
		var hdDetails struct {
			Versions []struct {
				ID     string `json:"id"`
				Tracks []struct {
					ID, Kind, Language string
				} `json:"tracks"`
			} `json:"versions"`
		}
		deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+hdTitleID, deploy.credential, nil), http.StatusOK, &hdDetails)
		hdVerID := hdDetails.Versions[0].ID
		var hdFraAudio, hdEngSub string
		for _, track := range hdDetails.Versions[0].Tracks {
			if track.Kind == "audio" && track.Language == "fra" {
				hdFraAudio = track.ID
			}
			if track.Kind == "subtitle" && track.Language == "eng" {
				hdEngSub = track.ID
			}
		}
		var playability struct {
			Versions []struct {
				ID           string `json:"id"`
				PlayableHere struct {
					Renditions []struct {
						ID      string `json:"id"`
						Picture struct {
							Sent string `json:"sent"`
						} `json:"picture"`
					} `json:"renditions"`
				} `json:"playableHere"`
			} `json:"versions"`
		}
		deploy.decode(deploy.send(http.MethodPost, "/api/v1/titles/"+hdTitleID+"/playability", deploy.credential, map[string]any{
			"device": mp4Browser(),
		}), http.StatusOK, &playability)
		var reencodeID string
		for _, v := range playability.Versions {
			if v.ID != hdVerID {
				continue
			}
			for _, r := range v.PlayableHere.Renditions {
				if r.Picture.Sent == "re-encoded" {
					reencodeID = r.ID
					break
				}
			}
		}
		if reencodeID == "" {
			t.Fatalf("no re-encoded rendition offered: %+v", playability)
		}
		got := play(map[string]any{
			"titleId":                   hdTitleID,
			"versionId":                 hdVerID,
			"renditionId":               reencodeID,
			"device":                    mp4Browser(),
			"maxBitrate":                int64(2_000_000),
			"preferredAudioLanguage":    "fra",
			"preferredSubtitleLanguage": "eng",
		})
		if got.Delivery != "hls" || got.RenditionID != reencodeID ||
			got.SelectedAudioTrackID != hdFraAudio || got.SelectedSubtitleTrackID != hdEngSub {
			t.Fatalf("capped explicit rendition = %+v, want %q with %q and %q", got, reencodeID, hdFraAudio, hdEngSub)
		}
		if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
			t.Fatalf("capped explicit rendition streamed wrong tone: %d positive crossings/s (want ~880 fra)", crossings)
		}
	})

	// Marked-original audio track is beaten by a matching preferredAudioLanguage
	// hint across capped Direct Play, capped HLS copy, and capped re-encode.
	t.Run("matching hint beats marked original under a cap", func(t *testing.T) {
		var markedDetails struct {
			Versions []struct {
				Tracks []struct {
					ID, Kind, Language string
					Default            bool
				} `json:"tracks"`
			} `json:"versions"`
		}
		deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+markedTitleID, deploy.credential, nil), http.StatusOK, &markedDetails)
		var markedEng string
		for _, track := range markedDetails.Versions[0].Tracks {
			if track.Kind == "audio" && track.Language == "eng" {
				markedEng = track.ID
			}
		}
		if markedEng == "" {
			t.Fatalf("missing eng track on marked film: %+v", markedDetails.Versions[0].Tracks)
		}
		// Reset peak so file fits under cap first.
		deploy.sql(`UPDATE readings SET peak_bps = 1000000, video_peak_bps = 800000, init_bytes = 100, peak_exact = true`)

		direct := play(map[string]any{
			"titleId":                markedTitleID,
			"device":                 phone(),
			"maxBitrate":             int64(20_000_000),
			"preferredAudioLanguage": "eng",
		})
		if direct.Delivery != "file" || direct.SelectedAudioTrackID != markedEng {
			t.Fatalf("capped direct play: got delivery=%q audio=%q, want file with hinted eng %q over original fra", direct.Delivery, direct.SelectedAudioTrackID, markedEng)
		}
		copied := play(map[string]any{
			"titleId":                markedTitleID,
			"device":                 mp4Browser(),
			"maxBitrate":             int64(20_000_000),
			"preferredAudioLanguage": "eng",
		})
		if copied.Delivery != "hls" || copied.How.Picture["sent"] != "as-it-is" || copied.SelectedAudioTrackID != markedEng {
			t.Fatalf("capped HLS copy: got delivery=%q picture=%v audio=%q, want hls copy with hinted eng %q over original fra",
				copied.Delivery, copied.How.Picture, copied.SelectedAudioTrackID, markedEng)
		}
		if crossings := soundCrossings(t, deploy.whole(copied.converted)); crossings > 600 {
			t.Fatalf("capped HLS copy streamed wrong tone: %d positive crossings/s (want ~440 eng)", crossings)
		}
		deploy.weighHeavy()
		reenc := play(map[string]any{
			"titleId":                markedTitleID,
			"device":                 mp4Browser(),
			"maxBitrate":             int64(2_000_000),
			"preferredAudioLanguage": "eng",
		})
		if reenc.Delivery != "hls" || reenc.How.Picture["sent"] != "re-encoded" || reenc.SelectedAudioTrackID != markedEng {
			t.Fatalf("capped re-encode: got delivery=%q picture=%v audio=%q, want hls re-encoded with hinted eng %q over original fra",
				reenc.Delivery, reenc.How.Picture, reenc.SelectedAudioTrackID, markedEng)
		}
		if crossings := soundCrossings(t, deploy.whole(reenc.converted)); crossings > 600 {
			t.Fatalf("capped re-encode streamed wrong tone: %d positive crossings/s (want ~440 eng)", crossings)
		}
	})
}

// Under a cap with no live worker, a WebVTT subtitle hint is left unmet
// without refusing Play (for both capped Direct Play and capped HLS copy).
func TestCappedWebVTTHintNeverRefusesWithoutAWorker(t *testing.T) {
	var checks atomic.Int32
	deploy := started(t, map[string][]byte{"Two Languages (2004).mkv": languageTagged(t)},
		withOptions(rigOptions{workerAlive: func(context.Context) (bool, error) {
			checks.Add(1)
			return false, nil
		}}))
	titleID := deploy.filmID("Two Languages")

	type played struct {
		Delivery                string              `json:"delivery"`
		SelectedSubtitleTrackID string              `json:"selectedSubtitleTrackId"`
		Subtitles               []hintTrackDelivery `json:"subtitles"`
	}
	for name, dev := range map[string]map[string]any{
		"capped direct play": with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}}),
		"capped HLS copy":    mp4Browser(),
	} {
		t.Run(name, func(t *testing.T) {
			var got played
			deploy.decode(deploy.play(deploy.credential, map[string]any{
				"titleId":                   titleID,
				"device":                    dev,
				"maxBitrate":                int64(20_000_000),
				"preferredSubtitleLanguage": "eng",
			}), http.StatusCreated, &got)
			if got.SelectedSubtitleTrackID != "" {
				t.Errorf("%s: hint without a worker selected %q", name, got.SelectedSubtitleTrackID)
			}
			for _, sub := range got.Subtitles {
				if sub.Delivery == "webvtt" {
					t.Errorf("%s: hint without a worker offered WebVTT for %q", name, sub.TrackID)
				}
			}
		})
	}
}

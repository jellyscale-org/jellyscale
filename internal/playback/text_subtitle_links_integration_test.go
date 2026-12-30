//go:build integration

package playback_test

import (
	"context"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"jellyscale/internal/media"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
)

// multiSubFilm makes a short MKV with an embedded English SubRip track, an
// embedded German ASS track, and an embedded English PGS picture track.
func multiSubFilm(t *testing.T, extension string, audioCodec string) []byte {
	t.Helper()
	dir := t.TempDir()
	engSRT := filepath.Join(dir, "eng.srt")
	deuASS := filepath.Join(dir, "deu.ass")
	pgsFile := filepath.Join(dir, "eng.sup")
	if err := os.WriteFile(engSRT, []byte("1\n00:00:00,100 --> 00:00:01,400\nembedded english\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const ass = "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.10,0:00:01.40,Default,,0,0,0,,embedded german\n"
	if err := os.WriteFile(deuASS, []byte(ass), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pgsFile, testenv.PGS(1280, 720, testenv.Cue{Start: 0.2, End: 1.5, X: 100, Y: 500, W: 600, H: 120}), 0o600); err != nil {
		t.Fatal(err)
	}
	return made(t, extension,
		"-f", "lavfi", "-i", "color=c=black:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-i", engSRT,
		"-i", deuASS,
		"-f", "sup", "-i", pgsFile,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "3:s", "-map", "4:s",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a", audioCodec,
		"-c:s:0", "srt", "-metadata:s:s:0", "language=eng",
		"-c:s:1", "ass", "-metadata:s:s:1", "language=deu",
		"-c:s:2", "copy", "-metadata:s:s:2", "language=eng",
	)
}

func withUnselectedText(device map[string]any) map[string]any {
	return with(device, "subtitles", map[string]any{
		"externalText":   []string{"webvtt"},
		"externalBitmap": []string{"bitmap-cues-png"},
		"unselectedText": true,
	})
}

func trackByID(tracks []answeredTrack, id string) (answeredTrack, bool) {
	for _, tr := range tracks {
		if tr.TrackID == id {
			return tr, true
		}
	}
	return answeredTrack{}, false
}

// A viewer who opts into unselectedText receives per-track WebVTT links for
// unselected deliverable text subtitles (embedded, beside, and OCR-derived) on
// both Direct Play (file) and HLS playbacks, both when no subtitle is picked and
// when another subtitle is picked. Fetching any unselected link extracts on
// demand and returns WebVTT without a new Play and without disturbing playback.
// Links are strictly scoped to the living playback, and clients without the
// opt-in see identical behavior to today.
func TestUnselectedTextSubtitleLinksWorkWithoutRestartingPlayback(t *testing.T) {
	films := map[string][]byte{
		"Quiet Harbor (2011).mkv": multiSubFilm(t, ".mkv", "aac"),
		"Storm Harbor (2011).mkv": multiSubFilm(t, ".mkv", "ac3"),
	}
	maps.Copy(films, subtitleFilesBeside("Quiet Harbor (2011)"))
	maps.Copy(films, subtitleFilesBeside("Storm Harbor (2011)"))
	deploy := started(t, films)

	for _, tc := range []struct {
		name         string
		film         string
		device       map[string]any
		wantDelivery string
		pickEmbedded bool
	}{
		{"file no initial pick", "Quiet Harbor", withUnselectedText(phone()), "file", false},
		{"file with initial pick", "Quiet Harbor", withUnselectedText(phone()), "file", true},
		{"hls no initial pick", "Storm Harbor", withUnselectedText(mp4Browser()), "hls", false},
		{"hls with initial pick", "Storm Harbor", withUnselectedText(mp4Browser()), "hls", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deploy := *deploy
			deploy.t = t
			titleID := deploy.filmID(tc.film)
			engEmbedded := deploy.subtitleTrack(titleID, "subrip", "eng")
			deuEmbedded := deploy.subtitleTrack(titleID, "ass", "deu")
			pgsTrack := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng")
			ocrTrack := pgsTrack + ".ocr"
			besideFrench := deploy.subtitleFileIn(titleID, "fra")

			req := map[string]any{"titleId": titleID, "device": tc.device}
			if tc.pickEmbedded {
				req["subtitleTrackId"] = engEmbedded
			}

			var got answeredPlay
			deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
			if got.Delivery != tc.wantDelivery {
				t.Fatalf("delivery = %q, want %q", got.Delivery, tc.wantDelivery)
			}
			if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND (plan->>'revision')::int = $2`,
				got.ID, playbacks.TextSubtitleLinksPlanRevision) != 1 {
				t.Errorf("stored plan revision is not %d", playbacks.TextSubtitleLinksPlanRevision)
			}

			// On Direct Play, phone() lists subrip in subtitlesByContainer so
			// engEmbedded stays in-file with no WebVTT link; on HLS every
			// deliverable text track is served as WebVTT.
			if tc.wantDelivery == "file" {
				eng, ok := trackByID(got.Subtitles, engEmbedded)
				if !ok || eng.Delivery != "in-file" || eng.FileOrder == nil || eng.Link != "" {
					t.Fatalf("direct play in-file track %s = %+v, want in-file with fileOrder and no link", engEmbedded, eng)
				}
				wantRefused(t, "in-file track at text link", fetch(t, deploy.base, got.in("subtitles/"+engEmbedded+"/text.vtt"), nil),
					http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
			} else if tc.pickEmbedded {
				sel, ok := trackByID(got.Subtitles, engEmbedded)
				if !ok || sel.Delivery != "webvtt" || sel.Link != got.in("subtitles/selected.vtt") {
					t.Fatalf("selected track %s = %+v, want webvtt at selected.vtt", engEmbedded, sel)
				}
			} else {
				eng, ok := trackByID(got.Subtitles, engEmbedded)
				if !ok || eng.Delivery != "webvtt" || eng.Link != got.in("subtitles/"+engEmbedded+"/text.vtt") {
					t.Fatalf("unselected embedded track %s = %+v, want webvtt per-track link", engEmbedded, eng)
				}
			}

			deu, ok := trackByID(got.Subtitles, deuEmbedded)
			if !ok || deu.Delivery != "webvtt" || deu.Link != got.in("subtitles/"+deuEmbedded+"/text.vtt") {
				t.Fatalf("unselected ass track %s = %+v, want webvtt per-track link", deuEmbedded, deu)
			}
			fra, ok := trackByID(got.Subtitles, besideFrench)
			if !ok || fra.Delivery != "webvtt" || fra.Link != got.in("subtitles/"+besideFrench+"/text.vtt") {
				t.Fatalf("unselected beside track %s = %+v, want webvtt per-track link", besideFrench, fra)
			}
			ocr, ok := trackByID(got.Subtitles, ocrTrack)
			if !ok || ocr.Delivery != "webvtt" || ocr.Link != got.in("subtitles/"+ocrTrack+"/text.vtt") {
				t.Fatalf("unselected derived OCR track %s = %+v, want webvtt per-track link", ocrTrack, ocr)
			}

			// Fetching unselected embedded ASS triggers on-demand extraction and returns WebVTT.
			deuResp := fetch(t, deploy.base, deu.Link, nil)
			if deuResp.status != http.StatusOK || deuResp.header.Get("Content-Type") != "text/vtt" ||
				!strings.Contains(string(deuResp.body), "embedded german") {
				t.Fatalf("fetching unselected embedded ASS: %d %v %q", deuResp.status, deuResp.header, deuResp.body)
			}

			// Fetching unselected beside Windows-1252 SRT converts and returns UTF-8 WebVTT.
			fraResp := fetch(t, deploy.base, fra.Link, nil)
			if fraResp.status != http.StatusOK || fraResp.header.Get("Content-Type") != "text/vtt" ||
				!utf8.Valid(fraResp.body) || !strings.Contains(string(fraResp.body), "café à la crème") {
				t.Fatalf("fetching unselected beside SRT: %d %v %q", fraResp.status, fraResp.header, fraResp.body)
			}

			// Seed OCR result in store and verify per-track link serves it without a new Play.
			const recognised = "WEBVTT\n\n00:00.200 --> 00:01.200\nocr subtitle cue\n"
			copyID, token := deploy.planned(got.ID)
			key := subtitles.DerivedKey(media.Source{ID: copyID, ETag: token}, 4)
			if err := store.NewPosix(deploy.madePath()).Put(context.Background(), key, strings.NewReader(recognised)); err != nil {
				t.Fatal(err)
			}
			ocrResp := fetch(t, deploy.base, ocr.Link, nil)
			if ocrResp.status != http.StatusOK || ocrResp.header.Get("Content-Type") != "text/vtt" || string(ocrResp.body) != recognised {
				t.Fatalf("fetching unselected OCR link: %d %v %q", ocrResp.status, ocrResp.header, ocrResp.body)
			}

			// Playback still lives and was not replaced.
			if live := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, got.ID); live != 1 {
				t.Fatalf("playback %s did not stay live after fetching unselected subtitles", got.ID)
			}

			// Malformed, unlisted, and picture-track ids are refused accurately.
			wantRefused(t, "malformed track id", fetch(t, deploy.base, got.in("subtitles/not-a-track/text.vtt"), nil),
				http.StatusNotFound, "track-not-found", "reload")
			wantRefused(t, "unlisted track id", fetch(t, deploy.base, got.in("subtitles/00000000-0000-0000-0000-000000000000.99/text.vtt"), nil),
				http.StatusNotFound, "track-not-found", "reload")
			wantRefused(t, "picture track id at text link", fetch(t, deploy.base, got.in("subtitles/"+pgsTrack+"/text.vtt"), nil),
				http.StatusUnprocessableEntity, "track-unavailable", "choose-another")

			// A different playback's link cannot read this playback's track IDs after ending this one.
			var other answeredPlay
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": tc.device}), http.StatusCreated, &other)
			if ended := deploy.end(deploy.credential, got.ID); ended.status != http.StatusNoContent {
				t.Fatalf("end playback: %d %q", ended.status, ended.body)
			}
			wantRefused(t, "ended playback text link", fetch(t, deploy.base, deu.Link, nil),
				http.StatusGone, "playback-ended", "play-again")
			if otherResp := fetch(t, deploy.base, other.in("subtitles/"+deuEmbedded+"/text.vtt"), nil); otherResp.status != http.StatusOK {
				t.Fatalf("other live playback link answered %d %q, want 200", otherResp.status, otherResp.body)
			}
			deploy.end(deploy.credential, other.ID)
		})
	}

	t.Run("legacy client without opt-in behaves identically to today", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		titleID := deploy.filmID("Quiet Harbor")
		deuEmbedded := deploy.subtitleTrack(titleID, "ass", "deu")

		var got answeredPlay
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": phone()}), http.StatusCreated, &got)
		for _, sub := range got.Subtitles {
			if sub.Delivery == "webvtt" || sub.Link != "" {
				t.Errorf("legacy client received unexpected webvtt/link subtitle: %+v", sub)
			}
		}
		if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND (plan->>'revision')::int >= $2`,
			got.ID, playbacks.TextSubtitleLinksPlanRevision) != 0 {
			t.Errorf("legacy client plan unexpectedly used revision >= %d", playbacks.TextSubtitleLinksPlanRevision)
		}
		wantRefused(t, "legacy client text link", fetch(t, deploy.base, got.in("subtitles/"+deuEmbedded+"/text.vtt"), nil),
			http.StatusNotFound, "not-offered", "ask-operator")
		deploy.end(deploy.credential, got.ID)
	})

	t.Run("unselectedText without bitmap returns not-offered on bitmap endpoints", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		titleID := deploy.filmID("Quiet Harbor")
		pgsTrack := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng")
		device := with(phone(), "subtitles", map[string]any{
			"externalText":   []string{"webvtt"},
			"unselectedText": true,
		})
		var got answeredPlay
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": device}), http.StatusCreated, &got)
		wantRefused(t, "bitmap manifest without bitmap opt-in", fetch(t, deploy.base, got.in("subtitles/"+pgsTrack+"/bitmap/manifest.json"), nil),
			http.StatusNotFound, "not-offered", "ask-operator")
		wantRefused(t, "bitmap window without bitmap opt-in", fetch(t, deploy.base, got.in("subtitles/"+pgsTrack+"/bitmap/windows/0.pack"), nil),
			http.StatusNotFound, "not-offered", "ask-operator")
		deploy.end(deploy.credential, got.ID)
	})

	t.Run("bitmap without unselectedText returns not-offered on text link", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		titleID := deploy.filmID("Quiet Harbor")
		deuEmbedded := deploy.subtitleTrack(titleID, "ass", "deu")
		device := with(phone(), "subtitles", map[string]any{
			"externalText":   []string{"webvtt"},
			"externalBitmap": []string{"bitmap-cues-png"},
		})
		var got answeredPlay
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": device}), http.StatusCreated, &got)
		wantRefused(t, "text link without unselectedText opt-in", fetch(t, deploy.base, got.in("subtitles/"+deuEmbedded+"/text.vtt"), nil),
			http.StatusNotFound, "not-offered", "ask-operator")
		deploy.end(deploy.credential, got.ID)
	})

	t.Run("direct play file returns Retry-After on newer plan revision", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		titleID := deploy.filmID("Quiet Harbor")
		var got answeredPlay
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": phone()}), http.StatusCreated, &got)
		deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{revision}', to_jsonb($2::int)) WHERE id = $1::uuid`, got.ID, playbacks.PlanRevision+1)
		res := fetch(t, deploy.base, got.Link, nil)
		wantRefused(t, "direct play newer revision", res, http.StatusServiceUnavailable, "unavailable", "retry")
		if res.header.Get("Retry-After") != "1" {
			t.Errorf("Retry-After = %q, want 1", res.header.Get("Retry-After"))
		}
		deploy.end(deploy.credential, got.ID)
	})
}

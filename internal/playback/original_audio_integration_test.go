//go:build integration

package playback_test

import (
	"net/http"
	"testing"
)

// markedOriginalDub is a 2 s H.264 MKV with English (440 Hz) declared first as
// the default track, and Japanese (880 Hz) marked original second.
func markedOriginalDub(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
}

// unmarkedDub is the same layout without any original disposition mark.
func unmarkedDub(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "0")
}

func TestPlayDefaultsToOriginalAudioTrackWhenMarked(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Marked Film (2004).mkv":   markedOriginalDub(t),
		"Unmarked Film (2004).mkv": unmarkedDub(t),
	})
	markedID := deploy.filmID("Marked Film")
	marked := deploy.onlyVersion(markedID)
	var engTrack, jpnTrack string
	for _, track := range marked.Tracks {
		switch track.Language {
		case "eng":
			engTrack = track.ID
		case "jpn":
			jpnTrack = track.ID
		}
	}
	if engTrack == "" || jpnTrack == "" {
		t.Fatalf("missing expected tracks: %+v", marked.Tracks)
	}

	type playResp struct {
		converted
		SelectedAudioTrackID string `json:"selectedAudioTrackId"`
		Audio                []struct {
			TrackID   string `json:"trackId"`
			Delivery  string `json:"delivery"`
			FileOrder *int   `json:"fileOrder"`
		} `json:"audio"`
		How struct {
			Picture struct {
				Sent string `json:"sent"`
			} `json:"picture"`
		} `json:"how"`
	}

	// Direct Play with choosesAudio: true selects the Japanese original track.
	t.Run("direct play selects original", func(t *testing.T) {
		var got playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "device": phone()}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != jpnTrack {
			t.Fatalf("direct play = delivery %q selected %q, want file with %q", got.Delivery, got.SelectedAudioTrackID, jpnTrack)
		}
		if got.Audio[1].TrackID != jpnTrack || got.Audio[1].Delivery != "in-file" || got.Audio[1].FileOrder == nil || *got.Audio[1].FileOrder != 1 {
			t.Fatalf("unexpected audio entry: %+v", got.Audio)
		}
	})

	// Direct Play with choosesAudio: false keeps file delivery and default track without converting.
	t.Run("default-only player keeps file delivery", func(t *testing.T) {
		noChooser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false})
		var got playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "device": noChooser}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("default-only direct play = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}
	})

	// Explicit audioTrackId and preferredAudioLanguage still win.
	t.Run("explicit pick and language hint win", func(t *testing.T) {
		var explicit playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "audioTrackId": engTrack, "device": phone()}), http.StatusCreated, &explicit)
		if explicit.SelectedAudioTrackID != engTrack {
			t.Fatalf("explicit pick selected %q, want %q", explicit.SelectedAudioTrackID, engTrack)
		}
		var hinted playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "preferredAudioLanguage": "eng", "device": phone()}), http.StatusCreated, &hinted)
		if hinted.SelectedAudioTrackID != engTrack {
			t.Fatalf("language hint selected %q, want %q", hinted.SelectedAudioTrackID, engTrack)
		}
		var unmet playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "preferredAudioLanguage": "deu", "device": phone()}), http.StatusCreated, &unmet)
		if unmet.SelectedAudioTrackID != jpnTrack {
			t.Fatalf("unmet hint selected %q, want original %q", unmet.SelectedAudioTrackID, jpnTrack)
		}
	})

	// Remux/copy and re-encode mux the 880 Hz Japanese original tone.
	for _, tc := range []struct {
		name, picture string
		device        map[string]any
	}{
		{"remux", "as-it-is", mp4Browser()},
		{"reencode", "re-encoded", with(mp4Browser(), "cannotPlay", []map[string]any{{"versionId": marked.ID}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got playResp
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "device": tc.device}), http.StatusCreated, &got)
			if got.Delivery != "hls" || got.How.Picture.Sent != tc.picture {
				t.Fatalf("%s = delivery %q picture %q, want hls %q", tc.name, got.Delivery, got.How.Picture.Sent, tc.picture)
			}
			if got.SelectedAudioTrackID != jpnTrack {
				t.Fatalf("%s selected %q, want original %q", tc.name, got.SelectedAudioTrackID, jpnTrack)
			}
			if got.Audio[1].TrackID != jpnTrack || got.Audio[1].Delivery != "in-stream" || got.Audio[0].Delivery != "unavailable" {
				t.Fatalf("%s audio inventory = %+v, want jpn in-stream and eng unavailable", tc.name, got.Audio)
			}
			if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
				t.Fatalf("%s streamed wrong tone: %d positive crossings/s (want ~880)", tc.name, crossings)
			}
		})
	}

	// Unmarked file preserves existing default behavior (440 Hz English default).
	t.Run("unmarked file keeps default behavior", func(t *testing.T) {
		unmarkedID := deploy.filmID("Unmarked Film")
		var direct playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": unmarkedID, "device": phone()}), http.StatusCreated, &direct)
		if direct.Delivery != "file" || direct.SelectedAudioTrackID != "" {
			t.Fatalf("unmarked direct play = delivery %q selected %q, want file with empty selection", direct.Delivery, direct.SelectedAudioTrackID)
		}
		var hls playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": unmarkedID, "device": mp4Browser()}), http.StatusCreated, &hls)
		if hls.Delivery != "hls" || hls.SelectedAudioTrackID != "" || hls.Audio[0].Delivery != "in-stream" {
			t.Fatalf("unmarked hls = %+v, want empty selection and track 0 in-stream", hls)
		}
		if crossings := soundCrossings(t, deploy.whole(hls.converted)); crossings > 600 {
			t.Fatalf("unmarked hls streamed wrong tone: %d positive crossings/s (want ~440)", crossings)
		}
	})
}

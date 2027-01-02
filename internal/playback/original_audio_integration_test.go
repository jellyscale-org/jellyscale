//go:build integration

package playback_test

import (
	"net/http"
	"path/filepath"
	"slices"
	"testing"
)

// markedOriginalAV1 is a 2 s AV1 MKV with English (440 Hz) default and Japanese
// (880 Hz) marked original.
func markedOriginalAV1(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=olive:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libsvtav1", "-preset", "10", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
}

// markedOriginalNoIndex is a distinct video so the scanner gives it its own
// readings row before clearing its keyframe index.
func markedOriginalNoIndex(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=navy:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
}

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

// markedOriginalSubtitled adds an English SubRip subtitle track.
func markedOriginalSubtitled(t *testing.T) []byte {
	t.Helper()
	srt := filepath.Join(t.TempDir(), "eng.srt")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\nhello\n")
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-i", srt,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-metadata:s:s:0", "language=eng",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
}

// markedOriginalAC3 is a 2 s 1280x720 H.264 MKV with English AAC (440 Hz) as
// the default track, and Japanese AC-3 (880 Hz) marked original second.
func markedOriginalAC3(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=1280x720:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a:0", "aac", "-c:a:1", "ac3",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
}

// markedOriginalEngAC3 is a 2 s 320x180 H.264 MKV with English AC-3 (440 Hz) as
// the default track, and Japanese AAC (880 Hz) marked original second.
func markedOriginalEngAC3(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a:0", "ac3", "-c:a:1", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
}

// markedOriginalAC3WithJPNAAC adds a non-original Japanese AAC (880 Hz) track.
func markedOriginalAC3WithJPNAAC(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=1280x720:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2", "-map", "3",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a:0", "aac", "-c:a:1", "ac3", "-c:a:2", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn", "-metadata:s:a:2", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "original", "-disposition:a:2", "0")
}

// markedCommentaryOriginal marks a Japanese commentary track as original while
// English is the default track.
func markedCommentaryOriginal(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "original+comment")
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

type origPlayResp struct {
	converted
	SelectedAudioTrackID    string `json:"selectedAudioTrackId"`
	SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
	Audio                   []struct {
		TrackID   string `json:"trackId"`
		Delivery  string `json:"delivery"`
		FileOrder *int   `json:"fileOrder"`
	} `json:"audio"`
	How struct {
		Picture struct {
			Sent string `json:"sent"`
		} `json:"picture"`
		Why []string `json:"why"`
	} `json:"how"`
}

func playabilityRenditions(t *testing.T, deploy *rig, titleID string, device map[string]any) []struct {
	ID       string `json:"id"`
	Delivery string `json:"delivery"`
} {
	t.Helper()
	var body struct {
		Versions []struct {
			PlayableHere struct {
				Renditions []struct {
					ID       string `json:"id"`
					Delivery string `json:"delivery"`
				} `json:"renditions"`
			} `json:"playableHere"`
		} `json:"versions"`
	}
	deploy.decode(deploy.send(http.MethodPost, "/api/v1/titles/"+titleID+"/playability", deploy.credential, map[string]any{"device": device}), http.StatusOK, &body)
	return body.Versions[0].PlayableHere.Renditions
}

func firstLowerReencodeID(t *testing.T, deploy *rig, titleID string, device map[string]any) string {
	t.Helper()
	renditions := playabilityRenditions(t, deploy, titleID, device)
	for _, r := range renditions {
		if r.ID != "original" {
			return r.ID
		}
	}
	t.Fatalf("no lower re-encoded rendition offered: %+v", renditions)
	return ""
}

func TestPlayDefaultsToOriginalAudioTrackWhenMarked(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Marked Film (2004).mkv":      markedOriginalDub(t),
		"Marked Subtitled (2004).mkv": markedOriginalSubtitled(t),
		"Marked No Index (2004).mkv":  markedOriginalNoIndex(t),
		"Marked AV1 (2004).mkv":       markedOriginalAV1(t),
		"Marked AC3 (2004).mkv":       markedOriginalAC3(t),
		"Marked Eng AC3 (2004).mkv":   markedOriginalEngAC3(t),
		"Marked AC3 Copy (2004).mkv":  markedOriginalAC3WithJPNAAC(t),
		"Marked Comment (2004).mkv":   markedCommentaryOriginal(t),
		"Unmarked Film (2004).mkv":    unmarkedDub(t),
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

	subID := deploy.filmID("Marked Subtitled")
	subVer := deploy.onlyVersion(subID)
	var subEng, engSub string
	for _, track := range subVer.Tracks {
		if track.Kind == "audio" && track.Language == "eng" {
			subEng = track.ID
		}
		if track.Kind == "subtitle" && track.Language == "eng" {
			engSub = track.ID
		}
	}
	if subEng == "" || engSub == "" {
		t.Fatalf("missing English audio or subtitle: %+v", subVer.Tracks)
	}

	noIndexID := deploy.filmID("Marked No Index")
	noIndexVer := deploy.onlyVersion(noIndexID)
	if noIndexVer.ID == marked.ID {
		t.Fatal("Marked No Index unexpectedly shared readings row with Marked Film")
	}
	deploy.sql(`UPDATE readings SET keyframes = '{}', keyframe_state = 'none' WHERE id::text = $1`, noIndexVer.ID)
	var noIndexJpn string
	for _, track := range noIndexVer.Tracks {
		if track.Language == "jpn" {
			noIndexJpn = track.ID
		}
	}
	av1ID := deploy.filmID("Marked AV1")

	ac3ID := deploy.filmID("Marked AC3")
	ac3Ver := deploy.onlyVersion(ac3ID)
	var ac3Jpn string
	for _, track := range ac3Ver.Tracks {
		if track.Language == "jpn" {
			ac3Jpn = track.ID
		}
	}

	engAC3ID := deploy.filmID("Marked Eng AC3")
	engAC3Ver := deploy.onlyVersion(engAC3ID)
	var engAC3Track string
	for _, track := range engAC3Ver.Tracks {
		if track.Language == "eng" {
			engAC3Track = track.ID
		}
	}

	ac3CopyID := deploy.filmID("Marked AC3 Copy")
	ac3CopyVer := deploy.onlyVersion(ac3CopyID)
	var ac3CopyJPNAAC string
	for _, track := range ac3CopyVer.Tracks {
		if track.Language == "jpn" {
			ac3CopyJPNAAC = track.ID
		}
	}

	// Direct Play with choosesAudio: true selects the Japanese original track,
	// both automatically and with uncapped renditionId="original".
	t.Run("direct play selects original", func(t *testing.T) {
		for _, extra := range []map[string]any{
			{},
			{"renditionId": "original"},
		} {
			req := map[string]any{"titleId": markedID, "device": phone()}
			for k, v := range extra {
				req[k] = v
			}
			var got origPlayResp
			deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
			if got.Delivery != "file" || got.SelectedAudioTrackID != jpnTrack {
				t.Fatalf("direct play (%v) = delivery %q selected %q, want file with %q", extra, got.Delivery, got.SelectedAudioTrackID, jpnTrack)
			}
			if got.Audio[1].TrackID != jpnTrack || got.Audio[1].Delivery != "in-file" || got.Audio[1].FileOrder == nil || *got.Audio[1].FileOrder != 1 {
				t.Fatalf("unexpected audio entry: %+v", got.Audio)
			}
		}
	})

	// Capped Direct Play with no hint selects the Japanese original track, both
	// automatically and with renditionId="original".
	t.Run("capped direct play selects original", func(t *testing.T) {
		for _, extra := range []map[string]any{
			{},
			{"renditionId": "original"},
		} {
			req := map[string]any{"titleId": markedID, "device": phone(), "maxBitrate": int64(20_000_000)}
			for k, v := range extra {
				req[k] = v
			}
			var got origPlayResp
			deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
			if got.Delivery != "file" || got.SelectedAudioTrackID != jpnTrack {
				t.Fatalf("capped direct play (%v) = delivery %q selected %q, want file with %q", extra, got.Delivery, got.SelectedAudioTrackID, jpnTrack)
			}
		}
	})

	// File-only players and uncopyable videos keep Direct Play on the file's
	// default rather than refusing or re-encoding the picture just for audio.
	t.Run("file-only player and uncopyable video stay direct play on default", func(t *testing.T) {
		fileOnlyNoChooser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false})
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "device": fileOnlyNoChooser}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("file-only default-only = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}
		if rends := playabilityRenditions(t, deploy, markedID, fileOnlyNoChooser); len(rends) == 0 || rends[0].ID != "original" || rends[0].Delivery != "file" {
			t.Fatalf("playability for file-only default-only = %+v, want original as file", rends)
		}

		fileOnlyAAC := with(phone(), "audio", []map[string]any{{"codec": "aac", "maxChannels": 2}})
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": ac3ID, "device": fileOnlyAAC}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("file-only unsupported original = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}

		hlsNoChooser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false})
		hlsNoChooser = with(hlsNoChooser, "delivery", []string{"file", "hls"})
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": noIndexID, "device": hlsNoChooser}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("uncopyable video = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}
		if rends := playabilityRenditions(t, deploy, noIndexID, hlsNoChooser); len(rends) == 0 || rends[0].ID != "original" || rends[0].Delivery != "file" {
			t.Fatalf("playability for uncopyable video = %+v, want original as file", rends)
		}

		// Silent original on file-only or uncopyable video stays Direct Play on default.
		fileOnlySilent := with(phone(), "cannotPlay", []map[string]any{
			{"versionId": marked.ID, "trackId": jpnTrack, "reason": "sound-did-not-start"},
		})
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "device": fileOnlySilent}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("silent original on file-only = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}

		noIndexSilent := with(hlsNoChooser, "cannotPlay", []map[string]any{
			{"versionId": noIndexVer.ID, "trackId": noIndexJpn, "reason": "sound-did-not-start"},
		})
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": noIndexID, "device": noIndexSilent}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("silent original on uncopyable video = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}

		// AV1 under a data cap that holds the file stays Direct Play on the file default.
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":    av1ID,
			"device":     hlsNoChooser,
			"maxBitrate": int64(20_000_000),
		}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("AV1 under data cap = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":     av1ID,
			"device":      hlsNoChooser,
			"maxBitrate":  int64(20_000_000),
			"renditionId": "original",
		}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("AV1 renditionId=original under data cap = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}
	})

	// Default-only player with matching audio and subtitle hints keeps both
	// Direct Play on the default audio and the honored subtitle track.
	t.Run("default-only player keeps subtitle hint with matching audio hint", func(t *testing.T) {
		noChooser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{"mkv": {"subrip"}, "mp4": {"subrip"}}})
		noChooser = with(noChooser, "delivery", []string{"file", "hls"})
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":                   subID,
			"device":                    noChooser,
			"preferredAudioLanguage":    "eng",
			"preferredSubtitleLanguage": "eng",
		}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != subEng || got.SelectedSubtitleTrackID != engSub {
			t.Fatalf("got delivery=%q audio=%q subtitle=%q, want file, audio %q, and subtitle %q",
				got.Delivery, got.SelectedAudioTrackID, got.SelectedSubtitleTrackID, subEng, engSub)
		}
	})

	// Default-only player gets the exact same Japanese original audio across
	// default Play (copying video over HLS), renditionId="original", lower quality,
	// and data cap, matching playability's announcement.
	t.Run("default-only player gets consistent original audio across qualities and cap", func(t *testing.T) {
		noChooser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false})
		noChooser = with(noChooser, "delivery", []string{"file", "hls"})
		if rends := playabilityRenditions(t, deploy, markedID, noChooser); len(rends) == 0 || rends[0].ID != "original" || rends[0].Delivery != "hls" {
			t.Fatalf("playability for default-only copyable film = %+v, want original as hls", rends)
		}
		lowerID := firstLowerReencodeID(t, deploy, ac3ID, noChooser)
		for _, tc := range []struct {
			name, title, wantTrack, wantPicture string
			extra                               map[string]any
		}{
			{"default", markedID, jpnTrack, "as-it-is", nil},
			{"rendition original", markedID, jpnTrack, "as-it-is", map[string]any{"renditionId": "original"}},
			{"rendition original capped", markedID, jpnTrack, "as-it-is", map[string]any{"renditionId": "original", "maxBitrate": int64(20_000_000)}},
			{"lower quality", ac3ID, ac3Jpn, "re-encoded", map[string]any{"renditionId": lowerID}},
			{"data cap", markedID, jpnTrack, "as-it-is", map[string]any{"maxBitrate": int64(20_000_000)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := map[string]any{"titleId": tc.title, "device": noChooser}
				for k, v := range tc.extra {
					req[k] = v
				}
				var got origPlayResp
				deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
				if got.Delivery != "hls" || got.How.Picture.Sent != tc.wantPicture {
					t.Fatalf("%s = delivery %q picture %q, want hls %q", tc.name, got.Delivery, got.How.Picture.Sent, tc.wantPicture)
				}
				if got.SelectedAudioTrackID != tc.wantTrack {
					t.Fatalf("%s selected %q, want original %q", tc.name, got.SelectedAudioTrackID, tc.wantTrack)
				}
				if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
					t.Fatalf("%s streamed wrong tone: %d positive crossings/s (want ~880)", tc.name, crossings)
				}
			})
		}
	})

	// Default-only player honors preferredAudioLanguage for the marked original
	// (HLS copy), for the default dub (Direct Play), and leaves unmet hints
	// identical to no hint across uncapped, capped, and renditionId="original".
	t.Run("default-only player with language hints", func(t *testing.T) {
		noChooser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false})
		noChooser = with(noChooser, "delivery", []string{"file", "hls"})
		for _, tc := range []struct {
			name, wantDelivery, wantTrack string
			wantHighTone                  bool
			extra                         map[string]any
		}{
			{"no hint", "hls", jpnTrack, true, nil},
			{"jpn hint uncapped", "hls", jpnTrack, true, map[string]any{"preferredAudioLanguage": "jpn"}},
			{"jpn hint capped", "hls", jpnTrack, true, map[string]any{"preferredAudioLanguage": "jpn", "maxBitrate": int64(20_000_000)}},
			{"jpn hint rendition original", "hls", jpnTrack, true, map[string]any{"preferredAudioLanguage": "jpn", "renditionId": "original"}},
			{"jpn hint rendition original capped", "hls", jpnTrack, true, map[string]any{"preferredAudioLanguage": "jpn", "renditionId": "original", "maxBitrate": int64(20_000_000)}},
			{"eng hint uncapped", "file", engTrack, false, map[string]any{"preferredAudioLanguage": "eng"}},
			{"eng hint capped", "file", engTrack, false, map[string]any{"preferredAudioLanguage": "eng", "maxBitrate": int64(20_000_000)}},
			{"eng hint rendition original", "file", engTrack, false, map[string]any{"preferredAudioLanguage": "eng", "renditionId": "original"}},
			{"eng hint rendition original capped", "file", engTrack, false, map[string]any{"preferredAudioLanguage": "eng", "renditionId": "original", "maxBitrate": int64(20_000_000)}},
			{"unmet fra hint uncapped", "hls", jpnTrack, true, map[string]any{"preferredAudioLanguage": "fra"}},
			{"unmet fra hint capped", "hls", jpnTrack, true, map[string]any{"preferredAudioLanguage": "fra", "maxBitrate": int64(20_000_000)}},
			{"unmet fra hint rendition original", "hls", jpnTrack, true, map[string]any{"preferredAudioLanguage": "fra", "renditionId": "original"}},
			{"unmet fra hint rendition original capped", "hls", jpnTrack, true, map[string]any{"preferredAudioLanguage": "fra", "renditionId": "original", "maxBitrate": int64(20_000_000)}},
			{"explicit eng wins over jpn hint", "file", engTrack, false, map[string]any{"audioTrackId": engTrack, "preferredAudioLanguage": "jpn"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := map[string]any{"titleId": markedID, "device": noChooser}
				for k, v := range tc.extra {
					req[k] = v
				}
				var got origPlayResp
				deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
				if got.Delivery != tc.wantDelivery {
					t.Fatalf("%s delivery = %q, want %q", tc.name, got.Delivery, tc.wantDelivery)
				}
				if got.SelectedAudioTrackID != tc.wantTrack {
					t.Fatalf("%s selectedAudioTrackId = %q, want %q", tc.name, got.SelectedAudioTrackID, tc.wantTrack)
				}
				if tc.wantDelivery == "hls" {
					if got.How.Picture.Sent != "as-it-is" {
						t.Fatalf("%s picture = %q, want as-it-is", tc.name, got.How.Picture.Sent)
					}
					if crossings := soundCrossings(t, deploy.whole(got.converted)); tc.wantHighTone && crossings < 700 {
						t.Fatalf("%s streamed wrong tone: %d positive crossings/s (want ~880 jpn)", tc.name, crossings)
					}
				}
			})
		}

		// Where no HLS copy can be made (no index or AV1 under a data cap), a
		// jpn hint keeps Direct Play on the file default without refusing or re-encoding.
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":                noIndexID,
			"device":                 noChooser,
			"preferredAudioLanguage": "jpn",
		}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("uncopyable video with jpn hint = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":                av1ID,
			"device":                 noChooser,
			"maxBitrate":             int64(20_000_000),
			"preferredAudioLanguage": "jpn",
		}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != "" {
			t.Fatalf("AV1 under data cap with jpn hint = delivery %q selected %q, want file with empty selection", got.Delivery, got.SelectedAudioTrackID)
		}

		// Default-only player where the English default is reported cannotPlay
		// falls back to the Japanese original when eng is hinted.
		engCannotPlay := with(noChooser, "cannotPlay", []map[string]any{
			{"versionId": marked.ID, "trackId": engTrack},
		})
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":                markedID,
			"device":                 engCannotPlay,
			"preferredAudioLanguage": "eng",
		}), http.StatusCreated, &got)
		if got.Delivery != "hls" || got.SelectedAudioTrackID != jpnTrack {
			t.Fatalf("default-only with cannotPlay eng default = delivery %q selected %q, want hls with %q", got.Delivery, got.SelectedAudioTrackID, jpnTrack)
		}
		if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
			t.Fatalf("default-only with cannotPlay eng default streamed wrong tone: %d positive crossings/s (want ~880 jpn)", crossings)
		}
	})

	// Choosing player with English AC-3 default + Japanese AAC original, playing
	// AAC only: hinting "eng" delivers English converted over HLS (never Direct
	// Play Japanese), both uncapped, capped, and with renditionId="original".
	t.Run("choosing player with unplayable default matching hint converts default over HLS", func(t *testing.T) {
		aacOnly := with(phone(), "delivery", []string{"file", "hls"})
		aacOnly = with(aacOnly, "audio", []map[string]any{{"codec": "aac", "maxChannels": 2}})
		for _, tc := range []struct {
			name  string
			extra map[string]any
		}{
			{"uncapped", map[string]any{"preferredAudioLanguage": "eng"}},
			{"capped", map[string]any{"preferredAudioLanguage": "eng", "maxBitrate": int64(20_000_000)}},
			{"rendition original", map[string]any{"preferredAudioLanguage": "eng", "renditionId": "original"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := map[string]any{"titleId": engAC3ID, "device": aacOnly}
				for k, v := range tc.extra {
					req[k] = v
				}
				var got origPlayResp
				deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
				if got.Delivery != "hls" || got.SelectedAudioTrackID != engAC3Track {
					t.Fatalf("%s = delivery %q selected %q, want hls with %q", tc.name, got.Delivery, got.SelectedAudioTrackID, engAC3Track)
				}
				if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings > 600 {
					t.Fatalf("%s streamed wrong tone: %d positive crossings/s (want ~440 eng)", tc.name, crossings)
				}
			})
		}
	})

	// choosesAudio: true device that cannot decode AC-3 gets consistent
	// Japanese original audio across default Play (HLS remux copying video),
	// renditionId="original", lower quality, and data cap.
	t.Run("unsupported original codec gets consistent original audio across qualities and cap", func(t *testing.T) {
		aacOnly := with(phone(), "delivery", []string{"file", "hls"})
		aacOnly = with(aacOnly, "audio", []map[string]any{{"codec": "aac", "maxChannels": 2}})
		lowerID := firstLowerReencodeID(t, deploy, ac3ID, aacOnly)
		for _, tc := range []struct {
			name, wantPicture string
			extra             map[string]any
		}{
			{"default", "as-it-is", nil},
			{"rendition original", "as-it-is", map[string]any{"renditionId": "original"}},
			{"rendition original capped", "as-it-is", map[string]any{"renditionId": "original", "maxBitrate": int64(20_000_000)}},
			{"lower quality", "re-encoded", map[string]any{"renditionId": lowerID}},
			{"data cap", "as-it-is", map[string]any{"maxBitrate": int64(20_000_000)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := map[string]any{"titleId": ac3ID, "device": aacOnly}
				for k, v := range tc.extra {
					req[k] = v
				}
				var got origPlayResp
				deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
				if got.Delivery != "hls" || got.How.Picture.Sent != tc.wantPicture {
					t.Fatalf("%s = delivery %q picture %q, want hls %q", tc.name, got.Delivery, got.How.Picture.Sent, tc.wantPicture)
				}
				if got.SelectedAudioTrackID != ac3Jpn {
					t.Fatalf("%s selected %q, want original %q", tc.name, got.SelectedAudioTrackID, ac3Jpn)
				}
				if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
					t.Fatalf("%s streamed wrong tone: %d positive crossings/s (want ~880)", tc.name, crossings)
				}
			})
		}
	})

	// When a same-language playable track exists beside an unplayable original
	// track, Direct Play selects it in-file.
	t.Run("same-language playable track selected in-file", func(t *testing.T) {
		aacOnly := with(phone(), "delivery", []string{"file", "hls"})
		aacOnly = with(aacOnly, "audio", []map[string]any{{"codec": "aac", "maxChannels": 2}})
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": ac3CopyID, "device": aacOnly}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != ac3CopyJPNAAC {
			t.Fatalf("got delivery %q selected %q, want file with %q", got.Delivery, got.SelectedAudioTrackID, ac3CopyJPNAAC)
		}
	})

	// Under a data cap, a matching preferredAudioLanguage is never replaced
	// with the original (on both capped Direct Play and capped HLS copy).
	t.Run("data cap preserves matching preferredAudioLanguage", func(t *testing.T) {
		var cappedDirect origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":                markedID,
			"device":                 phone(),
			"maxBitrate":             int64(20_000_000),
			"preferredAudioLanguage": "eng",
		}), http.StatusCreated, &cappedDirect)
		if cappedDirect.Delivery != "file" || cappedDirect.SelectedAudioTrackID != engTrack {
			t.Fatalf("capped direct play with eng hint = delivery %q selected %q, want file with %q (eng default)",
				cappedDirect.Delivery, cappedDirect.SelectedAudioTrackID, engTrack)
		}

		var cappedHLS origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":                markedID,
			"device":                 mp4Browser(),
			"maxBitrate":             int64(20_000_000),
			"preferredAudioLanguage": "eng",
		}), http.StatusCreated, &cappedHLS)
		if cappedHLS.Delivery != "hls" || cappedHLS.SelectedAudioTrackID != engTrack {
			t.Fatalf("capped HLS with eng hint = delivery %q selected %q, want hls with %q (eng default)",
				cappedHLS.Delivery, cappedHLS.SelectedAudioTrackID, engTrack)
		}
		if crossings := soundCrossings(t, deploy.whole(cappedHLS.converted)); crossings > 600 {
			t.Fatalf("capped HLS with eng hint streamed wrong tone: %d positive crossings/s (want ~440 eng)", crossings)
		}
	})

	// choosesAudio: true reporting silent Japanese AC-3 original stays on
	// Japanese over HLS and reports sound-did-not-start in how.why.
	t.Run("sound-did-not-start on original stays in original language", func(t *testing.T) {
		droppedAC3 := with(phone(), "delivery", []string{"file", "hls"})
		droppedAC3 = with(droppedAC3, "audio", []map[string]any{{"codec": "aac", "maxChannels": 2}})
		droppedAC3 = with(droppedAC3, "cannotPlay", []map[string]any{
			{"versionId": ac3Ver.ID, "trackId": ac3Jpn, "reason": "sound-did-not-start"},
		})
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": ac3ID, "device": droppedAC3}), http.StatusCreated, &got)
		if got.Delivery != "hls" || got.SelectedAudioTrackID != ac3Jpn || !slices.Contains(got.How.Why, "sound-did-not-start") {
			t.Fatalf("silent original got delivery=%q selected=%q why=%v, want hls with %q and sound-did-not-start",
				got.Delivery, got.SelectedAudioTrackID, got.How.Why, ac3Jpn)
		}
		if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
			t.Fatalf("silent original streamed wrong tone: %d positive crossings/s (want ~880 jpn)", crossings)
		}
	})

	// choosesAudio: false reporting silent English default stays on English
	// over HLS and reports sound-did-not-start in how.why.
	t.Run("sound-did-not-start on default stays in default language", func(t *testing.T) {
		silentDefault := with(phone(), "delivery", []string{"file", "hls"})
		silentDefault = with(silentDefault, "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false})
		silentDefault = with(silentDefault, "cannotPlay", []map[string]any{
			{"versionId": marked.ID, "trackId": engTrack, "reason": "sound-did-not-start"},
		})
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "device": silentDefault}), http.StatusCreated, &got)
		if got.Delivery != "hls" || got.SelectedAudioTrackID != engTrack || !slices.Contains(got.How.Why, "sound-did-not-start") {
			t.Fatalf("silent default got delivery=%q selected=%q why=%v, want hls with eng selected and sound-did-not-start",
				got.Delivery, got.SelectedAudioTrackID, got.How.Why)
		}
		if got.Audio[0].Delivery != "separate-stream" {
			t.Fatalf("silent default audio inventory = %+v, want eng track 0 in its own stream", got.Audio)
		}
		if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings > 600 {
			t.Fatalf("silent default streamed wrong tone: %d positive crossings/s (want ~440 eng)", crossings)
		}
	})

	// choosesAudio: true reporting silent English default still selects the
	// playable Japanese original in-file instead of converting English.
	t.Run("choosesAudio true with silent default still picks playable original", func(t *testing.T) {
		silentDefault := with(phone(), "delivery", []string{"file", "hls"})
		silentDefault = with(silentDefault, "cannotPlay", []map[string]any{
			{"versionId": marked.ID, "trackId": engTrack, "reason": "sound-did-not-start"},
		})
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "device": silentDefault}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != jpnTrack {
			t.Fatalf("got delivery=%q selected=%q, want file with playable original %q", got.Delivery, got.SelectedAudioTrackID, jpnTrack)
		}
	})

	// Commentary track marked original is skipped on a converted HLS path.
	t.Run("commentary original skipped on converted path", func(t *testing.T) {
		commentID := deploy.filmID("Marked Comment")
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": commentID, "device": mp4Browser()}), http.StatusCreated, &got)
		if got.Delivery != "hls" || got.SelectedAudioTrackID != got.Audio[0].TrackID || got.Audio[0].Delivery != "separate-stream" {
			t.Fatalf("commentary original = %+v, want hls with default track 0 selected", got)
		}
		if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings > 600 {
			t.Fatalf("commentary original streamed wrong tone: %d positive crossings/s (want ~440 eng)", crossings)
		}
	})

	// Explicit audioTrackId and preferredAudioLanguage still win.
	t.Run("explicit pick and language hint win", func(t *testing.T) {
		var explicit origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "audioTrackId": engTrack, "device": phone()}), http.StatusCreated, &explicit)
		if explicit.SelectedAudioTrackID != engTrack {
			t.Fatalf("explicit pick selected %q, want %q", explicit.SelectedAudioTrackID, engTrack)
		}
		var hinted origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "preferredAudioLanguage": "eng", "device": phone()}), http.StatusCreated, &hinted)
		if hinted.SelectedAudioTrackID != engTrack {
			t.Fatalf("language hint selected %q, want %q", hinted.SelectedAudioTrackID, engTrack)
		}
		var unmet origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "preferredAudioLanguage": "deu", "device": phone()}), http.StatusCreated, &unmet)
		if unmet.SelectedAudioTrackID != jpnTrack {
			t.Fatalf("unmet hint selected %q, want original %q", unmet.SelectedAudioTrackID, jpnTrack)
		}
	})

	// Remux/copy and re-encode play the 880 Hz Japanese original tone.
	for _, tc := range []struct {
		name, picture string
		device        map[string]any
	}{
		{"remux", "as-it-is", mp4Browser()},
		{"reencode", "re-encoded", with(mp4Browser(), "cannotPlay", []map[string]any{{"versionId": marked.ID}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got origPlayResp
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": markedID, "device": tc.device}), http.StatusCreated, &got)
			if got.Delivery != "hls" || got.How.Picture.Sent != tc.picture {
				t.Fatalf("%s = delivery %q picture %q, want hls %q", tc.name, got.Delivery, got.How.Picture.Sent, tc.picture)
			}
			if got.SelectedAudioTrackID != jpnTrack {
				t.Fatalf("%s selected %q, want original %q", tc.name, got.SelectedAudioTrackID, jpnTrack)
			}
			if got.Audio[1].TrackID != jpnTrack || got.Audio[1].Delivery != "separate-stream" || got.Audio[0].Delivery != "separate-stream" {
				t.Fatalf("%s audio inventory = %+v, want jpn and eng each in its own stream", tc.name, got.Audio)
			}
			if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
				t.Fatalf("%s streamed wrong tone: %d positive crossings/s (want ~880)", tc.name, crossings)
			}
		})
	}

	// Unmarked file preserves existing default behavior (440 Hz English default).
	t.Run("unmarked file keeps default behavior", func(t *testing.T) {
		unmarkedID := deploy.filmID("Unmarked Film")
		var direct origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": unmarkedID, "device": phone()}), http.StatusCreated, &direct)
		if direct.Delivery != "file" || direct.SelectedAudioTrackID != "" {
			t.Fatalf("unmarked direct play = delivery %q selected %q, want file with empty selection", direct.Delivery, direct.SelectedAudioTrackID)
		}
		var hls origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": unmarkedID, "device": mp4Browser()}), http.StatusCreated, &hls)
		if hls.Delivery != "hls" || hls.SelectedAudioTrackID != hls.Audio[0].TrackID || hls.Audio[0].Delivery != "separate-stream" {
			t.Fatalf("unmarked hls = %+v, want default track 0 selected", hls)
		}
		if crossings := soundCrossings(t, deploy.whole(hls.converted)); crossings > 600 {
			t.Fatalf("unmarked hls streamed wrong tone: %d positive crossings/s (want ~440)", crossings)
		}
	})
}

func markedOriginalEngAC3AV1(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=maroon:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libsvtav1", "-preset", "10",
		"-c:a:0", "ac3", "-c:a:1", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
}

func markedOriginalEngAC3WithEngAAC(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=purple:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a:0", "ac3", "-c:a:1", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=eng",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
}

func markedOriginalEngAC3WithAltEngAAC(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=brown:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=660:duration=2",
		"-map", "0", "-map", "1", "-map", "2", "-map", "3",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a:0", "ac3", "-c:a:1", "aac", "-c:a:2", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn", "-metadata:s:a:2", "language=eng",
		"-disposition:a:0", "default", "-disposition:a:1", "original", "-disposition:a:2", "0")
}

func markedOriginalEngAC3CopyFailed(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=darkgreen:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a:0", "ac3", "-c:a:1", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn",
		"-disposition:a:0", "default", "-disposition:a:1", "original")
}

func TestPreferredAudioHintNeverRefusesPlayableFilm(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Eng AC3 Jpn Orig (2004).mkv":     markedOriginalEngAC3(t),
		"Eng AC3 AV1 Jpn Orig (2004).mkv": markedOriginalEngAC3AV1(t),
		"Eng AC3 Eng Orig (2004).mkv":     markedOriginalEngAC3WithEngAAC(t),
		"Eng AC3 Alt Eng AAC (2004).mkv":  markedOriginalEngAC3WithAltEngAAC(t),
		"Eng AC3 Copy Failed (2004).mkv":  markedOriginalEngAC3CopyFailed(t),
	}, withOptions(rigOptions{workerCores: 1, maxProcs: 1}))

	engAC3ID := deploy.filmID("Eng AC3 Jpn Orig")
	engAC3Ver := deploy.onlyVersion(engAC3ID)
	var engAC3Track, jpnOrigTrack string
	for _, tr := range engAC3Ver.Tracks {
		if tr.Language == "eng" {
			engAC3Track = tr.ID
		}
		if tr.Language == "jpn" {
			jpnOrigTrack = tr.ID
		}
	}

	av1ID := deploy.filmID("Eng AC3 AV1 Jpn Orig")
	av1Ver := deploy.onlyVersion(av1ID)
	var av1JpnTrack string
	for _, tr := range av1Ver.Tracks {
		if tr.Language == "jpn" {
			av1JpnTrack = tr.ID
		}
	}

	engOrigID := deploy.filmID("Eng AC3 Eng Orig")
	engOrigVer := deploy.onlyVersion(engOrigID)
	var engOrigAAC string
	for _, tr := range engOrigVer.Tracks {
		if tr.Language == "eng" && !tr.Default {
			engOrigAAC = tr.ID
		}
	}

	altID := deploy.filmID("Eng AC3 Alt Eng AAC")
	altVer := deploy.onlyVersion(altID)
	var altEngAAC string
	for _, tr := range altVer.Tracks {
		if tr.Language == "eng" && !tr.Default {
			altEngAAC = tr.ID
		}
	}

	copyFailedID := deploy.filmID("Eng AC3 Copy Failed")
	copyFailedVer := deploy.onlyVersion(copyFailedID)
	var copyFailedJpn string
	for _, tr := range copyFailedVer.Tracks {
		if tr.Language == "jpn" {
			copyFailedJpn = tr.ID
		}
	}
	deploy.sql(`INSERT INTO copy_failures (copy_id, token, failure, attempts, failed_at)
		SELECT id, checked_token, 'failed', 10, now() FROM media_sources WHERE reading_id = $1::uuid`, copyFailedVer.ID)

	fileOnlyAAC := with(phone(), "delivery", []string{"file"})
	fileOnlyAAC = with(fileOnlyAAC, "audio", []map[string]any{{"codec": "aac", "maxChannels": 2}})
	hlsAAC := with(phone(), "delivery", []string{"file", "hls"})
	hlsAAC = with(hlsAAC, "audio", []map[string]any{{"codec": "aac", "maxChannels": 2}})

	// 1. File-only player, uncapped and capped: plays Japanese AAC original, never 422.
	t.Run("file-only uncapped and capped plays jpn original", func(t *testing.T) {
		for _, capRate := range []int64{0, 20_000_000} {
			req := map[string]any{"titleId": engAC3ID, "device": fileOnlyAAC, "preferredAudioLanguage": "eng"}
			if capRate > 0 {
				req["maxBitrate"] = capRate
			}
			var got origPlayResp
			deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
			if got.Delivery != "file" || got.SelectedAudioTrackID != jpnOrigTrack {
				t.Fatalf("cap=%d got delivery=%q selected=%q, want file with %q", capRate, got.Delivery, got.SelectedAudioTrackID, jpnOrigTrack)
			}
			if got.Audio[0].Delivery != "unavailable" || got.Audio[1].Delivery != "in-file" {
				t.Fatalf("cap=%d audio = %+v, want track 0 unavailable and track 1 in-file", capRate, got.Audio)
			}
		}
	})

	// 2. AV1 picture under 20 Mbit/s cap (with 1-core worker unable to re-encode): plays Japanese AAC original, no re-encode.
	t.Run("AV1 under 20M cap plays jpn original without re-encode", func(t *testing.T) {
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":                av1ID,
			"device":                 hlsAAC,
			"maxBitrate":             int64(20_000_000),
			"preferredAudioLanguage": "eng",
		}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != av1JpnTrack {
			t.Fatalf("AV1 capped got delivery=%q selected=%q, want file with %q", got.Delivery, got.SelectedAudioTrackID, av1JpnTrack)
		}
		if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`); jobs != 0 {
			t.Fatalf("AV1 capped created %d transcode_jobs, want 0", jobs)
		}
	})

	// 3. AV1 picture, file-only: plays Japanese AAC original, never 422.
	t.Run("AV1 file-only plays jpn original", func(t *testing.T) {
		var got origPlayResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId":                av1ID,
			"device":                 fileOnlyAAC,
			"preferredAudioLanguage": "eng",
		}), http.StatusCreated, &got)
		if got.Delivery != "file" || got.SelectedAudioTrackID != av1JpnTrack {
			t.Fatalf("AV1 file-only got delivery=%q selected=%q, want file with %q", got.Delivery, got.SelectedAudioTrackID, av1JpnTrack)
		}
	})

	// 4. Marked original is English AAC, file-only and file+hls: Direct Plays English AAC.
	t.Run("eng AAC marked original Direct Plays without refusal or conversion", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			device  map[string]any
			capRate int64
		}{
			{"file-only uncapped", fileOnlyAAC, 0},
			{"file-only capped", fileOnlyAAC, 20_000_000},
			{"file+hls uncapped", hlsAAC, 0},
			{"file+hls capped", hlsAAC, 20_000_000},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := map[string]any{"titleId": engOrigID, "device": tc.device, "preferredAudioLanguage": "eng"}
				if tc.capRate > 0 {
					req["maxBitrate"] = tc.capRate
				}
				var got origPlayResp
				deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
				if got.Delivery != "file" || got.SelectedAudioTrackID != engOrigAAC {
					t.Fatalf("%s got delivery=%q selected=%q, want file with %q", tc.name, got.Delivery, got.SelectedAudioTrackID, engOrigAAC)
				}
			})
		}
	})

	// 5. Playable English AAC alternate alongside English AC3 default and Japanese original.
	t.Run("playable eng AAC alternate Direct Plays instead of converting AC3", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			device  map[string]any
			capRate int64
		}{
			{"file-only uncapped", fileOnlyAAC, 0},
			{"file+hls uncapped", hlsAAC, 0},
			{"file+hls capped", hlsAAC, 20_000_000},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := map[string]any{"titleId": altID, "device": tc.device, "preferredAudioLanguage": "eng"}
				if tc.capRate > 0 {
					req["maxBitrate"] = tc.capRate
				}
				var got origPlayResp
				deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
				if got.Delivery != "file" || got.SelectedAudioTrackID != altEngAAC {
					t.Fatalf("%s got delivery=%q selected=%q, want file with %q", tc.name, got.Delivery, got.SelectedAudioTrackID, altEngAAC)
				}
			})
		}
	})

	// 6. Copy failure in Postgres falls back to Direct Play on Japanese original instead of re-encoding.
	t.Run("copy failure falls back to Direct Play on jpn original", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			capRate int64
		}{
			{"uncapped", 0},
			{"capped", 20_000_000},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := map[string]any{"titleId": copyFailedID, "device": hlsAAC, "preferredAudioLanguage": "eng"}
				if tc.capRate > 0 {
					req["maxBitrate"] = tc.capRate
				}
				var got origPlayResp
				deploy.decode(deploy.play(deploy.credential, req), http.StatusCreated, &got)
				if got.Delivery != "file" || got.SelectedAudioTrackID != copyFailedJpn {
					t.Fatalf("%s got delivery=%q selected=%q, want file with %q", tc.name, got.Delivery, got.SelectedAudioTrackID, copyFailedJpn)
				}
			})
		}
	})

	// 7. Explicit audioTrackId pointing at unplayable English AC3 still refuses on file-only.
	t.Run("explicit unplayable pick still refuses on file-only", func(t *testing.T) {
		wantRefused(t, "explicit eng AC3 on file-only", deploy.play(deploy.credential, map[string]any{
			"titleId":      engAC3ID,
			"device":       fileOnlyAAC,
			"audioTrackId": engAC3Track,
		}), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	})
}

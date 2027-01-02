//go:build integration

package playback_test

import (
	"encoding/binary"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/testenv"
)

func TestPlayHonorsTrackPicksInFileAndConvertedPlayback(t *testing.T) {
	filmBytes := subtitled(t)
	cueTime, err := strconv.ParseFloat(probed(t, filmBytes, "s:0", "packet=pts_time"), 64)
	if err != nil {
		t.Fatal(err)
	}
	cue := fmt.Sprintf("00:%06.3f -->", cueTime-float64(startOf(t, filmBytes))/1000)
	deploy := started(t, map[string][]byte{"Two Tracks (2004).mkv": filmBytes})
	titleID := deploy.filmID("Two Tracks")
	film := deploy.onlyVersion(titleID)
	var alternate, subtitle, otherSubtitle string
	for _, track := range film.Tracks {
		switch {
		case track.Kind == "audio" && !track.Default:
			alternate = track.ID
		case track.Kind == "subtitle" && subtitle == "":
			subtitle = track.ID
		case track.Kind == "subtitle":
			otherSubtitle = track.ID
		}
	}
	if alternate == "" || subtitle == "" || otherSubtitle == "" {
		t.Fatalf("the fixture is missing a track: %+v", film.Tracks)
	}
	request := map[string]any{"titleId": titleID, "audioTrackId": alternate, "subtitleTrackId": subtitle, "device": phone(), "startMs": 500}
	wrongKind := with(request, "audioTrackId", subtitle)
	wantRefused(t, "a subtitle ID in the audio pick", deploy.play(deploy.credential, wrongKind), 404, "track-not-found", "reload")
	noChooser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false})
	wantRefused(t, "an alternate track on a default-only player", deploy.play(deploy.credential, with(request, "device", noChooser)), 422, "device-cannot-play", "choose-another")
	if got := deploy.count("SELECT count(*) FROM playbacks"); got != 0 {
		t.Fatalf("refused picks left %d playbacks", got)
	}

	type delivery struct {
		TrackID, Delivery, Link string
		FileOrder               *int
	}
	for _, player := range []struct {
		name, delivery, picture string
		device                  map[string]any
	}{
		{"file", "file", "as-it-is", phone()},
		{"remux", "hls", "as-it-is", mp4Browser()},
		{"reencode", "hls", "re-encoded", with(mp4Browser(), "cannotPlay", []map[string]any{{"versionId": film.ID}})},
	} {
		t.Run(player.name, func(t *testing.T) {
			deploy := *deploy
			deploy.t = t
			var got struct {
				converted
				SelectedAudioTrackID, SelectedSubtitleTrackID string
				Audio, Subtitles                              []delivery
				How                                           struct{ Picture struct{ Sent string } }
			}
			deploy.decode(deploy.play(deploy.credential, with(request, "device", player.device)), http.StatusCreated, &got)
			if got.VersionID != film.ID || got.Delivery != player.delivery || got.How.Picture.Sent != player.picture ||
				got.SelectedAudioTrackID != alternate || got.SelectedSubtitleTrackID != subtitle {
				t.Fatalf("unexpected plan: %+v", got)
			}
			if len(got.Audio) != 2 || got.Audio[1].TrackID != alternate || len(got.Subtitles) != 2 || got.Subtitles[0].TrackID != subtitle {
				t.Fatalf("wrong track inventory: audio %+v, subtitles %+v", got.Audio, got.Subtitles)
			}
			audio, text := got.Audio[1], got.Subtitles[0]
			if got.Delivery == "file" {
				if audio.Delivery != "in-file" || audio.FileOrder == nil || *audio.FileOrder != 1 ||
					text.Delivery != "in-file" || text.FileOrder == nil || *text.FileOrder != 0 || text.Link != "" {
					t.Fatalf("wrong in-file instructions: audio %+v, subtitle %+v", audio, text)
				}
				wantRefused(t, "guessing a subtitle URL", fetch(t, deploy.base, got.in("subtitles/selected.vtt"), nil), 404, "not-offered", "ask-operator")
				return
			}
			if got.Audio[0].Delivery != "separate-stream" || audio.Delivery != "separate-stream" || text.Delivery != "webvtt" || text.Link == "" || got.Subtitles[1].Link != "" {
				t.Fatalf("wrong converted instructions: audio %+v, subtitles %+v", got.Audio, got.Subtitles)
			}
			// The default tone has 440 cycles/s; the picked tone has 880.
			if crossings := soundCrossings(t, deploy.whole(got.converted)); crossings < 700 {
				t.Fatalf("stream played the wrong tone: %d positive crossings in one second", crossings)
			}
			textResponse := fetch(t, deploy.base, text.Link, nil)
			if textResponse.status != http.StatusOK || textResponse.header.Get("Content-Type") != "text/vtt" ||
				!strings.HasPrefix(string(textResponse.body), "WEBVTT") || !strings.Contains(string(textResponse.body), cue) ||
				!strings.Contains(string(textResponse.body), "inside") || strings.Contains(string(textResponse.body), "styled") {
				t.Fatalf("wrong subtitle: %d %v %q", textResponse.status, textResponse.header, textResponse.body)
			}
			if ended := deploy.end(deploy.credential, got.ID); ended.status != http.StatusNoContent {
				t.Fatalf("end playback: %d %q", ended.status, ended.body)
			}
			wantRefused(t, "subtitle after end", fetch(t, deploy.base, text.Link, nil), 410, "playback-ended", "play-again")
		})
	}
}

func soundCrossings(t *testing.T, content []byte) int {
	t.Helper()
	source := filepath.Join(t.TempDir(), "stream.mp4")
	writeText(t, source, string(content))
	pcm, err := testenv.Command(t, "ffmpeg", "-v", "error", "-i", source, "-map", "0:a:0", "-ac", "1", "-ss", "0.25", "-t", "1", "-f", "s16le", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	var previous int16
	var crossings int
	for offset := 0; offset+1 < len(pcm); offset += 2 {
		sample := int16(binary.LittleEndian.Uint16(pcm[offset:]))
		if previous < 0 && sample >= 0 {
			crossings++
		}
		previous = sample
	}
	return crossings
}

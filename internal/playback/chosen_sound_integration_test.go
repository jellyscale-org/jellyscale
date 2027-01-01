//go:build integration

package playback_test

import (
	"net/http"
	"strings"
	"testing"
)

// dualSound is a 2 s H.264 film with a TrueHD 5.1 English default and a
// same-language E-AC-3 5.1 track, both inside the file. The pinned encoder
// makes TrueHD only up to 5.1, so the 7.1 default case is pinned by a unit
// test instead.
func dualSound(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-ac:1", "6", "-strict", "-2", "-c:a:0", "truehd", "-ac:2", "6", "-c:a:1", "eac3",
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-metadata:s:a:1", "language=eng", "-disposition:a:1", "0")
}

type soundAnswer struct {
	Delivery string `json:"delivery"`
	Link     string `json:"link"`
	How      struct {
		Picture struct {
			Sent string `json:"sent"`
		} `json:"picture"`
		Sound struct {
			Sent         string `json:"sent"`
			Codec        string `json:"codec"`
			Channels     int    `json:"channels"`
			FilmCodec    string `json:"filmCodec"`
			FilmChannels int    `json:"filmChannels"`
		} `json:"sound"`
		Why []string `json:"why"`
	} `json:"how"`
	Audio []struct {
		TrackID  string  `json:"trackId"`
		Delivery string  `json:"delivery"`
		Reason   *string `json:"reason"`
	} `json:"audio"`
}

// checkCopiedSound pins what Play answers when it copies an alternate track:
// how.sound names the track as sent as it is, only that track is delivered as
// told, and the sound sent carries its codec and channels.
func checkCopiedSound(t *testing.T, deploy *rig, got soundAnswer, altID, picture, delivery string) {
	t.Helper()
	sound := got.How.Sound
	if sound.Sent != "as-it-is" || sound.Codec != "eac3" || sound.Channels != 6 ||
		sound.FilmCodec != "eac3" || sound.FilmChannels != 6 {
		t.Errorf("how.sound is %+v, want the copied eac3 5.1 track as it is", sound)
	}
	if got.How.Picture.Sent != picture {
		t.Errorf("the picture was sent as %q, want %q", got.How.Picture.Sent, picture)
	}
	for _, reason := range got.How.Why {
		if reason == "sound-not-played" {
			t.Error("why says sound-not-played though the chosen track was copied")
		}
	}
	for _, track := range got.Audio {
		if track.TrackID == altID {
			if track.Delivery != delivery || track.Reason != nil {
				t.Errorf("the chosen track is %+v, want the %s entry with no reason", track, delivery)
			}
			continue
		}
		if track.Delivery != "unavailable" {
			t.Errorf("the other sound is %+v, want unavailable", track)
		}
	}
	master := fetch(t, deploy.base, got.Link, nil)
	if master.status != http.StatusOK {
		t.Fatalf("the master playlist: %d %s", master.status, master.body)
	}
	if !strings.Contains(string(master.body), "ec-3") {
		t.Errorf("the master playlist %q does not name ec-3", master.body)
	}
	// Combined, the playlist describes no sound; apart, every sound it lists is the chosen track.
	listed := 0
	for line := range strings.Lines(string(master.body)) {
		if !strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			continue
		}
		listed++
		if !strings.Contains(line, `STABLE-RENDITION-ID="`+altID+".") {
			t.Errorf("the master playlist lists another track's sound: %s", line)
		}
	}
	if apart := delivery == "separate-stream"; apart != (listed > 0) {
		t.Errorf("the master playlist %q lists %d audio renditions", master.body, listed)
	}
	if sent := probed(t, deploy.whole(converted{Link: got.Link}), "a:0", "stream=codec_name,channels"); sent != "eac3,6" {
		t.Errorf("the sound sent is %s, want eac3,6", sent)
	}
}

// A Play with no pick copies a playable same-language alternate instead of
// converting the default. It does so with its own picture and with a picture
// that must be re-encoded; the first sends it inside the picture's stream and
// the second as a stream of its own.
func TestNoPickCopiesTheAlternateSoundOnBothPicturePaths(t *testing.T) {
	deploy := started(t, map[string][]byte{"Double Tide (2004).mkv": dualSound(t)})
	titleID := deploy.filmID("Double Tide")
	film := deploy.onlyVersion(titleID)
	altID := ""
	for _, track := range film.Tracks {
		if track.Kind == "audio" && !track.Default {
			altID = track.ID
		}
	}
	if altID == "" {
		t.Fatal("the film has no alternate audio track")
	}

	eac3Device := with(mp4Browser(), "audio", []map[string]any{
		{"codec": "eac3", "maxChannels": 6}, {"codec": "aac", "maxChannels": 2},
	})
	var copied soundAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": eac3Device}), http.StatusCreated, &copied)
	checkCopiedSound(t, deploy, copied, altID, "as-it-is", "in-stream")

	smallPicture := with(eac3Device, "video", []map[string]any{
		{"codec": "h264", "profiles": []string{"high"}, "maxWidth": 160, "maxHeight": 90, "ranges": []string{"sdr"}},
	})
	var reencoded soundAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": smallPicture}), http.StatusCreated, &reencoded)
	checkCopiedSound(t, deploy, reencoded, altID, "re-encoded", "separate-stream")

	if copied.Link == reencoded.Link {
		t.Error("the two playbacks should have distinct links")
	}
}

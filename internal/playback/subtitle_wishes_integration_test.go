//go:build integration

package playback_test

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
)

// signedFilm is a 4 s H.264 MKV with English (default) and Portuguese AAC sounds
// and, in order, English subtitles, English forced signs and Portuguese
// subtitles, all SubRip.
func signedFilm(t *testing.T) []byte {
	t.Helper()
	srt := filepath.Join(t.TempDir(), "lines.srt")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\nwords\n")
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-f", "lavfi", "-i", "sine=frequency=880:duration=4",
		"-i", srt, "-i", srt, "-i", srt,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3", "-map", "4", "-map", "5",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-c:a", "aac", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=por",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=eng", "-metadata:s:s:2", "language=por",
		"-disposition:a:0", "default", "-disposition:a:1", "0",
		"-disposition:s:0", "0", "-disposition:s:1", "forced", "-disposition:s:2", "0")
}

type wishedPlay struct {
	ID                      string            `json:"id"`
	Delivery                string            `json:"delivery"`
	SelectedAudioTrackID    string            `json:"selectedAudioTrackId"`
	SelectedSubtitleTrackID string            `json:"selectedSubtitleTrackId"`
	SubtitleWishes          map[string]string `json:"subtitleWishes"`
	How                     struct {
		Picture struct {
			Sent string `json:"sent"`
		} `json:"picture"`
	} `json:"how"`
	Audio []struct {
		TrackID                       string `json:"trackId"`
		AutomaticSubtitleTrackID      string `json:"automaticSubtitleTrackId"`
		AutomaticSubtitleNeedsNewPlay *bool  `json:"automaticSubtitleNeedsNewPlay"`
	} `json:"audio"`
}

type wishedDelivery struct {
	SelectedSubtitleTrackID *string           `json:"selectedSubtitleTrackId"`
	SubtitleWishes          map[string]string `json:"subtitleWishes"`
}

// wishedFilm is the signed film's title and the ids of its tracks, in the order
// signedFilm declares them.
func wishedFilm(t *testing.T, deploy *rig) (title string, eng, por, subEng, signs, subPor string) {
	t.Helper()
	title = deploy.filmID("Signed Tide")
	var tracks []string
	for _, track := range deploy.onlyVersion(title).Tracks {
		if track.Kind == "audio" || track.Kind == "subtitle" {
			tracks = append(tracks, track.ID)
		}
	}
	if len(tracks) != 5 {
		t.Fatalf("the film has tracks %v", tracks)
	}
	return title, tracks[0], tracks[1], tracks[2], tracks[3], tracks[4]
}

func (deploy *rig) wishes(title string, device map[string]any, fields map[string]any) wishedPlay {
	deploy.t.Helper()
	request := map[string]any{"titleId": title, "device": device}
	for field, value := range fields {
		request[field] = value
	}
	var got wishedPlay
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	return got
}

func (deploy *rig) finish(playbackID string) {
	deploy.t.Helper()
	if ended := deploy.end(deploy.credential, playbackID); ended.status != http.StatusNoContent {
		deploy.t.Fatalf("end playback: %d %s", ended.status, ended.body)
	}
}

func wantWishes(t *testing.T, what, got string, wishes map[string]string, want string, wantWishes map[string]string) {
	t.Helper()
	if got != want || fmt.Sprint(wishes) != fmt.Sprint(wantWishes) {
		t.Errorf("%s: subtitle %q wishes %v, want %q %v", what, got, wishes, want, wantWishes)
	}
}

// The wishes choose a subtitle and change nothing else about how the film is
// sent: a Play with them is delivered as the same Play without, is refused by
// neither, and reads its delivery back with what was chosen.
func TestPlayShowsSubtitlesAndSignsAsWished(t *testing.T) {
	deploy := started(t, map[string][]byte{"Signed Tide (2004).mkv": signedFilm(t)})
	title, eng, por, subEng, signs, subPor := wishedFilm(t, deploy)
	whenNeeded := map[string]any{"preferredSubtitleLanguage": "por", "subtitleMode": "when-needed", "showSigns": true}

	plain := deploy.wishes(title, phone(), nil)
	deploy.finish(plain.ID)
	if plain.SubtitleWishes != nil || plain.SelectedSubtitleTrackID != "" {
		t.Errorf("no wish: %q %v", plain.SelectedSubtitleTrackID, plain.SubtitleWishes)
	}

	got := deploy.wishes(title, phone(), whenNeeded)
	if got.Delivery != plain.Delivery || got.How.Picture.Sent != plain.How.Picture.Sent {
		t.Errorf("the wishes changed the delivery to %s %s", got.Delivery, got.How.Picture.Sent)
	}
	shown := map[string]string{"language": "shown"}
	wantWishes(t, "another language", got.SelectedSubtitleTrackID, got.SubtitleWishes, subPor, shown)
	// Over the Portuguese sound only the signs would show, and it has none.
	want := map[string]string{eng: subPor + " false", por: " <nil>"}
	for _, sent := range got.Audio {
		needs := "<nil>"
		if sent.AutomaticSubtitleNeedsNewPlay != nil {
			needs = fmt.Sprint(*sent.AutomaticSubtitleNeedsNewPlay)
		}
		if automatic := sent.AutomaticSubtitleTrackID + " " + needs; automatic != want[sent.TrackID] {
			t.Errorf("sound %s: automatic %q, want %q", sent.TrackID, automatic, want[sent.TrackID])
		}
	}
	var read wishedDelivery
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/playbacks/"+got.ID+"/delivery", deploy.credential, nil), http.StatusOK, &read)
	if read.SelectedSubtitleTrackID == nil || *read.SelectedSubtitleTrackID != subPor {
		t.Errorf("delivery reads subtitle %v, want %s", read.SelectedSubtitleTrackID, subPor)
	}
	wantWishes(t, "delivery", subPor, read.SubtitleWishes, subPor, shown)
	deploy.finish(got.ID)

	// The same film over its Portuguese sound needs none.
	got = deploy.wishes(title, phone(), map[string]any{"preferredSubtitleLanguage": "por", "subtitleMode": "when-needed",
		"showSigns": true, "preferredAudioLanguage": "por"})
	wantWishes(t, "the language heard", got.SelectedSubtitleTrackID, got.SubtitleWishes, "",
		map[string]string{"language": "not-needed", "signs": "no-track"})
	deploy.finish(got.ID)

	got = deploy.wishes(title, phone(), map[string]any{"showSigns": true})
	wantWishes(t, "signs alone", got.SelectedSubtitleTrackID, got.SubtitleWishes, signs, map[string]string{"signs": "shown"})
	deploy.finish(got.ID)

	got = deploy.wishes(title, phone(), map[string]any{"preferredSubtitleLanguage": "por", "showSigns": true, "subtitleTrackId": subEng})
	wantWishes(t, "a pick", got.SelectedSubtitleTrackID, got.SubtitleWishes, subEng, nil)
	deploy.finish(got.ID)

	// A browser is sent the other sound in a copy of the picture, the subtitle
	// decided against that sound.
	got = deploy.wishes(title, mp4Browser(), map[string]any{"preferredSubtitleLanguage": "por", "subtitleMode": "when-needed",
		"preferredAudioLanguage": "por"})
	if got.Delivery != "hls" || got.How.Picture.Sent != "as-it-is" || got.SelectedAudioTrackID != por {
		t.Errorf("browser: %s %s %s, want the picture copied with %s", got.Delivery, got.How.Picture.Sent, got.SelectedAudioTrackID, por)
	}
	wantWishes(t, "browser", got.SelectedSubtitleTrackID, got.SubtitleWishes, "", map[string]string{"language": "not-needed"})
	deploy.finish(got.ID)
}

// With no worker to read a WebVTT track, a wish that needs one is told as not
// delivered and Play answers all the same.
func TestPlayNeverRefusesForASubtitleWish(t *testing.T) {
	deploy := started(t, map[string][]byte{"Signed Tide (2004).mkv": signedFilm(t)},
		withOptions(rigOptions{workerAlive: func(context.Context) (bool, error) { return false, nil }}))
	title, _, _, _, signs, subPor := wishedFilm(t, deploy)
	device := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": true,
		"subtitlesByContainer": map[string][]string{}})

	got := deploy.wishes(title, device, map[string]any{"preferredSubtitleLanguage": "por", "showSigns": true})
	if got.Delivery != "file" {
		t.Errorf("delivered as %s, want the file", got.Delivery)
	}
	wantWishes(t, "no worker", got.SelectedSubtitleTrackID, got.SubtitleWishes, "", map[string]string{
		"language": "not-delivered", "languageTrackId": subPor, "signs": "not-delivered", "signsTrackId": signs})
	deploy.finish(got.ID)
}

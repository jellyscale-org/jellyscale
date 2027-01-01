//go:build integration

package playback_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/spec"
	"jellyscale/internal/testenv"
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

// Off shows none whatever is wished, signs included, and the film is sent as
// without a wish. False is no Off.
func TestPlayShowsNoSubtitleWhenSubtitlesAreOff(t *testing.T) {
	deploy := started(t, map[string][]byte{"Signed Tide (2004).mkv": signedFilm(t)})
	title, _, _, _, _, subPor := wishedFilm(t, deploy)
	plain := deploy.wishes(title, phone(), nil)
	deploy.finish(plain.ID)

	for _, asked := range []map[string]any{
		{},
		{"preferredSubtitleLanguage": "por"},
		{"preferredSubtitleLanguage": "por", "subtitleMode": "when-needed"},
		{"showSigns": true},
		{"preferredSubtitleLanguage": "por", "subtitleMode": "when-needed", "showSigns": true},
	} {
		name := fmt.Sprint("off with ", asked)
		asked["subtitlesOff"] = true
		got := deploy.wishes(title, phone(), asked)
		wantWishes(t, name, got.SelectedSubtitleTrackID, got.SubtitleWishes, "", nil)
		if got.Delivery != plain.Delivery || got.How.Picture.Sent != plain.How.Picture.Sent {
			t.Errorf("%s: sent %s %s", name, got.Delivery, got.How.Picture.Sent)
		}
		for _, sound := range got.Audio {
			if sound.AutomaticSubtitleTrackID != "" {
				t.Errorf("%s: sound %s is given subtitle %s", name, sound.TrackID, sound.AutomaticSubtitleTrackID)
			}
		}
		deploy.finish(got.ID)
	}

	got := deploy.wishes(title, phone(), map[string]any{"subtitlesOff": false, "preferredSubtitleLanguage": "por"})
	wantWishes(t, "off false", got.SelectedSubtitleTrackID, got.SubtitleWishes, subPor, map[string]string{"language": "shown"})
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

// A text subtitle file beside the film is chosen for the language wished for,
// and the film is sent as it is sent without the wish: as the file, and as an
// HLS copy of the picture with its sound converted.
func TestPlayShowsASubtitleFileBesideTheFilmForTheLanguageWished(t *testing.T) {
	hdr := labelled(t, testenv.HDRFilm{Base: "pq"})
	films := map[string][]byte{"Wide Tide (2004).mp4": hdr, "Loud Tide (2004).mkv": withAC3Sound(t, hdr)}
	maps.Copy(films, subtitleFilesBeside("Wide Tide (2004)"))
	maps.Copy(films, subtitleFilesBeside("Loud Tide (2004)"))
	deploy := started(t, films)

	asFile := hevcPlayer([]string{"file", "hls"}, []string{"hdr10"}, []int{})
	for _, test := range []struct {
		name, film, delivery, sound string
		device                      map[string]any
	}{
		{"sent as it is", "Wide Tide", "file", "as-it-is", asFile},
		{"its sound converted", "Loud Tide", "hls", "converted", with(asFile, "delivery", []string{"hls"})},
	} {
		t.Run(test.name, func(t *testing.T) {
			deploy := *deploy
			deploy.t = t
			titleID := deploy.filmID(test.film)
			file := deploy.subtitleFileIn(titleID, "eng")
			type answer struct {
				converted
				SelectedSubtitleTrackID string
				SubtitleWishes          map[string]string
				Subtitles               []answeredTrack
				How                     struct {
					Picture map[string]any
					Sound   map[string]any
				}
			}
			play := func(request map[string]any) (got answer) {
				deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
				return got
			}
			plain := play(map[string]any{"titleId": titleID, "device": test.device})
			deploy.finish(plain.ID)
			got := play(map[string]any{"titleId": titleID, "device": test.device, "preferredSubtitleLanguage": "eng"})
			defer deploy.finish(got.ID)

			wantWishes(t, test.name, got.SelectedSubtitleTrackID, got.SubtitleWishes, file, map[string]string{"language": "shown"})
			if got.Delivery != test.delivery || got.Delivery != plain.Delivery || got.How.Sound["sent"] != test.sound ||
				got.How.Picture["sent"] != "as-it-is" || !reflect.DeepEqual(got.How, plain.How) {
				t.Errorf("sent %s %+v, want the film as without the wish: %s %+v", got.Delivery, got.How, plain.Delivery, plain.How)
			}
			link := ""
			for _, track := range got.Subtitles {
				if track.TrackID == file && track.Delivery == "webvtt" {
					link = track.Link
				}
			}
			if link == "" {
				t.Fatalf("the file has no WebVTT link: %+v", got.Subtitles)
			}
			if text := fetch(t, deploy.base, link, nil); text.status != http.StatusOK || !strings.Contains(string(text.body), "srt beside") {
				t.Errorf("the subtitle: %d %q", text.status, text.body)
			}
		})
	}
}

// A file that turns out to be no subtitle is found at its link while the film
// plays on, and the next Play leaves the wish unmet.
func TestPlayCarriesOnWhenTheSubtitleFileBesideTheFilmCannotBeRead(t *testing.T) {
	films := map[string][]byte{
		"Odd Tide (2004).mkv":    clip(t, ".mkv", "navy", 180),
		"Odd Tide (2004).en.srt": []byte("this is not a subtitle file\x00\x01\x02"),
	}
	// Preparation after the scan would race the first Play to the file; without
	// it, only the link reads the file.
	deploy := started(t, films, func(deploy *rig) {
		deploy.lines = append(deploy.lines, "location.films.prepareSubtitles = off")
	})
	titleID := deploy.filmID("Odd Tide")
	file := deploy.subtitleFileIn(titleID, "eng")
	wished := map[string]any{"titleId": titleID, "device": phone(), "preferredSubtitleLanguage": "eng"}
	type answer struct {
		converted
		SelectedSubtitleTrackID string
		SubtitleWishes          map[string]string
	}

	var got answer
	deploy.decode(deploy.play(deploy.credential, wished), http.StatusCreated, &got)
	wantWishes(t, "before the file is read", got.SelectedSubtitleTrackID, got.SubtitleWishes, file, map[string]string{"language": "shown"})
	wantRefused(t, "the link of a file that is no subtitle", fetch(t, deploy.base, got.in("subtitles/selected.vtt"), nil),
		http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
	if film := fetch(t, deploy.base, got.Link, nil); film.status != http.StatusOK {
		t.Errorf("the film: %d %q", film.status, film.body)
	}
	deploy.finish(got.ID)

	got = answer{}
	deploy.decode(deploy.play(deploy.credential, wished), http.StatusCreated, &got)
	wantWishes(t, "after", got.SelectedSubtitleTrackID, got.SubtitleWishes, "",
		map[string]string{"language": "not-delivered", "languageTrackId": file})
	deploy.finish(got.ID)
}

// A move applies the wishes to the sound that then plays: the one the viewer
// switched to inside the stream, not the one Play started with.
func TestAStreamMoveAppliesTheSubtitleWishesToTheSoundPlaying(t *testing.T) {
	dir := t.TempDir()
	dual, full, forced := filepath.Join(dir, "dual.mkv"), filepath.Join(dir, "full.srt"), filepath.Join(dir, "signs.srt")
	writeText(t, dual, string(dualAudioHDRFixture(t, 24, true)))
	writeText(t, full, "1\n00:00:00,100 --> 00:00:01,500\nfull words\n")
	writeText(t, forced, "1\n00:00:00,100 --> 00:00:01,500\nsigns words\n")
	// English then French sound, full English subtitles and English forced signs.
	film := made(t, ".mkv", "-i", dual, "-i", full, "-i", forced, "-map", "0", "-map", "1", "-map", "2", "-c", "copy",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=eng",
		"-disposition:s:0", "0", "-disposition:s:1", "forced")
	// Portuguese subtitles are only in a file beside the film.
	beside := []byte("1\n00:00:00,100 --> 00:00:01,500\nbeside words\n")

	whenNeeded := map[string]any{"preferredSubtitleLanguage": "eng", "subtitleMode": "when-needed", "showSigns": true}
	inFrench := map[string]any{"preferredSubtitleLanguage": "eng", "subtitleMode": "when-needed", "preferredAudioLanguage": "fra"}
	notNeeded := map[string]string{"language": "not-needed", "signs": "shown"}
	needed := map[string]string{"language": "shown"}
	for _, tc := range []struct {
		name          string
		asked         map[string]any
		everyText     bool // the player takes a link for every text track
		start, moving int  // the sound Play starts with, and the one playing at the move
		live          bool // move to a stream made live, not to a prepared one
		shows         string
		wishes        map[string]string
	}{
		{name: "subtitles off", asked: map[string]any{"subtitlesOff": true, "preferredSubtitleLanguage": "eng",
			"subtitleMode": "when-needed", "showSigns": true}, moving: 1},
		{name: "the same sound", asked: whenNeeded, shows: "signs words", wishes: notNeeded},
		{name: "signs alone", asked: map[string]any{"showSigns": true}, shows: "signs words", wishes: map[string]string{"signs": "shown"}},
		{name: "a live stream", asked: whenNeeded, live: true, shows: "signs words", wishes: notNeeded},
		{name: "a sound switched to", asked: whenNeeded, moving: 1, shows: "full words", wishes: needed},
		{name: "every text track", asked: whenNeeded, everyText: true, moving: 1, shows: "full words", wishes: needed},
		{name: "a sound that needs none", asked: inFrench, start: 1, wishes: map[string]string{"language": "not-needed"}},
		{name: "a file beside the film", asked: map[string]any{"preferredSubtitleLanguage": "por"}, shows: "beside words", wishes: needed},
		{name: "a file beside the film, live", asked: map[string]any{"preferredSubtitleLanguage": "por"}, live: true,
			shows: "beside words", wishes: needed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deploy := started(t, map[string][]byte{"Signed Move (2024).mkv": film, "Signed Move (2024).pt.srt": beside}, withOptions(rigOptions{
				workerCores: 16, maxProcs: 16, segmentHold: time.Second, queueTimeout: 200 * time.Millisecond, recovery: 2 * time.Minute,
			}))
			pool := openRigPool(t, deploy)
			deploy.sql("UPDATE readings SET keyframes = NULL")
			titleID := deploy.filmID("Signed Move")
			version := deploy.onlyVersion(titleID)
			subtitles := map[string]string{}
			for _, track := range version.Tracks {
				if track.Kind == "subtitle" {
					subtitles[[]string{"full words", "signs words", "beside words"}[len(subtitles)]] = track.ID
				}
			}
			asked := map[string]any{"device": with(separateStreamMoveDevice(), "subtitles",
				map[string]any{"externalText": []string{"webvtt"}, "unselectedText": tc.everyText})}
			maps.Copy(asked, tc.asked)
			playing, audio := startSeparatePlayback(t, deploy, titleID, asked)
			segments := readStreamPlaylistSegments(t, deploy, playing, "v")
			fetchSegmentUntilOK(t, deploy, playing, "v", segments[0])
			deploy.sql(`UPDATE playbacks SET incident_used_ms = NULL, incident_at = NULL, incident_count = 0,
				healthy_since = NULL, healthy_from_ms = NULL WHERE id = $1::uuid`, playing.ID)
			plan := readStoredPlan(t, pool, playing.ID)
			if tc.moving != tc.start {
				if report := deploy.send(http.MethodPost, "/api/v1/playbacks/"+playing.ID+"/reports", deploy.credential, map[string]any{
					"positionMs": 4_000, "paused": false, "hlsRenditionId": audio[tc.moving].HLSRenditions[0].HLSRenditionID,
				}); report.status != http.StatusNoContent {
					t.Fatalf("audio switch report: %d %s", report.status, report.body)
				}
			}

			last := streamURL(playing, "v", segments[len(segments)-1])
			if tc.live {
				// No worker makes the stream's output version any more, so it moves to one they do.
				deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running')`)
				deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
					playing.ID, spec.OutputVersion+50)
				deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
					ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, plan.Streams["v"].Hash)
			} else {
				seedPreparedForAudioIndex(t, pool, deploy, titleID, version.ID, plan, audioIndexForTrack(plan, audio[tc.moving].TrackID))
				// A full worker starves the unmade last segment twice, which moves the stream.
				deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, state, worker, start_segment, next_segment, output_version, cost, memory, scratch, lease_expires_at, kind)
					SELECT 'blocker-spec', '{}'::jsonb, 'blocker', 'running', id, 0, 0, $1, 100, 0, 0, now() + interval '10 minutes', 'muxed'
					FROM transcode_nodes WHERE roles = 'worker' LIMIT 1`, spec.OutputVersion)
				wantRefused(t, "incident 1 waits", fetch(t, deploy.base, last, nil), http.StatusServiceUnavailable, "unavailable", "retry")
				deploy.sql(`UPDATE playbacks SET incident_at = clock_timestamp() - interval '25 seconds' WHERE id = $1::uuid`, playing.ID)
			}
			wantRefused(t, "the stream moves", fetch(t, deploy.base, last, nil), http.StatusConflict, "stream-moved", "reload-playlist")

			var read wishedDelivery
			deploy.decode(deploy.send(http.MethodGet, "/api/v1/playbacks/"+playing.ID+"/delivery", deploy.credential, nil), http.StatusOK, &read)
			got := ""
			if read.SelectedSubtitleTrackID != nil {
				got = *read.SelectedSubtitleTrackID
			}
			wantWishes(t, "after the move", got, read.SubtitleWishes, subtitles[tc.shows], tc.wishes)

			// The selected subtitle's one link serves what the move now shows.
			deploy.sql(`DELETE FROM transcode_jobs WHERE spec_hash = 'blocker-spec'`)
			link := strings.TrimSuffix(playing.Link, "main.m3u8") + "subtitles/selected.vtt"
			served := fetch(t, deploy.base, link, nil)
			for deadline := time.Now().Add(hangBound); served.status == http.StatusServiceUnavailable && time.Now().Before(deadline); {
				served = fetch(t, deploy.base, link, nil)
			}
			if tc.shows == "" {
				if served.status != http.StatusNotFound {
					t.Errorf("no subtitle: selected.vtt answers %d %s", served.status, served.body)
				}
			} else if served.status != http.StatusOK || !strings.Contains(string(served.body), tc.shows) {
				t.Errorf("selected.vtt answers %d %q, want %q", served.status, served.body, tc.shows)
			}
		})
	}
}

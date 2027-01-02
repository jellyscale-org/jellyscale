//go:build integration

package playback_test

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/spec"
)

// spoken is an H.264 film of seconds, height pixels tall, a keyframe every 2 s,
// with one stereo AAC track for each language: the first is the default, and a
// language written "fra+comment" is that track marked so.
func spoken(t *testing.T, extension, color string, height, seconds int, languages ...string) []byte {
	t.Helper()
	args := []string{"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=%dx%d:rate=24:duration=%d", color, height*16/9&^1, height, seconds)}
	maps := []string{"-map", "0"}
	var tags []string
	for i, language := range languages {
		args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=%d", 440+220*i, seconds))
		maps = append(maps, "-map", fmt.Sprint(i+1))
		disposition := "0"
		if i == 0 {
			disposition = "default"
		}
		if name, mark, marked := strings.Cut(language, "+"); marked {
			language, disposition = name, mark
		}
		tags = append(tags, fmt.Sprintf("-metadata:s:a:%d", i), "language="+language, fmt.Sprintf("-disposition:a:%d", i), disposition)
	}
	args = append(append(args, maps...), "-ac", "2", "-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
		"-keyint_min", "48", "-sc_threshold", "0", "-c:a", "aac")
	return made(t, extension, append(args, tags...)...)
}

// heard is what a Play answer says of the version and the sound it sends.
type heard struct {
	origPlayResp
	VersionID string `json:"versionId"`
}

func (deploy *rig) hears(request map[string]any) heard {
	deploy.t.Helper()
	var got heard
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	if ended := deploy.end(deploy.credential, got.ID); ended.status != http.StatusNoContent {
		deploy.t.Fatalf("end playback: %d %s", ended.status, ended.body)
	}
	return got
}

// sound is the id of the version's audio track of the language.
func (deploy *rig) sound(titleID, versionID, language string) string {
	deploy.t.Helper()
	for _, each := range deploy.versions(titleID) {
		if each.ID != versionID {
			continue
		}
		for _, track := range each.Tracks {
			if track.Kind == "audio" && track.Language == language {
				return track.ID
			}
		}
	}
	deploy.t.Fatalf("version %s has no %s sound", versionID, language)
	return ""
}

func wish(titleID, language string, extra map[string]any) map[string]any {
	request := map[string]any{"titleId": titleID, "device": mp4Browser()}
	if language != "" {
		request["preferredAudioLanguage"] = language
	}
	maps.Copy(request, extra)
	return request
}

// wantHeard checks how the sound was sent: as the file, or with the picture
// copied into an HLS stream, naming track or nothing.
func wantHeard(t *testing.T, what string, got heard, delivery, track string) {
	t.Helper()
	if got.Delivery != delivery || got.SelectedAudioTrackID != track {
		t.Errorf("%s: delivery %q selected %q, want %q %q", what, got.Delivery, got.SelectedAudioTrackID, delivery, track)
	}
	if got.Delivery != "hls" {
		return
	}
	if got.How.Picture.Sent != "as-it-is" {
		t.Errorf("%s: picture sent %q, want as-it-is", what, got.How.Picture.Sent)
	}
	// The chosen track is sent, in the picture's stream or in one of its own.
	if track != "" && !slices.ContainsFunc(got.Audio, func(each struct {
		TrackID   string `json:"trackId"`
		Delivery  string `json:"delivery"`
		FileOrder *int   `json:"fileOrder"`
	}) bool {
		return each.TrackID == track && (each.Delivery == "in-stream" || each.Delivery == "separate-stream")
	}) {
		t.Errorf("%s: audio %+v, want %s sent", what, got.Audio, track)
	}
}

// A browser hears the preferred language wherever the film has it, the picture
// copied into an HLS stream when that track is not the file's default. The
// wish never re-encodes, never picks commentary and never beats an exact pick.
func TestPlayCopiesThePictureToSendThePreferredSound(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Lingua Tide (2004).mp4":                         spoken(t, ".mp4", "navy", 180, 4, "eng", "fra", "deu+comment"),
		"Multi Tide (2004)/Multi Tide (2004) - 720p.mp4": spoken(t, ".mp4", "green", 720, 2, "eng"),
		"Multi Tide (2004)/Multi Tide (2004) - 480p.mp4": spoken(t, ".mp4", "blue", 480, 2, "eng", "fra"),
		"Voix Tide (2004)/Voix Tide (2004) - 720p.mp4":   spoken(t, ".mp4", "teal", 720, 2, "eng"),
		"Voix Tide (2004)/Voix Tide (2004) - 480p.mp4":   spoken(t, ".mp4", "maroon", 480, 2, "fra"),
	})
	title := deploy.filmID("Lingua Tide")
	version := deploy.onlyVersion(title).ID
	eng, fra := deploy.sound(title, version, "eng"), deploy.sound(title, version, "fra")

	wantHeard(t, "another language", deploy.hears(wish(title, "fra", nil)), "hls", fra)
	wantHeard(t, "the default's language", deploy.hears(wish(title, "eng", nil)), "file", eng)
	wantHeard(t, "no wish", deploy.hears(wish(title, "", nil)), "file", "")
	wantHeard(t, "a language the film lacks", deploy.hears(wish(title, "ita", nil)), "file", "")
	wantHeard(t, "a language only commentary has", deploy.hears(wish(title, "deu", nil)), "file", "")
	wantHeard(t, "an exact pick of the default", deploy.hears(wish(title, "fra", map[string]any{"audioTrackId": eng})), "file", eng)
	wantHeard(t, "under a data limit", deploy.hears(wish(title, "fra", map[string]any{"maxBitrate": 20_000_000})), "hls", fra)
	// The rendition asked for by name is still the film's own picture.
	wantHeard(t, "the original rendition", deploy.hears(wish(title, "fra", map[string]any{
		"versionId": version, "renditionId": "original"})), "hls", fra)

	multi := deploy.filmID("Multi Tide")
	larger, smaller := deploy.versionOfHeight(multi, 720), deploy.versionOfHeight(multi, 480)
	got := deploy.hears(wish(multi, "fra", nil))
	wantHeard(t, "the version that has the language", got, "hls", deploy.sound(multi, smaller, "fra"))
	if got.VersionID != smaller {
		t.Errorf("the version that has the language: played %s, want %s", got.VersionID, smaller)
	}
	for what, request := range map[string]map[string]any{
		"no wish":                       wish(multi, "", nil),
		"a wish no version meets":       wish(multi, "ita", nil),
		"a wish the best version meets": wish(multi, "eng", nil),
		"a subtitle wish":               wish(multi, "", map[string]any{"preferredSubtitleLanguage": "fra"}),
		"a version asked for":           wish(multi, "fra", map[string]any{"versionId": larger}),
	} {
		if got := deploy.hears(request); got.VersionID != larger || got.Delivery != "file" {
			t.Errorf("%s: played %s as %s, want %s as file", what, got.VersionID, got.Delivery, larger)
		}
	}

	voix := deploy.filmID("Voix Tide")
	dubbed := deploy.versionOfHeight(voix, 480)
	for name, device := range map[string]map[string]any{"browser": mp4Browser(), "player that chooses sound": phone()} {
		got := deploy.hears(wish(voix, "fra", map[string]any{"device": device}))
		wantHeard(t, name+": a smaller version whose default has the language", got, "file", deploy.sound(voix, dubbed, "fra"))
		if got.VersionID != dubbed {
			t.Errorf("%s: played %s, want the French version %s", name, got.VersionID, dubbed)
		}
	}

	// A film whose picture can't be copied keeps its file, limit or not.
	deploy.sql(`INSERT INTO copy_failures (copy_id, token, failure, attempts, failed_at)
		SELECT id, checked_token, 'failed', 10, now() FROM media_sources WHERE reading_id = $1::uuid`, version)
	wantHeard(t, "no copy can be made", deploy.hears(wish(title, "fra", nil)), "file", "")
	wantHeard(t, "no copy can be made under a data limit",
		deploy.hears(wish(title, "fra", map[string]any{"maxBitrate": 20_000_000})), "file", "")
}

// Where no worker can take the copy, Play answers as it would without the wish
// and refuses nothing.
func TestPlayKeepsItsAnswerWhenNoWorkerCanSendThePreferredSound(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Lingua Tide (2004).mp4":                         spoken(t, ".mp4", "navy", 180, 4, "eng", "fra"),
		"Dialect Tide (2004).mkv":                        spoken(t, ".mkv", "teal", 180, 4, "por", "pt-BR"),
		"Multi Tide (2004)/Multi Tide (2004) - 720p.mp4": spoken(t, ".mp4", "green", 720, 2, "eng"),
		"Multi Tide (2004)/Multi Tide (2004) - 480p.mp4": spoken(t, ".mp4", "blue", 480, 2, "eng", "fra"),
	}, withOptions(rigOptions{workerCores: 0.01}))
	title := deploy.filmID("Lingua Tide")
	wantHeard(t, "busy", deploy.hears(wish(title, "fra", nil)), "file", "")
	wantHeard(t, "busy under a data limit", deploy.hears(wish(title, "fra", map[string]any{"maxBitrate": 20_000_000})), "file", "")

	// The default shares the base language, so it meets the wish the copy couldn't.
	dialect := deploy.filmID("Dialect Tide")
	version := deploy.onlyVersion(dialect).ID
	deploy.sound(dialect, version, "por-BR")
	mkv := with(mp4Browser(), "file", map[string]any{"containers": []string{"mp4", "mkv"}, "choosesAudio": false,
		"subtitlesByContainer": map[string][]string{}})
	wantHeard(t, "busy, the default in the base language",
		deploy.hears(wish(dialect, "por-BR", map[string]any{"device": mkv})), "file", deploy.sound(dialect, version, "por"))

	multi := deploy.filmID("Multi Tide")
	larger, smaller := deploy.versionOfHeight(multi, 720), deploy.versionOfHeight(multi, 480)
	if got := deploy.hears(wish(multi, "fra", nil)); got.VersionID != larger || got.Delivery != "file" {
		t.Errorf("busy: played %s as %s, want the version played without the wish, %s", got.VersionID, got.Delivery, larger)
	}
	got := deploy.hears(wish(multi, "fra", map[string]any{"versionId": smaller}))
	if got.VersionID != smaller || got.Delivery != "file" || got.SelectedAudioTrackID != "" {
		t.Errorf("busy, a version asked for: played %s as %s naming %q, want %s as file naming none",
			got.VersionID, got.Delivery, got.SelectedAudioTrackID, smaller)
	}
}

// Under a data limit a wish that matches a track which can't be sent keeps the
// file's default sound, not the film's marked original.
func TestPlayKeepsTheDefaultSoundUnderADataLimitWhenThePreferredSoundCannotBeSent(t *testing.T) {
	// The device takes only Opus, so the French AAC converted to AAC would not play.
	film := made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=660:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=4",
		"-map", "0", "-map", "1", "-map", "2", "-map", "3", "-ac", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-c:a:0", "libopus", "-c:a:1", "libopus", "-c:a:2", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=jpn", "-metadata:s:a:2", "language=fra",
		"-disposition:a:0", "default", "-disposition:a:1", "original", "-disposition:a:2", "0")
	deploy := started(t, map[string][]byte{"Opus Tide (2004).mkv": film})
	title := deploy.filmID("Opus Tide")
	version := deploy.onlyVersion(title).ID
	device := with(with(mp4Browser(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false,
		"subtitlesByContainer": map[string][]string{}}), "audio", []map[string]any{{"codec": "opus", "maxChannels": 2}})

	got := deploy.hears(wish(title, "fra", map[string]any{"device": device, "maxBitrate": 20_000_000}))
	eng := deploy.sound(title, version, "eng")
	wantHeard(t, "the preferred sound cannot be sent", got, "hls", "")
	var sent []string
	for _, each := range got.Audio {
		if each.Delivery == "in-stream" {
			sent = append(sent, each.TrackID)
		}
	}
	if !slices.Equal(sent, []string{eng}) {
		t.Errorf("sound in the stream %v, want the default %s", sent, eng)
	}
}

// The wish is stored with the playback: a move to another stream, here a
// re-encode of the picture, sends the preferred sound still.
func TestThePreferredSoundHoldsAfterAStreamMove(t *testing.T) {
	deploy := started(t, map[string][]byte{"Lingua Tide (2004).mp4": spoken(t, ".mp4", "navy", 180, 20, "eng", "fra")})
	pool := openRigPool(t, deploy)
	playing := deploy.playedConverted(map[string]any{
		"titleId": deploy.filmID("Lingua Tide"), "preferredAudioLanguage": "fra",
		"device": with(mp4Browser(), "hls", map[string]any{"streamMove": true}),
	})
	names := deploy.segmentNames(playing)
	plan := readStoredPlan(t, pool, playing.ID)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', to_jsonb($2::int)) WHERE id = $1::uuid`,
		playing.ID, spec.OutputVersion+50)
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
		ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, plan.Streams["v"].Hash)

	wantRefused(t, "the stream moves", fetch(t, deploy.base, playing.in(names[len(names)-1]), nil),
		http.StatusConflict, "stream-moved", "reload-playlist")
	moved := readStoredPlan(t, pool, playing.ID)
	// The film's streams are its picture, then its English and French sound.
	if got := moved.Streams["p1"].Spec.AudioIndex; got != 2 {
		t.Errorf("the moved stream sends audio stream %d, want the French one, 2", got)
	}
}

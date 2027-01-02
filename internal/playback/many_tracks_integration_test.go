//go:build integration

package playback_test

import (
	"net/http"
	"path/filepath"
	"testing"
)

// dubbed is a film with 110 tracks: 70 of sound, all but the first and the last
// starting 2 s after the picture, and 39 of subtitles. The last sound track has
// its own tone.
func dubbed(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	tone := func(name, frequency string) string {
		path := filepath.Join(dir, name)
		writeText(t, path, string(made(t, ".mka", "-f", "lavfi", "-i", "sine=frequency="+frequency+":sample_rate=48000:duration=4",
			"-c:a", "eac3", "-b:a", "64k")))
		return path
	}
	low, high := tone("low.mka", "440"), tone("high.mka", "880")
	words := filepath.Join(dir, "words.srt")
	writeText(t, words, "1\n00:00:01,000 --> 00:00:02,000\nWords\n")
	args := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=6",
		"-i", low, "-itsoffset", "2", "-i", low, "-i", high, "-i", words, "-map", "0:v", "-map", "1:a"}
	for range 68 {
		args = append(args, "-map", "2:a")
	}
	args = append(args, "-map", "3:a")
	for range 39 {
		args = append(args, "-map", "4:s")
	}
	return made(t, ".mkv", append(args, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-g", "48", "-c:a", "copy", "-c:s", "srt")...)
}

// A film is read and played however many tracks it carries.
func TestAFilmWith110TracksIsReadWithThemAllAndPlays(t *testing.T) {
	deploy := started(t, map[string][]byte{"Dubbed (2001).mkv": dubbed(t)})
	titleID := deploy.filmID("Dubbed")
	film := deploy.onlyVersion(titleID)
	kinds := map[string]int{}
	var last string
	for _, track := range film.Tracks {
		kinds[track.Kind]++
		if track.Kind == "audio" {
			last = track.ID
		}
	}
	if film.State != "ready" || film.LengthMs < 6_000 || kinds["audio"] != 70 || kinds["subtitle"] != 39 {
		t.Fatalf("the version is %s, %d ms long with %v; want ready, 6 s, 70 audio and 39 subtitle tracks", film.State, film.LengthMs, kinds)
	}

	var got converted
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "audioTrackId": last, "device": mp4Browser()}),
		http.StatusCreated, &got)
	// The other tones have 440 cycles a second; the last track has 880.
	if crossings := soundCrossings(t, deploy.whole(got)); crossings < 700 {
		t.Errorf("the picked track did not play: %d positive crossings in one second", crossings)
	}
}

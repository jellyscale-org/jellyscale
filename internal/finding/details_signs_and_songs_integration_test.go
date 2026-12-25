//go:build integration

package finding_test

import (
	"os"
	"path/filepath"
	"testing"
)

func signsAndSongsFilm(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	srt := filepath.Join(dir, "cue.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,100 --> 00:00:01,500\nhello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-i", srt, "-i", srt, "-i", srt, "-i", srt, "-i", srt, "-i", srt,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3", "-map", "4", "-map", "5", "-map", "6", "-map", "7",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:0", "title=Signs & Songs", "-disposition:a:0", "default",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "title=Signs & Songs", "-disposition:s:0", "0",
		"-metadata:s:s:1", "language=eng", "-metadata:s:s:1", "title=Signs only", "-disposition:s:1", "0",
		"-metadata:s:s:2", "language=eng", "-metadata:s:s:2", "title=Forced / Signs", "-disposition:s:2", "0",
		"-metadata:s:s:3", "language=eng", "-metadata:s:s:3", "title=English", "-disposition:s:3", "0",
		"-metadata:s:s:4", "language=eng", "-metadata:s:s:4", "title=Dialogue & Signs", "-disposition:s:4", "0",
		"-metadata:s:s:5", "language=eng", "-metadata:s:s:5", "title=English (Non-Forced)", "-disposition:s:5", "0")
}

// getTitle emits signsAndSongs: true only on signs-and-songs subtitle tracks,
// omitting it on plain subtitles, compound/negated full-dialogue subtitles, and
// audio tracks even when titled Signs & Songs.
func TestGetTitleEmitsSignsAndSongsOnlyOnMatchingSubtitles(t *testing.T) {
	deploy := started(t)
	deploy.putContent("Signs Film (2024).mkv", signsAndSongsFilm(t))
	deploy.scan()
	deploy.awaitReading()

	versions := objects(t, deploy.details(deploy.titleID("films", "Signs Film", "")), "versions")
	if len(versions) != 1 {
		t.Fatalf("got %d versions, want 1", len(versions))
	}
	want := map[string]bool{
		"audio:Signs & Songs":           false,
		"subtitle:Signs & Songs":        true,
		"subtitle:Signs only":           true,
		"subtitle:Forced / Signs":       true,
		"subtitle:English":              false,
		"subtitle:Dialogue & Signs":     false,
		"subtitle:English (Non-Forced)": false,
	}
	seen := map[string]bool{}
	for _, track := range objects(t, versions[0], "tracks") {
		key, _ := track["kind"].(string)
		title, _ := track["title"].(string)
		key += ":" + title
		wantVal, ok := want[key]
		if !ok {
			t.Errorf("unexpected track %s", key)
			continue
		}
		seen[key] = true
		val, present := track["signsAndSongs"]
		if wantVal {
			if !present || val != true {
				t.Errorf("%s: signsAndSongs = %v (present=%v), want true", key, val, present)
			}
		} else if present {
			t.Errorf("%s: signsAndSongs = %v, want absent", key, val)
		}
	}
	if len(seen) != len(want) {
		t.Errorf("saw %d tracks (%v), want %d", len(seen), seen, len(want))
	}
}

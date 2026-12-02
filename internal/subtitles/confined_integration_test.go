//go:build integration

package subtitles

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"jellyscale/internal/testenv"
)

// A subtitle file is whatever somebody put beside a film. One that is really a
// manifest or a list of other files must not put another file's text on screen.
func TestADisguisedSubtitleFileOpensNoOtherFile(t *testing.T) {
	testenv.FFmpeg(t)
	canary := filepath.Join(t.TempDir(), "canary.mp4")
	if err := os.WriteFile(canary, []byte("1\n00:00:00,000 --> 00:00:01,000\nsynthetic canary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	watch, err := syscall.InotifyInit1(syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(watch) })
	if _, err := syscall.InotifyAddWatch(watch, canary, syscall.IN_OPEN); err != nil {
		t.Fatal(err)
	}
	opened := func() bool {
		events := make([]byte, 4096)
		read, err := syscall.Read(watch, events)
		return err == nil && read > 0
	}
	disguised := map[string]string{
		"manifest": `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT2S" profiles="urn:mpeg:dash:profile:isoff-main:2011"><Period><AdaptationSet mimeType="text/vtt"><Representation id="1" bandwidth="1"><BaseURL>file://` + canary + `</BaseURL></Representation></AdaptationSet></Period></MPD>`,
		"list":     "ffconcat version 1.0\nfile 'file://" + canary + "'\n",
		"playlist": "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nfile://" + canary + "\n#EXT-X-ENDLIST\n",
	}
	// Control: unconfined ffmpeg follows the disguised manifest to the canary,
	// so the confinement below is what stops it.
	control := filepath.Join(t.TempDir(), "control.srt")
	if err := os.WriteFile(control, []byte(disguised["manifest"]), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = exec.Command("ffmpeg", "-nostdin", "-v", "error", "-protocol_whitelist", "file,crypto,data", "-i", control, "-f", "null", "-").Run()
	if !opened() {
		t.Fatal("unconfined ffmpeg did not open the canary from the manifest, so the check proves nothing")
	}
	for kind, body := range disguised {
		track, err := ExtractFile(context.Background(), bytes.NewReader([]byte(body)), ".srt", "en")
		if !errors.Is(err, ErrBadFile) {
			t.Errorf("a %s: %v with %q, want a bad file", kind, err, track.SRT)
		}
	}
	if opened() {
		t.Error("converting a disguised subtitle file opened another file")
	}
}

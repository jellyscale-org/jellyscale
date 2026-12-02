//go:build integration

package transcode

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A picture subtitle file is whatever somebody put beside a film. An index that
// is really a manifest must not have another file opened on its way to a burn.
func TestADisguisedImageSubtitleFileBesideAFilmOpensNoOtherFile(t *testing.T) {
	canary := filepath.Join(t.TempDir(), "canary.mp4")
	if err := os.WriteFile(canary, []byte("synthetic canary"), 0o644); err != nil {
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
	manifest := `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT2S" profiles="urn:mpeg:dash:profile:isoff-main:2011"><!--
id: en, index: 0
--><Period><AdaptationSet mimeType="video/mp4"><Representation id="1" bandwidth="1"><BaseURL>file://` + canary +
		`</BaseURL></Representation></AdaptationSet></Period></MPD>`
	r := newRig(t, nil)
	r.useBesideImage(t, vobEntry, map[string][]byte{"damaged.idx": []byte(manifest), "damaged.sub": randomBytes(4096)})
	jobs := r.jobs(t)
	r.workers(t, 1, 1, 1, r.ownStore(t))
	if failed, _ := r.burn(t, jobs, 0); failed == nil {
		t.Error("a disguised index was drawn into the picture")
	}
	events := make([]byte, 4096)
	if read, err := syscall.Read(watch, events); err == nil && read > 0 {
		t.Error("burning a disguised index opened another file")
	}
}

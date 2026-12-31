//go:build integration

package playback_test

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Making a stream from a film reads only that film: a file that turns out to be
// a manifest naming an address, under a film's name and version, fails as the
// file's own failure and nothing is fetched from the address.
func TestMakingAStreamReachesNoAddressAFilmNames(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var reached atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			reached.Add(1)
			conn.Close()
		}
	}()
	t.Cleanup(func() { listener.Close() })

	const key = "Loud Tide (2004).mkv"
	deploy := started(t, map[string][]byte{key: surround(t, ".mkv", "maroon", 6)})
	titleID := deploy.filmID("Loud Tide")
	request := map[string]any{"titleId": titleID, "device": mp4Browser()}
	playing := deploy.playedConverted(request)

	// The same size and time, so the store takes it for the version that was read.
	film := filepath.Join(deploy.films, key)
	info, err := os.Stat(film)
	if err != nil {
		t.Fatal(err)
	}
	// A DASH manifest is told by its content, whatever the file is called.
	manifest := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT10S" minBufferTime="PT1S" profiles="urn:mpeg:dash:profile:isoff-on-demand:2011">
<Period><AdaptationSet mimeType="video/mp4"><Representation id="1" bandwidth="1000"><BaseURL>http://%s/a.mp4</BaseURL></Representation></AdaptationSet></Period></MPD>
`, listener.Addr())
	crafted := manifest + strings.Repeat(" ", int(info.Size())-len(manifest))
	if err := os.WriteFile(film, []byte(crafted), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(film, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	// A failed job moves the playback to another stream, which is the film's second try.
	got := deploy.segment(playing, "p/init.mp4")
	wantRefused(t, "a segment of the manifest", got, http.StatusConflict, "stream-moved", "reload-playlist")
	wantRefused(t, "a segment of the stream it moved to", deploy.segment(playing, "p1/init.mp4"), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
	wantRefused(t, "Play after two attempts", deploy.play(deploy.credential, request), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	if got := reached.Load(); got != 0 {
		t.Errorf("the address the file names was reached %d times", got)
	}
}

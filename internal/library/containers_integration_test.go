//go:build integration

package library

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"jellyscale/internal/testenv"
)

// webmDocTypeOn gives a Matroska file the DocType of WebM, keeping its length:
// "matroska" becomes "webm" and an EBML Void of four bytes.
func webmDocTypeOn(t *testing.T, body []byte) []byte {
	t.Helper()
	matroska := []byte{0x42, 0x82, 0x88, 'm', 'a', 't', 'r', 'o', 's', 'k', 'a'}
	at := bytes.Index(body[:64], matroska)
	if at < 0 {
		t.Fatal("the fixture's EBML header names no Matroska DocType")
	}
	patched := bytes.Clone(body)
	copy(patched[at:], []byte{0x42, 0x82, 0x84, 'w', 'e', 'b', 'm', 0xEC, 0x82, 0, 0})
	return patched
}

// withoutFtyp makes an ISO file an old QuickTime file with no ftyp box, keeping
// every offset: the box becomes a free one.
func withoutFtyp(t *testing.T, body []byte) []byte {
	t.Helper()
	if string(body[4:8]) != "ftyp" {
		t.Fatal("the fixture does not begin with an ftyp box")
	}
	patched := bytes.Clone(body)
	copy(patched[4:], "free")
	return patched
}

// A film is recorded as what it is, whatever its name: WebM only when its
// DocType and every track are WebM's, QuickTime by its brand or its lack of one.
// Each keeps what is read for seeking, its length, and the kind its
// fingerprint names, which is part of every version's identity.
func TestAFilmIsRecordedAsWhatItIsWhateverItsName(t *testing.T) {
	testenv.FFmpeg(t)
	picture := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=2", "-f", "lavfi", "-i", "sine=duration=2"}
	av1Opus := append(append([]string{}, picture...), "-c:v", "libsvtav1", "-preset", "10", "-c:a", "libopus")
	h264AAC := append(append([]string{}, picture...), "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	webm := describedFilm(t, ".webm", av1Opus...)
	mov := describedFilm(t, ".mov", h264AAC...)
	lateWebm := describedFilm(t, ".webm", append(append([]string{}, av1Opus...), "-output_ts_offset", "2")...)

	for _, film := range []struct {
		name            string
		body            []byte
		container, kind string
	}{
		{"film.webm", webm, "webm", "mkv"},
		{"webm named.mkv", webm, "webm", "mkv"},
		{"film.mkv", describedFilm(t, ".mkv", av1Opus...), "mkv", "mkv"},
		{"h264 said to be webm.webm", webmDocTypeOn(t, describedFilm(t, ".mkv", h264AAC...)), "mkv", "mkv"},
		{"film.mp4", describedFilm(t, ".mp4", h264AAC...), "mp4", "mp4"},
		{"film.mov", mov, "mov", "mp4"},
		{"mov named.mp4", mov, "mov", "mp4"},
		{"no ftyp.mov", withoutFtyp(t, mov), "mov", "mp4"},
	} {
		films, object := onDiskFilm(t, film.name[strings.LastIndex(film.name, "."):], film.body)
		probe, err := ReadFilm(context.Background(), films, object, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("%s: %v", film.name, err)
		}
		if probe.Container != film.container {
			t.Errorf("%s is recorded as %q, want %q", film.name, probe.Container, film.container)
		}
		// The 2 s clip's last frame ends at 2 s.
		if len(probe.Keyframes) == 0 || probe.VideoEnd < 19_000_000 || probe.VideoEnd > 21_000_000 {
			t.Errorf("%s: keyframes %v, the video ends at %d; want an index and an end of about 20000000", film.name, probe.Keyframes, probe.VideoEnd)
		}
		if probe.LengthMs == nil || *probe.LengthMs < 1_900 || *probe.LengthMs > 2_100 {
			t.Errorf("%s: the length is %v ms, want about 2000", film.name, probe.LengthMs)
		}
		if fingerprint := fingerprintOfFilm(t, film.name[strings.LastIndex(film.name, "."):], film.body); !strings.HasPrefix(fingerprint, fingerprintVersion+":"+film.kind+":") {
			t.Errorf("%s has the fingerprint %q, want one of the kind %s", film.name, fingerprint, film.kind)
		}
	}

	// A WebM whose clock starts late is as long as its picture and sound, as a
	// Matroska file is, not as long as where it ends.
	films, object := onDiskFilm(t, ".webm", lateWebm)
	probe, err := ReadFilm(context.Background(), films, object, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if probe.LengthMs == nil {
		t.Fatal("a WebM starting at 2 s has no length")
	}
	if probe.Container != "webm" || *probe.LengthMs < 1_900 || *probe.LengthMs > 2_100 {
		t.Errorf("a WebM starting at 2 s is a %q of %d ms, want a webm of about 2000", probe.Container, *probe.LengthMs)
	}
}

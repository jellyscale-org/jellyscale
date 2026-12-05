//go:build integration

package library_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func readStored(t *testing.T, folder, name string) (library.Probe, error) {
	t.Helper()
	films := store.NewPosix(folder)
	body, object, err := films.Open(context.Background(), name, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 1))
	body.Close()
	return library.ReadFilm(context.Background(), films, object, slog.New(slog.DiscardHandler))
}

func ffmpegFile(t *testing.T, path string, args ...string) {
	t.Helper()
	full := append([]string{"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2"}, args...)
	if out, err := testenv.Command(t, "ffmpeg", append(full, path)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
}

// The formats a reading is confined to must hold every kind of video the scan lists.
func TestEveryVideoTypeIsStillReadWhenConfined(t *testing.T) {
	testenv.FFmpeg(t)
	h264 := []string{"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"}
	mpeg := []string{"-c:v", "mpeg2video", "-c:a", "mp2"}
	kinds := map[string][]string{
		".mkv": h264, ".mp4": h264, ".m4v": append([]string{"-f", "mp4"}, h264...), ".mov": h264,
		".avi": {"-c:v", "mpeg4", "-c:a", "mp2"}, ".wmv": {"-c:v", "wmv2", "-c:a", "wmav2"},
		".webm": {"-c:v", "libvpx", "-c:a", "libvorbis"}, ".mpg": mpeg, ".mpeg": mpeg,
		".vob": append([]string{"-f", "vob"}, mpeg...), ".ts": h264, ".m2ts": append([]string{"-f", "mpegts"}, h264...),
	}
	folder := t.TempDir()
	for extension, codecs := range kinds {
		name := "film" + extension
		ffmpegFile(t, filepath.Join(folder, name), codecs...)
		probe, err := readStored(t, folder, name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if reading := probe.Reading(); reading.Picture.Codec == "" || len(reading.Tracks) != 1 {
			t.Errorf("%s: picture %q with %d tracks, want a picture and one sound track", name, reading.Picture.Codec, len(reading.Tracks))
		}
	}
}

func box(kind string, body ...[]byte) []byte {
	joined := bytes.Join(body, nil)
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(joined))), kind...), joined...)
}

// macAlias is the one kind of external data reference ffmpeg follows: a data
// reference box naming target as an absolute path.
func macAlias(target string) []byte {
	record := make([]byte, 4+10+1+27+12+1+63+16+4+16)
	binary.BigEndian.PutUint16(record[4+10+1+27+12+1+63+16:], 0xffff) // No relative path.
	path := append([]byte(target), 0)
	if len(path)%2 != 0 {
		path = append(path, 0)
	}
	for _, field := range [][]byte{{0, 2}, binary.BigEndian.AppendUint16(nil, uint16(len(path))), path, {0xff, 0xff, 0, 0}} {
		record = append(record, field...)
	}
	return box("dref", []byte{0, 0, 0, 0, 0, 0, 0, 1}, box("alis", record))
}

// withDataReference replaces the first data reference box under data, growing
// every box around it. moov is last in what ffmpeg writes, so no offset moves.
func withDataReference(data, replacement []byte) ([]byte, bool) {
	var rebuilt []byte
	replaced := false
	for len(data) >= 8 {
		size := int(binary.BigEndian.Uint32(data))
		if size < 8 || size > len(data) {
			break
		}
		kind, whole := string(data[4:8]), data[:size]
		data = data[size:]
		switch {
		case replaced:
		case kind == "dref":
			whole, replaced = replacement, true
		case kind == "moov" || kind == "trak" || kind == "mdia" || kind == "minf" || kind == "dinf":
			if inner, found := withDataReference(whole[8:], replacement); found {
				whole, replaced = box(kind, inner), true
			}
		}
		rebuilt = append(rebuilt, whole...)
	}
	return append(rebuilt, data...), replaced
}

func watchOpens(t *testing.T, path string) (opened func() bool) {
	t.Helper()
	watch, err := syscall.InotifyInit1(syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(watch) })
	if _, err := syscall.InotifyAddWatch(watch, path, syscall.IN_OPEN); err != nil {
		t.Fatal(err)
	}
	return func() bool {
		events := make([]byte, 4096)
		read, err := syscall.Read(watch, events)
		return err == nil && read > 0
	}
}

// A movie may say its samples lie in another file. Reading must not go there.
func TestAnExternalDataReferenceOpensNoOtherFile(t *testing.T) {
	testenv.FFmpeg(t)
	folder, elsewhere := t.TempDir(), t.TempDir()
	canary := filepath.Join(elsewhere, "canary.mov")
	ffmpegFile(t, canary, "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	for _, extension := range []string{".mov", ".mp4"} {
		name := "referring" + extension
		ffmpegFile(t, filepath.Join(folder, name), "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
		plain, err := os.ReadFile(filepath.Join(folder, name))
		if err != nil {
			t.Fatal(err)
		}
		referring, found := withDataReference(plain, macAlias(canary))
		if !found {
			t.Fatal("the film has no data reference to replace")
		}
		if err := os.WriteFile(filepath.Join(folder, name), referring, 0o644); err != nil {
			t.Fatal(err)
		}
		opened := watchOpens(t, canary)
		// The control: a probe asked to follow such references does open it, so the
		// film's reference is one ffmpeg understands.
		_ = testenv.Command(t, "ffprobe", "-v", "error", "-enable_drefs", "1", "-use_absolute_path", "1",
			"-show_streams", filepath.Join(folder, name)).Run()
		if !opened() {
			t.Fatalf("%s: ffprobe does not follow this reference, so the check proves nothing", name)
		}
		if _, err := readStored(t, folder, name); err != nil && !errors.Is(err, library.ErrInvalidData) {
			t.Errorf("%s: reading it failed for another reason than rejecting the reference: %v", name, err)
		}
		if opened() {
			t.Errorf("%s: reading it opened the file it refers to", name)
		}
	}
}

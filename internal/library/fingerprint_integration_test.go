//go:build integration

package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func describedFilm(t *testing.T, extension string, args ...string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "described"+extension)
	full := append(append([]string{"-nostdin", "-v", "error", "-y"}, args...), out)
	if output, err := exec.Command("ffmpeg", full...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, output)
	}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func writtenFile(t *testing.T, name string, body []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// onDiskFilm stores body and returns what a reader is given of it.
func onDiskFilm(t *testing.T, extension string, body []byte) (store.Store, store.Object) {
	t.Helper()
	path := writtenFile(t, "film"+extension, body)
	films := store.NewPosix(filepath.Dir(path))
	object, err := films.Stat(context.Background(), "film"+extension)
	if err != nil {
		t.Fatal(err)
	}
	return films, object
}

func fingerprintOfFilm(t *testing.T, extension string, body []byte) string {
	t.Helper()
	films, object := onDiskFilm(t, extension, body)
	fingerprint, err := Open(films, object).Fingerprint(context.Background())
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	return fingerprint
}

// patched is body with the first old after from replaced by replacement, which
// keeps the size.
func patched(t *testing.T, body []byte, old, replacement string) []byte {
	t.Helper()
	at := bytes.Index(body, []byte(old))
	if at < 0 || len(old) != len(replacement) {
		t.Fatalf("the fixture has no %q to replace with %q", old, replacement)
	}
	edited := bytes.Clone(body)
	copy(edited[at:], replacement)
	return edited
}

const twoChapters = ";FFMETADATA1\ntitle=Filmtitle\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=1000\ntitle=Opening\n" +
	"[CHAPTER]\nTIMEBASE=1/1000\nSTART=1000\nEND=2000\ntitle=Credits\n"

func editedFixture(t *testing.T, extension string, more ...string) []byte {
	t.Helper()
	args := []string{
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-f", "ffmetadata", "-i", writtenFile(t, "chapters.txt", []byte(twoChapters)),
		"-map", "0:v", "-map", "1:a", "-map", "1:a", "-map_metadata", "2", "-map_chapters", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-metadata:s:a:1", "title=Narrated", "-disposition:a:0", "default", "-disposition:a:1", "0",
	}
	return describedFilm(t, extension, append(args, more...)...)
}

// Each edit keeps the size and changes only something a viewer is shown or a
// track is named by.
func TestEveryDescriptionEditOfTheSameSizeChangesTheFingerprint(t *testing.T) {
	mkv := editedFixture(t, ".mkv", "-metadata", "NOTE=tagvalue")
	mp4 := editedFixture(t, ".mp4")
	// The second sound track's header: its flags say whether it is enabled,
	// which ffmpeg reports as default.
	secondFlags := func() []byte {
		at := 0
		for range 3 {
			at += 4 + bytes.Index(mp4[at+4:], []byte("tkhd"))
		}
		edited := bytes.Clone(mp4)
		edited[at+4+3] ^= 1
		return edited
	}
	for _, each := range []struct {
		name, extension string
		original        []byte
		edited          []byte
	}{
		{"MKV track title", ".mkv", mkv, patched(t, mkv, "Narrated", "Narrates")},
		{"MKV chapter name", ".mkv", mkv, patched(t, mkv, "Opening", "Closing")},
		{"MKV film title", ".mkv", mkv, patched(t, mkv, "Filmtitle", "Filmtitel")},
		{"MKV tag only", ".mkv", mkv, patched(t, mkv, "tagvalue", "tagvalu2")},
		{"MP4 chapter name", ".mp4", mp4, patched(t, mp4, "Opening", "Closing")},
		{"MP4 default flag at the end", ".mp4", mp4, secondFlags()},
		{"MP4 handler name", ".mp4", mp4, patched(t, mp4, "SoundHandler", "SoundHandlex")},
	} {
		t.Run(each.name, func(t *testing.T) {
			original := fingerprintOfFilm(t, each.extension, each.original)
			if again := fingerprintOfFilm(t, each.extension, each.original); again != original {
				t.Fatalf("one film has two fingerprints: %s and %s", original, again)
			}
			if edited := fingerprintOfFilm(t, each.extension, each.edited); edited == original {
				t.Errorf("the edit kept fingerprint %s", original)
			}
		})
	}
}

func fontArgs(t *testing.T, count, size int) []string {
	t.Helper()
	args := []string{}
	for font := range count {
		body := bytes.Repeat([]byte(fmt.Sprintf("font-%03d ", font)), size/9)
		args = append(args, "-attach", writtenFile(t, fmt.Sprintf("font%03d.ttf", font), body))
	}
	return append(args, "-metadata:s:t", "mimetype=font/ttf")
}

// An attachment's position is its stream's, so two that change places must not
// look alike.
func TestAttachmentsInAnotherOrderChangeTheFingerprint(t *testing.T) {
	fonts := fontArgs(t, 2, 4_000)
	film := func(first, second string) []byte {
		args := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=2", "-c:v", "libx264",
			"-preset", "ultrafast", "-fflags", "+bitexact", "-flags:v", "+bitexact",
			"-attach", first, "-attach", second, "-metadata:s:t", "mimetype=font/ttf"}
		return describedFilm(t, ".mkv", args...)
	}
	forward, backward := film(fonts[1], fonts[3]), film(fonts[3], fonts[1])
	if len(forward) != len(backward) {
		t.Fatalf("the fixtures differ in size: %d and %d", len(forward), len(backward))
	}
	if first := fingerprintOfFilm(t, ".mkv", forward); first == fingerprintOfFilm(t, ".mkv", backward) {
		t.Errorf("both orders have fingerprint %s", first)
	}
}

// askedStore counts the requests made of a store and the bytes read from it.
type askedStore struct {
	store.Store
	requests, bytes atomic.Int64
}

func (asked *askedStore) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	asked.requests.Add(1)
	data, err := asked.Store.ReadRange(ctx, key, from, length, version)
	asked.bytes.Add(int64(len(data)))
	return data, err
}

func (asked *askedStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	asked.requests.Add(1)
	body, object, err := asked.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return countingBody{body, &asked.bytes}, object, nil
}

func TestAFingerprintDoesNotReadTheFilm(t *testing.T) {
	for _, extension := range []string{".mkv", ".mp4"} {
		t.Run(extension, func(t *testing.T) {
			body := describedFilm(t, extension, "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24:duration=20",
				"-vf", "noise=alls=40:allf=t", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "12M")
			films, object := onDiskFilm(t, extension, body)
			asked := &askedStore{Store: films}
			if _, err := Open(asked, object).Fingerprint(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s of %d bytes: %d requests, %d bytes", extension, object.Size, asked.requests.Load(), asked.bytes.Load())
			if asked.requests.Load() > 6 || asked.bytes.Load() > 512<<10 || object.Size < 8<<20 {
				t.Errorf("the fingerprint cost %d requests and %d bytes of %d", asked.requests.Load(), asked.bytes.Load(), object.Size)
			}
		})
	}
}

// A film with 100 MB of fonts is fingerprinted and read, both indexes included,
// within the bounds of one attempt. What it costs is logged.
func TestAFilmWithLargeFontsFitsTheBoundsOfAnAttempt(t *testing.T) {
	sup := writtenFile(t, "cues.sup", testenv.PGS(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20}))
	args := append([]string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=4", "-f", "sup", "-i", sup,
		"-map", "0:v", "-map", "1:s", "-c:v", "libx264", "-preset", "ultrafast", "-c:s", "copy"}, fontArgs(t, 40, 2_500_000)...)
	films, object := onDiskFilm(t, ".mkv", describedFilm(t, ".mkv", args...))
	asked := &askedStore{Store: films}
	film := Open(asked, object)
	began := time.Now()
	if _, err := film.Fingerprint(context.Background()); err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	t.Logf("fingerprint: %d requests, %d bytes, %s", film.index.requests, film.index.bytes, time.Since(began))
	probe, err := film.Read(context.Background(), slog.New(slog.DiscardHandler))
	if err != nil {
		var limit *Limit
		errors.As(err, &limit)
		t.Fatalf("read: %v (%+v)", err, limit)
	}
	t.Logf("first read of %d bytes: %d description and index requests, %d bytes; %d store requests and %d bytes in all; %s",
		object.Size, film.index.requests, film.index.bytes, asked.requests.Load(), asked.bytes.Load(), time.Since(began))
	if probe.KeyframesOverLimit || probe.ImageCuesOverLimit || len(probe.Limits) != 0 || len(probe.Keyframes) == 0 {
		t.Errorf("limits %v, keyframes over %v (%d), cues over %v", probe.Limits, probe.KeyframesOverLimit,
			len(probe.Keyframes), probe.ImageCuesOverLimit)
	}
	attached := 0
	for _, attachment := range probe.Attachments {
		if strings.HasPrefix(attachment.MimeType, "font/") {
			attached++
		}
	}
	if attached != 40 {
		t.Errorf("%d fonts are listed; want 40", attached)
	}
}

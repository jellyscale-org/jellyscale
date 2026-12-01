//go:build integration

package library

// What becomes of a film jellyscale's own parsing, or one look at a frame, can't
// make out: the media tool's word on the file is what counts.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// patchedTable is the film with one number of its chapter track's sample table
// changed: the one offset bytes into the box of that kind.
func patchedTable(t *testing.T, film []byte, kind string, offset int, value uint32) []byte {
	t.Helper()
	layout := parityTextLayout(t, film)
	// The chapter track's boxes follow its media header.
	at := bytes.Index(film[layout.mdhd:], []byte(kind))
	if at < 0 {
		t.Fatalf("the chapter track has no %s box", kind)
	}
	patched := bytes.Clone(film)
	binary.BigEndian.PutUint32(patched[layout.mdhd+at-4+offset:], value)
	return patched
}

func fingerprintFault(t *testing.T, films store.Store, object store.Object) error {
	t.Helper()
	_, err := Open(films, object).Fingerprint(context.Background())
	var undescribed *Unfingerprinted
	if errors.As(err, &undescribed) {
		return nil
	}
	return err
}

func TestAnMP4WithABrokenChapterTableIsReadAsFFprobeReadsIt(t *testing.T) {
	base := parityChapterFilm(t)
	cases := map[string][]byte{
		"an entry past the end":            patchedTable(t, base, "stco", 16, uint32(len(base)+1000)),
		"a chunk run that starts late":     patchedTable(t, base, "stsc", 16, 2),
		"a chunk run of no samples":        patchedTable(t, base, "stsc", 20, 0),
		"decode times for too few samples": patchedTable(t, base, "stts", 16, 0),
		"fewer sizes than it says":         patchedTable(t, base, "stsz", 16, 900),
		"fewer chunk offsets than it says": patchedTable(t, base, "stco", 12, 9),
		"no chunk offsets":                 patchedTable(t, base, "stco", 4, fourcc("free")),
	}
	layout := parityTextLayout(t, base)
	unscaled := bytes.Clone(base)
	binary.BigEndian.PutUint32(unscaled[layout.mdhd+20:], 0)
	cases["no media timescale"] = unscaled
	longEdits := bytes.Clone(base)
	binary.BigEndian.PutUint32(longEdits[layout.elst+12:], 50)
	cases["an edit list shorter than it says"] = longEdits

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			films, object := written(t, "film.mp4", body)
			file := filepath.Join(t.TempDir(), "film.mp4")
			if err := os.WriteFile(file, body, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := fingerprintFault(t, films, object); err != nil {
				t.Errorf("fingerprinting it failed: %v; want a fingerprint, or none", err)
			}
			probe, err := quietRead(films, object)
			if exec.Command("ffprobe", "-v", "error", "-show_streams", "-show_chapters", file).Run() != nil {
				if !errors.Is(err, ErrInvalidData) {
					t.Fatalf("ffprobe can't read it, and reading it ended with %v; want invalid data", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ffprobe reads it, and reading it ended with %v", err)
			}
			if got, want := parityFacts(t, probe.Chapters), defaultParityChapters(t, file); !reflect.DeepEqual(got, want) {
				t.Errorf("chapters:\n got %#v\nwant %#v", got, want)
			}
			if tracks := probe.Reading().Tracks; probe.Picture.Codec != "h264" || len(tracks) != 0 {
				t.Errorf("picture %q and tracks %+v; want the film's picture and no track made of its chapters", probe.Picture.Codec, tracks)
			}
		})
	}
}

// halfCopied is a film of ten seconds of which only the first half is there.
func halfCopied(t *testing.T, name string, more ...string) (store.Store, store.Object) {
	t.Helper()
	args := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=10", "-c:v", "libx264", "-preset", "ultrafast", "-g", "24"}
	films, object := madeObject(t, name, append(args, more...)...)
	whole, err := films.ReadRange(context.Background(), name, 0, object.Size, object.ETag)
	if err != nil {
		t.Fatal(err)
	}
	return written(t, name, whole[:len(whole)/2])
}

func TestAHalfCopiedMP4WithItsIndexAtTheEndIsNotAVideo(t *testing.T) {
	films, object := halfCopied(t, "film.mp4")
	if err := fingerprintFault(t, films, object); err != nil {
		t.Errorf("fingerprinting it failed: %v", err)
	}
	if _, err := quietRead(films, object); !errors.Is(err, ErrInvalidData) {
		t.Errorf("reading it ended with %v; want invalid data, which is not tried again", err)
	}
}

// With the index in front the tool reads the file, and only the pictures the
// index names near the end are not there: it has no index to copy from.
func TestAHalfCopiedFilmWithItsDescriptionInFrontIsReadWithoutAKeyframeIndex(t *testing.T) {
	for name, more := range map[string][]string{
		"film.mp4": {"-movflags", "+faststart"},
		"film.mkv": {"-cues_to_front", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			films, object := halfCopied(t, name, more...)
			probe, err := quietRead(films, object)
			if err != nil {
				t.Fatalf("reading it ended with %v", err)
			}
			if probe.Picture.Codec != "h264" || probe.Keyframes == nil || len(probe.Keyframes) != 0 {
				t.Errorf("picture %q, keyframes %v; want it read with no index to copy from", probe.Picture.Codec, probe.Keyframes)
			}
		})
	}
}

// A recording cut between two keyframes decodes no picture until the next one.
func TestAPQStreamThatBeginsBetweenKeyframesIsRead(t *testing.T) {
	testenv.FFmpeg(t)
	hdr := []string{"-vf", "setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc", "-pix_fmt", "yuv420p10le"}
	for name, encoder := range map[string][]string{
		"hevc": {"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "keyint=96:min-keyint=96:scenecut=0:open-gop=0:log-level=error"},
		"av1":  {"-c:v", "libsvtav1", "-preset", "12", "-g", "96", "-svtav1-params", "scd=0"},
	} {
		t.Run(name, func(t *testing.T) {
			args := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=8"}
			args = append(append(args, encoder...), hdr...)
			whole := filepath.Join(t.TempDir(), "whole.mkv")
			cut := filepath.Join(t.TempDir(), "cut.mkv")
			for _, made := range [][]string{append(args, whole), {"-i", whole, "-c", "copy", "-bsf:v", `noise=drop=lt(n\,10)`, cut}} {
				if out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error"}, made...)...).CombinedOutput(); err != nil {
					t.Fatalf("ffmpeg: %v: %s", err, out)
				}
			}
			films, object := written(t, "cut.mkv", fileBytesForParity(t, cut))
			// Whether that packet decodes by itself differs between decoders and
			// versions of ffmpeg; that it is no keyframe doesn't.
			first, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-read_intervals", "%+#1",
				"-show_entries", "packet=flags", "-of", "csv=p=0", cut).Output()
			if err != nil || len(first) == 0 || bytes.HasPrefix(first, []byte("K")) {
				t.Fatalf("the fixture begins with a packet flagged %q (%v); want one that is no keyframe", first, err)
			}
			probe, err := quietRead(films, object)
			if err != nil {
				t.Fatalf("reading it ended with %v", err)
			}
			if probe.Picture.Codec != name || probe.Picture.VideoRangeType != "HDR10" {
				t.Errorf("picture %q %q; want %s HDR10", probe.Picture.Codec, probe.Picture.VideoRangeType, name)
			}
		})
	}
}

//go:build integration

package library

import (
	"bytes"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"

	"jellyscale/internal/testenv"
)

// pqRecordingCutMidGroup writes a PQ recording whose keyframes lie 1,500 frames
// apart and whose first group of pictures is cut short, so that the first
// picture a decoder can make is the keyframe about 1,490 packets in: farther
// than the reader looks for the picture's first frame.
func pqRecordingCutMidGroup(t *testing.T, codec string) string {
	t.Helper()
	testenv.FFmpeg(t)
	encoders := map[string][]string{
		"hevc": {"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "keyint=1500:min-keyint=1500:scenecut=0:open-gop=0:log-level=error"},
		"av1":  {"-c:v", "libsvtav1", "-preset", "12", "-g", "1500", "-svtav1-params", "scd=0"},
	}
	hdr := []string{"-vf", "setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc", "-pix_fmt", "yuv420p10le"}
	folder := t.TempDir()
	whole, cut := filepath.Join(folder, "whole.mkv"), filepath.Join(folder, "cut.mkv")
	args := append([]string{"-f", "lavfi", "-i", "testsrc2=size=128x72:rate=24:duration=75"}, encoders[codec]...)
	for _, made := range [][]string{append(append(args, hdr...), whole), {"-i", whole, "-c", "copy", "-bsf:v", `noise=drop=lt(n\,10)`, cut}} {
		if out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error"}, made...)...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v: %s", err, out)
		}
	}
	// The fixture has to be what the check says it is, or it proves nothing.
	flags, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=flags", "-of", "csv=p=0", cut).Output()
	if err != nil {
		t.Fatal(err)
	}
	for number, line := range bytes.Split(bytes.TrimSpace(flags), []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("K")) {
			continue
		}
		if number < 1000 {
			t.Fatalf("the first keyframe of the fixture is packet %d; want one beyond any look the reader could take", number)
		}
		return cut
	}
	t.Fatal("the fixture has no keyframe")
	return ""
}

// decodesBeforeItsKeyframe says whether this ffmpeg's decoder makes a picture
// from the packets before the keyframe, as ffmpeg 6.1's HEVC decoder does: then
// any look finds one, and there is no limit to hit. A thousand packets is
// farther than any look the reader could take.
func decodesBeforeItsKeyframe(t *testing.T, file string) bool {
	t.Helper()
	frames, err := exec.Command("ffprobe", "-v", "quiet", "-select_streams", "v:0", "-read_intervals", "%+#1000",
		"-show_frames", "-show_entries", "frame=key_frame", "-of", "csv=p=0", file).Output()
	if err != nil {
		t.Fatal(err)
	}
	return len(bytes.TrimSpace(frames)) > 0
}

// A recording cut between two keyframes that are far apart has no picture within
// the packets the reader looks at. That is the reader's own limit, which the
// operator is told as that: the film is neither damaged nor a failure that
// would be tried again. An error that is no limit is read again without end.
func TestAPQFilmWhoseFirstPictureLiesBeyondTheLookIsStoppedAsOurLimit(t *testing.T) {
	for _, codec := range []string{"hevc", "av1"} {
		t.Run(codec, func(t *testing.T) {
			cut := pqRecordingCutMidGroup(t, codec)
			films, object := written(t, "cut.mkv", fileBytesForParity(t, cut))
			probe, err := quietRead(films, object)
			if decodesBeforeItsKeyframe(t, cut) {
				if err != nil || probe.Picture.Codec != codec || probe.Picture.VideoRangeType != "HDR10" {
					t.Errorf("this decoder makes pictures before the keyframe, and reading it ended with %v, picture %q %q; want it read as %s HDR10",
						err, probe.Picture.Codec, probe.Picture.VideoRangeType, codec)
				}
				return
			}
			if err == nil {
				t.Fatal("reading it succeeded; want it stopped at a limit of the reader's")
			}
			if errors.Is(err, ErrInvalidData) {
				t.Fatalf("reading it ended with %v: told as the file's damage", err)
			}
			var limit *Limit
			if !errors.As(err, &limit) {
				t.Fatalf("reading it ended with %q, which is no limit of ours: it is read again without end", err)
			}
			// Time and memory are retried on their own; a look that was too short
			// is no more likely to be long enough the next time.
			if limit.What == "" || limit.What == "time" || limit.What == "memory" {
				t.Errorf("the limit is named %q; want the look's own, not one that is tried again", limit.What)
			}
		})
	}
}

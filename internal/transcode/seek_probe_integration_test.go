//go:build integration

package transcode

import (
	"context"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/testenv"
)

// frameByLongRead is the reference: the first video frame at or after at, found by reading two seconds
// with ffprobe's full stream analysis. ok is false when there is none.
func frameByLongRead(t *testing.T, file string, at float64) (frame float64, ok bool) {
	t.Helper()
	out := run(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-read_intervals", seconds(at)+"%"+seconds(at+2),
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", file)
	frame = math.Inf(1)
	for _, line := range strings.Fields(out) {
		if pts, err := strconv.ParseFloat(strings.TrimRight(line, ","), 64); err == nil && pts >= at-1e-6 {
			frame = min(frame, pts)
		}
	}
	return frame, !math.IsInf(frame, 1)
}

// A restart asks firstFrameAt where its picture begins; the answer must not depend on how little it reads.
func TestSeekProbeFindsTheFrameALongReadFinds(t *testing.T) {
	testenv.FFmpeg(t)
	const picture = "testsrc2=size=320x180:rate=24:duration=16"
	encoded := func(name string, args ...string) func(*testing.T, string) string {
		return func(t *testing.T, dir string) string {
			t.Helper()
			out := filepath.Join(dir, name)
			testenv.CachedFile(t, fixtureCache(t), append([]string{"seek-probe-v1"}, args...), filepath.Ext(name), out, func(dst string) error {
				run(t, "ffmpeg", append(append([]string{"-nostdin", "-v", "error", "-y"}, args...), dst)...)
				return nil
			})
			return out
		}
	}
	// As many B-frames as the codec allows, and groups whose first pictures are shown before their keyframe.
	openGroups := []string{"-f", "lavfi", "-i", picture, "-c:v", "libx264", "-x264-params", "keyint=96:bframes=16:b-pyramid=normal:b-adapt=0:open-gop=1"}
	// Frames dropped for 0.15 s, 0.7 s and 1.6 s, each just before a segment boundary.
	gaps := []string{"-f", "lavfi", "-i", picture, "-vf", "select='not(between(t,3.9,4.05))*not(between(t,7.9,8.6))*not(between(t,11.9,13.5))'",
		"-fps_mode", "passthrough", "-c:v", "libx264", "-preset", "veryfast", "-x264-params", "keyint=96:bframes=3"}
	for _, tc := range []struct {
		name string
		film func(*testing.T, string) string
	}{
		{"constant rate, open groups", encoded("open.mp4", openGroups...)},
		{"MPEG-TS", encoded("open.ts", openGroups...)},
		{"HEVC open groups", encoded("hevc.mkv", "-f", "lavfi", "-i", picture, "-c:v", "libx265", "-x265-params", "keyint=96:bframes=16:rc-lookahead=40:b-adapt=0:open-gop=1:log-level=error")},
		{"missing frames", encoded("gaps.mkv", gaps...)},
		{"interlaced", encoded("interlaced.mkv", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=50:duration=16", "-vf", "tinterlace=interleave_top,setfield=tff",
			"-c:v", "libx264", "-preset", "veryfast", "-x264-params", "tff=1:keyint=50")},
		{"late first frame", encoded("late.mkv", "-f", "lavfi", "-i", picture, "-c:v", "libx264", "-preset", "veryfast", "-output_ts_offset", "1.5")},
		{"variable rate", func(t *testing.T, dir string) string {
			return makeVFRConcatCopy(t, dir, "variable", "mkv", []vfrSection{{6, "24"}, {4, "60"}, {6, "15"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			film := tc.film(t, t.TempDir())
			for _, at := range []float64{0, 3.998, 4.04, 6.5, 7.998, 8.4, 11.998, 12.5, 15.5, 15.95, 30} {
				want, ok := frameByLongRead(t, film, at)
				got, err := firstFrameAt(context.Background(), film, at)
				if ok != (err == nil) {
					t.Errorf("at %.3f: a long read found a frame = %t, firstFrameAt error = %v", at, ok, err)
				} else if ok && got != want {
					t.Errorf("at %.3f: firstFrameAt = %.6f, a long read finds %.6f", at, got, want)
				}
			}
		})
	}
}

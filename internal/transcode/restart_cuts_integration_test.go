//go:build integration

package transcode

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"jellyscale/internal/testenv"
)

// A run that begins partway through a film cuts every segment where a run from the film's start does: the same frames
// and the same audio packets in each, so a segment of either joins a neighbour of the other. The restarts are where a
// run that counted from anything but a run from the start's frames would cut differently:
//   - the frames drift against the 4 second grid, and the restart's first frame sits further past its segment's time
//     than a later segment's does (24000/1001 at 9, then 11; 30000/1001 at 8, then 9): a restart that counts its
//     keyframes, or its muxer its segments, from its own first frame cuts that later segment late;
//   - a frame sits a tenth of a millisecond before segment 25's time (30000/1001 and 60000/1001), which Matroska's
//     millisecond clock rounds onto it: a restart that takes the probe's time for the frame's begins a frame early;
//   - every boundary's frame lands exactly on its time (25, 30 fps): the times compared must be the same doubles;
//   - the picture begins after the sound, so after the file's start time (8 of 24000/1001 has a frame in between).
func TestARestartCutsEverySegmentWhereARunFromTheStartDoes(t *testing.T) {
	testenv.FFmpeg(t)
	for _, c := range []struct {
		name, rate string
		seconds    int
		late       string // How long after the sound the picture begins, as -itsoffset takes it
		restarts   []int
	}{
		{"24000/1001", "24000/1001", 60, "", []int{3, 8, 9}},
		{"30000/1001", "30000/1001", 120, "", []int{8, 25}},
		{"60000/1001", "60000/1001", 120, "", []int{25}},
		{"25", "25", 60, "", []int{3, 8}},
		{"30", "30", 60, "", []int{3, 8}},
		{"24000/1001, the picture 20 ms after the sound", "24000/1001", 60, "0.02", []int{8}},
	} {
		t.Run(c.name, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "film.mkv")
			args := []string{"-nostdin", "-v", "error", "-y"}
			if c.late != "" {
				args = append(args, "-itsoffset", c.late)
			}
			args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=%s:duration=%d", c.rate, c.seconds),
				"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", c.seconds),
				"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "flac", source)
			run(t, "ffmpeg", args...)
			total := c.seconds / 4
			whole := encodeSmall(t, source, 0)
			for _, restart := range c.restarts {
				resumed := encodeSmall(t, source, restart)
				for n := restart; n < total; n++ {
					segment := func(dir string) string {
						return join(t, filepath.Join(dir, "init.mp4"), filepath.Join(dir, fmt.Sprintf("%d.m4s", n)))
					}
					want, got := segment(whole), segment(resumed)
					compare(t, fmt.Sprintf("restart %d, segment %d video", restart, n),
						times(t, want, "v:0", "frame=pts_time"), times(t, got, "v:0", "frame=pts_time"), 0.001)
					if n == total-1 {
						continue // A run that began later flushes one more padded AAC frame at the film's end, which is no seam.
					}
					compare(t, fmt.Sprintf("restart %d, segment %d audio", restart, n),
						times(t, want, "a:0", "packet=pts_time"), times(t, got, "a:0", "packet=pts_time"), 0.0005)
				}
			}
		})
	}
}

// encodeSmall is encode with a smaller picture: these films are long, and the checks are about where segments fall.
func encodeSmall(t *testing.T, input string, start int) string {
	t.Helper()
	spec := testSpec
	spec.Width, spec.Height = 320, 180
	dir := t.TempDir()
	cmd, err := Command(context.Background(), input, spec, start, dir, "", nil, x264)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg from segment %d: %v\n%s", start, err, out)
	}
	return dir
}

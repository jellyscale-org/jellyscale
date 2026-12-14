//go:build integration

package transcode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
//   - the picture begins after the sound, so after the file's start time (8 of 24000/1001 has a frame in between), and
//     more than a second after it, where a restart that counted from the file's start would be out of step;
//   - frames are missing (10 to 12 of every 50), and the frames at segment 10's time are among them: the run from the
//     start repeats the frame before them, and a restart there begins at the next frame there is, so its own first
//     segment cannot be the run from the start's and the check begins with the next;
//   - MPEG-TS, whose demuxer seeks to the last packet decoded before a time, keyframe or not: with B-frames, a frame
//     shown after the time is decoded before it, and a group of pictures that does not divide a segment puts the
//     keyframe a restart decodes from far before it;
//   - a TS that begins partway through a group of pictures, whose frames before its first keyframe can't be decoded,
//     so a run from the start begins at that keyframe and its first packet is no frame of it.
func TestARestartCutsEverySegmentWhereARunFromTheStartDoes(t *testing.T) {
	testenv.FFmpeg(t)
	for _, c := range []struct {
		name, rate string
		seconds    int
		late       string // How long after the sound the picture begins, as -itsoffset takes it
		gaps       bool   // Frames 10 to 12 of every 50 are left out
		restarts   []int
		ts, midGOP bool // MPEG-TS from tsFilm, beginning partway through a group of pictures
	}{
		{"24000/1001", "24000/1001", 60, "", false, []int{3, 8, 9}, false, false},
		{"30000/1001", "30000/1001", 120, "", false, []int{8, 25}, false, false},
		{"60000/1001", "60000/1001", 120, "", false, []int{25}, false, false},
		{"25", "25", 60, "", false, []int{3, 8}, false, false},
		{"30", "30", 60, "", false, []int{3, 8}, false, false},
		{"24000/1001, the picture 20 ms after the sound", "24000/1001", 60, "0.02", false, []int{8}, false, false},
		{"24000/1001 with frames missing", "24000/1001", 60, "", true, []int{10}, false, false},
		{"24000/1001, the picture 1.5 s after the sound", "24000/1001", 60, "1.5", false, []int{3, 8}, false, false},
		{"24000/1001, the picture 3 s after the sound", "24000/1001", 60, "3", false, []int{3, 8}, false, false},
		{"TS, 25, the picture 5 ms after the sound", "25", 40, "0.005", false, []int{3, 4, 5}, true, false},
		{"TS, 25, beginning partway through a group of pictures", "25", 40, "", false, []int{3, 4, 5}, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var source string
			if c.ts {
				source = tsFilm(t, c.rate, c.seconds, c.late, c.midGOP)
			} else {
				source = filmOfRate(t, c.rate, c.seconds, c.late, c.gaps)
			}
			total := c.seconds / 4
			whole := encodeSmall(t, source, 0)
			for _, restart := range c.restarts {
				resumed := encodeSmall(t, source, restart)
				from := restart
				if c.gaps {
					from++
				}
				for n := from; n < total; n++ {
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

// filmOfRate writes a film of a test picture at rate and a tone, seconds long, as Matroska. late is how long after the
// sound the picture begins (as -itsoffset takes it, "" for not); with gaps, frames 10 to 12 of every 50 are left out
// and the others keep their times.
func filmOfRate(t *testing.T, rate string, seconds int, late string, gaps bool) string {
	t.Helper()
	source := filepath.Join(t.TempDir(), "film.mkv")
	args := []string{"-nostdin", "-v", "error", "-y"}
	if late != "" {
		args = append(args, "-itsoffset", late)
	}
	args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=%s:duration=%d", rate, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", seconds))
	if gaps {
		args = append(args, "-vf", "select=not(between(mod(n\\,50)\\,10\\,12))", "-fps_mode", "passthrough")
	}
	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "flac", source)
	run(t, "ffmpeg", args...)
	return source
}

// tsFilm writes a film of a test picture at rate and a tone, seconds long, as MPEG-TS. The picture has B-frames and a
// keyframe every 60 frames, and is copied in late after the sound (as -itsoffset takes it, "" for not), so that it keeps
// a lateness that is not a whole frame on the TS's 90 kHz clock. With midGOP the film's first 40 frames are then cut off
// at a TS packet, as a recording that began partway through a group of pictures.
func tsFilm(t *testing.T, rate string, seconds int, late string, midGOP bool) string {
	t.Helper()
	film := filepath.Join(t.TempDir(), "film.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=%s:duration=%d", rate, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", seconds),
		"-c:v", "libx264", "-preset", "veryfast", "-g", "60", "-c:a", "flac", film)
	ts := filepath.Join(t.TempDir(), "film.ts")
	args := []string{"-nostdin", "-v", "error", "-y"}
	if late != "" {
		args = append(args, "-itsoffset", late)
	}
	args = append(args, "-i", film, "-i", film, "-map", "0:v", "-map", "1:a", "-c:v", "copy", "-c:a", "ac3", ts)
	run(t, "ffmpeg", args...)
	if !midGOP {
		return ts
	}
	positions := strings.Fields(run(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=pos",
		"-read_intervals", "%+#41", "-of", "csv=p=0", ts))
	at, err := strconv.ParseInt(strings.TrimRight(positions[40], ","), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(ts)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(t.TempDir(), "cut.ts")
	if err := os.WriteFile(cut, data[at/188*188:], 0o644); err != nil {
		t.Fatal(err)
	}
	return cut
}

// encodeSmall is encode with a smaller picture: these films are long, and the checks are about where segments fall.
func encodeSmall(t *testing.T, input string, start int) string {
	t.Helper()
	spec := testSpec
	spec.Width, spec.Height = 320, 180
	dir := t.TempDir()
	cmd, err := Command(context.Background(), input, spec, start, dir, "", nil, x264, gpuDecode{})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg from segment %d: %v\n%s", start, err, out)
	}
	return dir
}

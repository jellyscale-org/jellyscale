package transcode

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// This rig runs Command against stand-ins for ffprobe and ffmpeg, which answer
// from values written into their scripts and log what they were asked, so the
// arguments Command builds are tested with the probes' answers held fixed and
// with no ffmpeg or ffprobe installed: the unit tier needs neither.
//
// A stand-in answers like the real one for the one thing Command asks of it:
// ffprobe for the timing (start_time and r_frame_rate), ffprobe for the film's
// first keyframe (a Matroska film's, at its start), ffprobe for the packets from
// a time on (the first frame), and ffmpeg for the audio grid (framecrc).
const probeShim = `case "$0" in
*ffprobe)
	case " $* " in
	*format=format_name*)
		echo "ffprobe start" >> "$SHIM_LOG"
		[ -n "$SHIM_FRAME_FAILS" ] && { echo "boom" >&2; exit 1; }
		echo '{"packets":[{"pts_time":"'"$SHIM_START"'","flags":"K__"}],"format":{"format_name":"matroska,webm"}}'
		;;
	*format=start_time*)
		echo "ffprobe timing" >> "$SHIM_LOG"
		[ -n "$SHIM_TIMING_FAILS" ] && { echo "boom" >&2; exit 1; }
		[ -n "$SHIM_NO_STREAM" ] && { echo '{"format":{"start_time":"'"$SHIM_START"'"},"streams":[]}'; exit 0; }
		echo '{"format":{"start_time":"'"$SHIM_START"'"},"streams":[{"r_frame_rate":"'"$SHIM_FPS"'","avg_frame_rate":"'"$SHIM_AVG"'"}]}'
		;;
	*-read_intervals*)
		for a in "$@"; do case "$a" in *%*) echo "ffprobe frame $a" >> "$SHIM_LOG" ;; esac; done
		[ -n "$SHIM_FRAME_FAILS" ] && { echo "boom" >&2; exit 1; }
		[ -n "$SHIM_NO_FRAME" ] && exit 0
		# One packet well before the cut, which is not a candidate, the file's own first frame (at its start, what a
		# probe of the film's start finds), then the first frame and a later one.
		echo "0.000000,"
		echo "$SHIM_START,"
		echo "$SHIM_FIRST,"
		echo "$SHIM_FIRST_LATER,"
		;;
	*) echo "unexpected ffprobe: $*" >&2; exit 2 ;;
	esac
	;;
*ffmpeg)
	case " $* " in
	*rawvideo*)
		echo "ffmpeg output rate" >> "$SHIM_LOG"
		echo "#tb 0: $SHIM_OUTPUT_TB"
		;;
	*framecrc*)
		echo "ffmpeg grid" >> "$SHIM_LOG"
		[ -n "$SHIM_GRID_FAILS" ] && { echo "boom" >&2; exit 1; }
		echo "#format: frame checksums"
		[ -n "$SHIM_NO_PACKET" ] && exit 0
		echo "1, $SHIM_GRID, $SHIM_GRID, 1024, 100, 0x00000000"
		;;
	*) echo "unexpected ffmpeg: $*" >&2; exit 2 ;;
	esac
	;;
esac
`

// probes is what the stand-ins answer.
type probes struct {
	start, fps   string // "7.5", "24000/1001"
	first, later string // The first frame at or after the cut, and the next
	grid         string // The first AAC packet's time in samples
	fail         string // timing, frame, grid, nostream, noframe or nopacket
	// A variable frame rate: the average the container declares beside fps, and
	// the timebase ffmpeg picks for a run from the start.
	avg, outputTB string
}

// shim puts the stand-ins first on PATH and returns the log path.
func (p probes) shim(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "log")
	values := map[string]string{
		"SHIM_LOG": log, "SHIM_START": p.start, "SHIM_FPS": p.fps, "SHIM_FIRST": p.first, "SHIM_FIRST_LATER": p.later, "SHIM_GRID": p.grid,
		"SHIM_AVG": p.avg, "SHIM_OUTPUT_TB": p.outputTB,
	}
	for name, set := range map[string]string{
		"SHIM_TIMING_FAILS": "timing", "SHIM_FRAME_FAILS": "frame", "SHIM_GRID_FAILS": "grid",
		"SHIM_NO_STREAM": "nostream", "SHIM_NO_FRAME": "noframe", "SHIM_NO_PACKET": "nopacket",
	} {
		v := ""
		if p.fail == set {
			v = "1"
		}
		values[name] = v
	}
	script := "#!/bin/sh\n"
	for name, value := range values {
		script += name + "=" + shellQuote(value) + "\n"
	}
	script += probeShim
	for _, name := range []string{"ffprobe", "ffmpeg"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// asked is the probes Command started, one line each, in order.
func asked(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// callCommand is the one place the tests call Command, so that a change of its
// parameters is one edit here. Its encoder description goes in at this call as
// x264.
func callCommand(ctx context.Context, input string, spec playback.Spec, start int, dir, ass string, image *playback.Stream) (*exec.Cmd, error) {
	return Command(ctx, input, spec, start, dir, ass, image, x264, gpuDecode{})
}

const sampleASS = "[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
	"Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,First\n" +
	"Dialogue: 0,0:00:21.00,0:00:23.00,Default,,0,0,0,,Later\n"

// describe is everything Command decided, with the scratch directory named <dir>.
func describe(cmd *exec.Cmd, dir string) string {
	var b strings.Builder
	for _, a := range cmd.Args {
		fmt.Fprintf(&b, "arg %s\n", strings.ReplaceAll(a, dir, "<dir>"))
	}
	fmt.Fprintf(&b, "dir %s\n", strings.ReplaceAll(cmd.Dir, dir, "<dir>"))
	return b.String()
}

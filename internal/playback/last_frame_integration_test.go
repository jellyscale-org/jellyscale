//go:build integration

package playback_test

import (
	"fmt"
	"net/http"
	"testing"
)

// A film whose last keyframe is its last frame is still sent with its picture
// as it is, to its last frame: in a segment of its own, and inside a longer
// last segment, from Matroska and MP4, with its sound converted and copied.
func TestAFilmWhoseLastFrameStandsAloneIsSentWithItsPictureAsItIs(t *testing.T) {
	// A keyframe every 2 s at 24 fps, and one frame past the last whole second:
	// that frame is a keyframe of its own. After 8 s it is a segment of its own;
	// after 6 s it ends the segment from 4 s.
	alone := func(extension, color string, seconds int, sound ...string) []byte {
		frames := seconds*24 + 1
		args := []string{"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=24:duration=%d", seconds+1),
			"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds+1), "-frames:v", fmt.Sprint(frames), "-shortest",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0"}
		return made(t, extension, append(args, sound...)...)
	}
	films := map[string][]byte{
		"Lone Tide (2004).mkv":  alone(".mkv", "red", 8, "-ac", "6", "-c:a", "ac3"),
		"Lone Reef (2004).mp4":  alone(".mp4", "red", 8, "-ac", "2", "-c:a", "aac"),
		"Lone Shore (2004).mkv": alone(".mkv", "red", 6, "-ac", "2", "-c:a", "aac"),
	}
	deploy := started(t, films)
	for name, film := range films {
		title := name[:len(name)-len(" (2004).mkv")]
		if last := probed(t, film, "v:0", "packet=flags"); last[len(last)-3:] != "K__" {
			t.Fatalf("%s: the fixture's last frame is not a keyframe", name)
		}
		// Firefox misreads no Matroska file, so an MP4 is sent converted to a device that plays only Matroska.
		device := mp4Browser()
		if name[len(name)-4:] == ".mp4" {
			device = with(device, "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}})
		}
		playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID(title), "device": device})
		// The last segment first, as a seek to the end asks for it: its run starts there.
		names := deploy.segmentNames(playing)
		if last := deploy.segment(playing, names[len(names)-1]); last.status != http.StatusOK {
			t.Fatalf("%s: the last segment, asked for first: %d %s", name, last.status, last.body)
		}
		stream := deploy.whole(playing)
		if want, sent := probed(t, film, "v:0", "packet=size,flags"), probed(t, stream, "v:0", "packet=size,flags"); sent != want {
			t.Errorf("%s: the picture sent is not the film's own to its last frame:\n sent %.300s\nwant %.300s", name, tail(sent), tail(want))
		}
	}
}

// tail is the last lines of ffprobe's answer, where a picture cut short differs.
func tail(lines string) string {
	if len(lines) > 300 {
		return "..." + lines[len(lines)-300:]
	}
	return lines
}

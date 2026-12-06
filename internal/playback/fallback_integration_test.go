//go:build integration

package playback_test

import (
	"bytes"
	"math"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// A film whose keyframe index proves wrong mid-film goes on in the same codec:
// what was made before is sent as it was, the rest is encoded and cut the same
// way, and every segment sent after, one made before included, leads with its
// own init. The picture runs on frame after frame to the end, and the sound of a
// film whose picture starts after it runs on packet after packet across the
// change, none missing and none sent twice, copied or converted.
func TestAStreamWhoseIndexProvesWrongGoesOnInTheSameCodec(t *testing.T) {
	// 24 s with a keyframe every 2 s, so the index is 12 keyframes and the
	// segments 4 s each. The seventh keyframe is then said to be 1 s late, which
	// the file doesn't have: the third segment's end is no keyframe.
	// The picture starts 0.5 s after the sound.
	film := func(extension string, codecs ...string) []byte {
		args := []string{"-itsoffset", "0.5", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=24",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=24", "-fps_mode", "vfr", "-ac", "2"}
		return made(t, extension, append(args, codecs...)...)
	}
	h264 := []string{"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0"}
	av1 := []string{"-c:v", "libsvtav1", "-preset", "10", "-g", "48"}
	// A sound of AC-3 is converted: the device plays none.
	cases := []struct {
		title, file, codec string
		content            []byte
	}{
		{"Wrong Tide", "Wrong Tide (2004).mp4", "h264", film(".mp4", append(h264, "-c:a", "aac")...)},
		{"Wrong Shore", "Wrong Shore (2004).mkv", "h264", film(".mkv", append(h264, "-c:a", "ac3")...)},
		{"Wrong Reef", "Wrong Reef (2004).mkv", "av1", film(".mkv", append(av1, "-c:a", "ac3")...)},
		{"Wrong Bay", "Wrong Bay (2004).mkv", "av1", film(".mkv", append(av1, "-c:a", "aac")...)},
	}
	films := map[string][]byte{}
	for _, c := range cases {
		films[c.file] = c.content
	}
	deploy := started(t, films)
	deploy.sql(`UPDATE readings SET keyframes[7] = keyframes[7] + 10000000 WHERE cardinality(keyframes) = 12`)
	if n := deploy.count(`SELECT count(*) FROM readings WHERE cardinality(keyframes) = 12`); n != len(cases) {
		t.Fatalf("%d of the fixtures have a keyframe every 2 s, want %d", n, len(cases))
	}
	for _, c := range cases {
		t.Run(c.title, func(t *testing.T) {
			device := with(mp4Browser(), "video", phone()["video"])
			if strings.HasSuffix(c.file, ".mp4") {
				device = with(device, "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false, "subtitles": []string{}})
			}
			titleID := deploy.filmID(c.title)
			playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": device})
			names := deploy.segmentNames(playing)
			if len(names) != 7 {
				t.Fatalf("the playlist lists %d names, want the init and 6 segments", len(names))
			}
			// The player's way: the init, then each segment in turn.
			init := deploy.segment(playing, names[0])
			if init.status != http.StatusOK {
				t.Fatalf("the init: %d %s", init.status, init.body)
			}
			var previous *sent
			var first sent
			frames := 0
			for n, name := range names[1:] {
				got := deploy.segment(playing, name)
				if got.status != http.StatusOK {
					t.Fatalf("segment %d: %d %s", n, got.status, got.body)
				}
				ownInit := isInit(got.body)
				content := got.body
				if !ownInit {
					content = append(append([]byte{}, init.body...), got.body...)
				}
				if n >= 2 && !ownInit {
					t.Errorf("segment %d, made after the index proved wrong, does not lead with its own init", n)
				}
				this := sentOf(t, content)
				t.Logf("segment %d: picture %.3f to %.3f s, sound %.3f to %.3f s", n, this.firstFrame, this.lastFrame, this.sound[0], this.soundEnd)
				if this.codec != c.codec {
					t.Errorf("segment %d is %s, want %s", n, this.codec, c.codec)
				}
				if len(this.picture) == 0 || len(this.sound) == 0 {
					t.Fatalf("segment %d holds %d frames and %d sound packets", n, len(this.picture), len(this.sound))
				}
				if previous == nil {
					first = this
					if ahead := this.firstFrame - this.sound[0]; math.Abs(ahead-0.5) > 0.03 {
						t.Errorf("the sound starts %.3f s before the picture, want 0.5 s", ahead)
					}
				} else {
					if gap := this.firstFrame - previous.lastFrame; math.Abs(gap-1.0/24) > 0.002 {
						t.Errorf("segment %d's picture starts %.3f s after the last frame before it, want one frame", n, gap)
					}
					if gap := this.sound[0] - previous.soundEnd; math.Abs(gap) > 0.001 {
						t.Errorf("segment %d's sound starts %.3f s after the sound before it ended, want where it ended", n, gap)
					}
					// In step: on the grid of AAC packets of the sound from the start. On ffmpeg
					// 9.1, newer than the image's, sound converted from AC-3 is 256 samples off
					// it, as a copy's restart of such sound is.
					packets := (this.sound[0] - first.sound[0]) / aacPacket
					if off := math.Abs(packets-math.Round(packets)) * aacPacket; off > 0.001 {
						t.Errorf("segment %d's sound is %.4f s off the sound before it", n, off)
					}
				}
				frames += len(this.picture)
				previous = &this
			}
			if want := len(strings.Split(probed(t, c.content, "v:0", "packet=pts_time"), "\n")); frames != want {
				t.Errorf("%d frames were sent, want the film's %d", frames, want)
			}
			// A seek back to what was made before the change.
			for n, name := range names[1:3] {
				got := deploy.segment(playing, name)
				if got.status != http.StatusOK {
					t.Fatalf("segment %d again: %d %s", n, got.status, got.body)
				}
				if !isInit(got.body) {
					t.Errorf("segment %d, sent again after the index proved wrong, does not lead with its own init", n)
				}
				if this := sentOf(t, got.body); this.codec != c.codec || len(this.picture) == 0 {
					t.Errorf("segment %d sent again holds %d frames of %s", n, len(this.picture), this.codec)
				}
			}
			version := deploy.onlyVersion(titleID).ID
			if n := deploy.count(`SELECT count(*) FROM readings WHERE id = $1::uuid AND cardinality(keyframes) = 0 AND cardinality(dropped_keyframes) = 12`, version); n != 1 {
				t.Fatal("the index was not found wrong: the check proves nothing")
			}
		})
	}
	if n := strings.Count(deploy.logs(), "goes on as an encode of the same codec"); n != len(cases) {
		t.Errorf("the operator was told %d times that a stream went on as an encode, want once for each of %d streams", n, len(cases))
	}
}

// aacPacket is how long one AAC packet of 48 kHz sound lasts.
const aacPacket = 1024.0 / 48000

// sent is what one segment holds, in seconds on the stream's clock.
type sent struct {
	codec                 string
	picture               []float64 // Each frame's time.
	firstFrame, lastFrame float64
	sound                 []float64
	soundEnd              float64 // Where its last sound packet ends.
}

func sentOf(t *testing.T, content []byte) sent {
	t.Helper()
	var this sent
	this.codec = probed(t, content, "v:0", "stream=codec_name")
	this.firstFrame, this.lastFrame = math.Inf(1), math.Inf(-1)
	for _, line := range strings.Split(probed(t, content, "v:0", "packet=pts_time"), "\n") {
		at := number(t, line)
		this.picture = append(this.picture, at)
		this.firstFrame, this.lastFrame = math.Min(this.firstFrame, at), math.Max(this.lastFrame, at)
	}
	// Every packet is AAC at 48 kHz; ffprobe 6.1 gives some no duration.
	for _, line := range strings.Split(probed(t, content, "a:0", "packet=pts_time"), "\n") {
		this.sound = append(this.sound, number(t, line))
		this.soundEnd = number(t, line) + aacPacket
	}
	return this
}

func number(t *testing.T, text string) float64 {
	t.Helper()
	value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil {
		t.Fatalf("ffprobe said %q", text)
	}
	return value
}

// isInit says the bytes begin with an MP4's ftyp box, as an init segment does.
func isInit(content []byte) bool {
	return len(content) > 8 && bytes.Equal(content[4:8], []byte("ftyp"))
}

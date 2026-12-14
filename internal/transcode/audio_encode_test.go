package transcode

import (
	"context"
	"slices"
	"testing"

	playback "jellyscale/internal/spec"
)

// A copied picture's sound is encoded to the spec's choice, and a spec with
// no choice is encoded to stereo AAC exactly as it was. Shown from segment
// 0, where the run needs no probe of the film.
func TestACopiedPicturesSoundIsEncodedToTheSpecsChoice(t *testing.T) {
	for _, c := range []struct {
		name     string
		encode   string
		channels int
		codec    string
		count    string
	}{
		{"no choice recorded", "", 0, "aac", "2"},
		{"eac3 surround", "eac3", 6, "eac3", "6"},
		{"ac3 surround", "ac3", 6, "ac3", "6"},
		{"aac surround", "aac", 6, "aac", "6"},
		{"eac3 stereo", "eac3", 2, "eac3", "2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			returned := playback.Spec{AudioIndex: 1, AudioBitrate: 640_000, Width: 640, Height: 360, Copy: true,
				AudioEncode: c.encode, AudioEncodeChannels: c.channels}
			cmd, err := CopyCommand(context.Background(), "film.mkv", returned, "h264", -1, -1, "/out")
			if err != nil {
				t.Fatal(err)
			}
			if got := after(cmd.Args, "-c:a", 0); got != c.codec {
				t.Errorf("audio codec is %s in %v, want %s", got, cmd.Args, c.codec)
			}
			if got := after(cmd.Args, "-ac", 0); got != c.count {
				t.Errorf("audio channels are %s in %v, want %s", got, cmd.Args, c.count)
			}
			if slices.Contains(cmd.Args, "copy") && after(cmd.Args, "-c:a", 0) == "copy" {
				t.Errorf("converted sound is copied in %v", cmd.Args)
			}
		})
	}
}

// A restart cuts on the encoder's own frame grid: 1536 samples for AC-3 and
// E-AC-3, 1024 for AAC. The first packet kept is on the grid a run from the
// start makes, and the seek lands on that grid once the encoder's priming
// delay past a whole frame (256 samples for AC-3 and E-AC-3, none for AAC)
// is accounted for.
func TestARestartCutsOnTheEncodersFrameGrid(t *testing.T) {
	for _, c := range []struct {
		name  string
		frame int64
		delay int64
	}{
		{"aac", 1024, 0},
		{"eac3", 1536, 256},
	} {
		t.Run(c.name, func(t *testing.T) {
			seek, first := aacCutAt(20.0, 0, 0, c.frame, c.delay)
			if (first - first%c.frame) != first {
				t.Errorf("first kept packet %d is off a %d-sample grid", first, c.frame)
			}
			if frames := (seek*audioRate - float64(c.delay)) / float64(c.frame); float64(int64(frames)) != frames {
				t.Errorf("seek %v is not a whole number of %d-sample frames past the priming delay", seek, c.frame)
			}
		})
	}
}

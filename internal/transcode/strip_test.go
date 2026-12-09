package transcode

import (
	"context"
	"slices"
	"testing"

	playback "jellyscale/internal/spec"
)

// A copy asks ffmpeg to remove the Dolby Vision layers only when the plan says
// the client shows the HDR10 base layer of a profile 7 file.
func TestACopyStripsDolbyVisionOnlyWhenThePlanSaysSo(t *testing.T) {
	for _, strip := range []bool{false, true} {
		spec := playback.Spec{AudioIndex: -1, Copy: true, StripDolbyVision: strip}
		cmd, err := CopyCommand(context.Background(), "film.mp4", spec, "hevc", -1, -1, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(cmd.Args, "dovi_split=mode=bl"); got != strip {
			t.Errorf("strip %v: the command says it %v: %v", strip, got, cmd.Args)
		}
	}
}

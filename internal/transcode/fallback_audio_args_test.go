package transcode

import (
	"context"
	"slices"
	"testing"

	playback "jellyscale/internal/spec"
)

// From the start, an HDR or AV1 fallback with converted audio opens its audio as a restart's grid needs (a -ss);
// the SDR H.264/HEVC fallbacks keep the arguments they had. No run from the start drops audio.
func TestOnlyAnHDRFallbackHasTheAudioArgumentsOfRestartWork(t *testing.T) {
	for name, c := range map[string]struct {
		codec, transfer string
		audioCopy       string
		seekAudio       bool
	}{
		"sdr hevc, aac":          {"hevc", "", "", false},
		"sdr hevc, copied audio": {"hevc", "", "aac", false},
		"sdr av1":                {"av1", "", "", true},
		"sdr av1, copied audio":  {"av1", "", "aac", false},
		"h264 in PQ":             {"h264", playback.PQ, "", false},
		"h264, copied audio":     {"h264", "", "aac", false},
		"hdr hevc, aac":          {"hevc", playback.PQ, "", true},
		"hdr av1, aac":           {"av1", playback.HLG, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			spec := hdrFallbackSpec(smallCopy, c.codec, c.transfer)
			spec.AudioCopy = c.audioCopy
			cmd, err := RecodeCommand(context.Background(), "film.mkv", spec, c.codec, -1, -1, []float64{0, 5, 11}, -1, "/out")
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(cmd.Args, "-ss"); got != c.seekAudio {
				t.Errorf("-ss present is %v in %v", got, cmd.Args)
			}
			// A run from the start drops nothing; a drop would be a restart's.
			if slices.Contains(cmd.Args, "-bsf:a") {
				t.Errorf("a run from the start has an audio bitstream filter: %v", cmd.Args)
			}
		})
	}
}

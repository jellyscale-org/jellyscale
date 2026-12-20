package transcode

import (
	"context"
	"slices"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// -strict -2 is global: on ffmpeg 6.1 it also lets the MP4 muxer copy a Dolby
// Vision source's dvcC box into a re-encoded H.264 stream, which Chrome won't
// play (TestReencodedDolbyVisionCarriesNoDolbyVisionBox shows it with 6.1).
// FLAC and Opus go into MP4 without it from 6.1 on.
func TestNoGlobalStrictFlag(t *testing.T) {
	for _, audio := range []string{"", "opus", "flac"} {
		spec := playback.Spec{AudioIndex: 1, VideoBitrate: 1_000_000, Width: 640, Height: 360, AudioCopy: audio}
		cmd, err := Command(context.Background(), "in.mp4", spec, 0, t.TempDir(), "", nil, x264, gpuDecode{})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(cmd.Args, "-strict") {
			t.Errorf("audio copy %q: ffmpeg is given -strict: %v", audio, cmd.Args)
		}
	}
}

// The MP4 muxer writes a Dolby Vision source's dvcC or dvvC box (and hvcE, for a profile 7 source) only under
// strict=unofficial. A copy that keeps the layers asks for it in the HLS muxer's own options, which no encoder
// reads. A copy with the layers removed does not: its box would name layers the stream no longer has. A
// re-encode never does, whatever the copy it stands in for was (a fallback's spec is not stripped, so the
// strip alone does not tell it apart).
func TestOnlyACopyThatKeepsItsDolbyVisionAsksTheMuxerForItsBox(t *testing.T) {
	keeps := playback.Spec{AudioIndex: -1, Copy: true}
	converted := keeps
	converted.AudioIndex, converted.AudioBitrate = 1, 128_000
	stripped := keeps
	stripped.StripDolbyVision = true
	for _, test := range []struct {
		name  string
		spec  playback.Spec
		codec string
		want  bool
	}{
		{"hevc copy", keeps, "hevc", true},
		{"hevc copy with converted sound", converted, "hevc", true},
		{"av1 copy", keeps, "av1", true},
		{"h264 copy", keeps, "h264", false},
		{"hevc copy with the layers removed", stripped, "hevc", false},
		{"hevc fallback", smallCopy.Recoded("hevc", playback.PQ), "hevc", false},
		{"av1 fallback", smallCopy.Recoded("av1", playback.PQ), "av1", false},
		{"h264 fallback", smallCopy.Recoded("h264", playback.PQ), "h264", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var args []string
			if test.spec.Recode != "" {
				args = fallbackArgs(t, test.spec, test.codec)
			} else {
				cmd, err := CopyCommand(context.Background(), "film.mp4", test.spec, test.codec, -1, -1, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				args = cmd.Args
			}
			if got := strings.Contains(option(args, "-hls_segment_options"), "strict=unofficial"); got != test.want {
				t.Errorf("the muxer is asked for the box: %v, want %v: %v", got, test.want, args)
			}
			if slices.Contains(args, "-strict") {
				t.Errorf("ffmpeg is given -strict, which reaches the encoders too: %v", args)
			}
		})
	}
}

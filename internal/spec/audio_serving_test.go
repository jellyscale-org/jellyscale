package spec

import (
	"strings"
	"testing"
)

func TestBCP47Language(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"eng", "en"},
		{"fra", "fr"},
		{"fre", "fr"},
		{"deu", "de"},
		{"por-BR", "pt-BR"},
		{"zho-Hant", "zh-Hant"},
		{"en", "en"},
		{"und", "und"},
		{"", "und"},
		{"not-a-real-language-tag-zzz", "und"},
	}
	for _, tc := range cases {
		if got := BCP47Language(tc.in); got != tc.want {
			t.Errorf("BCP47Language(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLanguageDisplayName(t *testing.T) {
	if got := LanguageDisplayName("eng"); got != "English" {
		t.Errorf("LanguageDisplayName(eng) = %q, want English", got)
	}
	if got := LanguageDisplayName("fra"); got != "French" {
		t.Errorf("LanguageDisplayName(fra) = %q, want French", got)
	}
	if got := LanguageDisplayName("und"); got != "" {
		t.Errorf("LanguageDisplayName(und) = %q, want empty", got)
	}
	if got := LanguageDisplayName(""); got != "" {
		t.Errorf("LanguageDisplayName(\"\") = %q, want empty", got)
	}
}

func TestVideoStreamInf(t *testing.T) {
	source := Source{
		Container: "mkv",
		Streams: []Stream{
			{Index: 0, Type: "Video", Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, AverageFrameRate: 23.976, VideoRangeType: "HDR10"},
			{Index: 1, Type: "Audio", Codec: "eac3", Channels: 6, BitRate: 640_000},
		},
		Keyframes: []int64{0, 4 * ticksPerSecond},
		VideoEnd:  8 * ticksPerSecond,
	}
	videoSpec := Spec{
		Item:         "item1",
		Source:       "src1",
		ETag:         "etag1",
		AudioIndex:   -1,
		VideoBitrate: 15_000_000,
		Width:        3840,
		Height:       2160,
		Copy:         true,
	}
	got := VideoStreamInf(videoSpec, source, "ec-3", "audio-eac3", 640_000)
	for _, want := range []string{
		"BANDWIDTH=15640000",
		"AVERAGE-BANDWIDTH=15640000",
		"VIDEO-RANGE=PQ",
		`CODECS="hvc1.2.4.L153.B0,ec-3"`,
		"RESOLUTION=3840x2160",
		"FRAME-RATE=23.976",
		`AUDIO="audio-eac3"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("VideoStreamInf = %q, missing %q", got, want)
		}
	}
}

func TestMuxedOutputVersionAndHashUnchanged(t *testing.T) {
	if OutputVersion != 19 {
		t.Fatalf("OutputVersion = %d, want 19 to avoid orphaning prepared files", OutputVersion)
	}
	muxed := Spec{
		Item: "a", Source: "b", ETag: "c", AudioIndex: 1,
		VideoBitrate: 4_000_000, AudioBitrate: 192_000, Width: 1920, Height: 1080,
		Copy: true, AudioCopy: "aac",
	}
	h1 := muxed.Hash()
	videoOnly := muxed
	videoOnly.AudioIndex = -1
	videoOnly.AudioBitrate = 0
	videoOnly.AudioCopy = ""
	if videoOnly.Hash() == h1 {
		t.Fatal("video-only spec hash collided with muxed spec hash")
	}
	if videoOnly.Hash() == "" || muxed.Hash() != h1 {
		t.Fatal("spec hash is unstable")
	}
}

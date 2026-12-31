package media_test

import (
	"testing"

	"jellyscale/internal/media"
)

// A picture cropped or pillarboxed keeps its class: one side at the threshold
// is enough.
func TestSizeClass(t *testing.T) {
	for _, each := range []struct {
		width, height int
		want          string
	}{
		{7680, 4320, "4k"},
		{4096, 2160, "4k"},
		{3840, 1600, "4k"},
		{2880, 2160, "4k"},
		{3600, 1500, "4k"},
		{3599, 1999, "1080p"},
		{2560, 1440, "1080p"},
		{1920, 800, "1080p"},
		{1440, 1080, "1080p"},
		{1800, 750, "1080p"},
		{1799, 999, "720p"},
		{1280, 536, "720p"},
		{960, 720, "720p"},
		{1200, 500, "720p"},
		{1199, 679, "sd"},
		{1024, 576, "sd"},
		{720, 576, "sd"},
		{0, 0, ""},
		{1920, 0, ""},
		{0, 1080, ""},
	} {
		if got := (media.Picture{Width: each.width, Height: each.height}).SizeClass(); got != each.want {
			t.Errorf("%dx%d is %q, want %q", each.width, each.height, got, each.want)
		}
	}
}

func TestWithoutDolbyVision(t *testing.T) {
	dv := func(profile, compatibility int, transfer string, plus bool) media.Picture {
		return media.Picture{Transfer: transfer, HDR10Plus: plus,
			DolbyVision: &media.DolbyVision{Profile: profile, Compatibility: compatibility}}
	}
	for _, each := range []struct {
		name    string
		picture media.Picture
		want    string
	}{
		{"profile 5", dv(5, 0, "smpte2084", false), "none"},
		{"profile 10.0", dv(10, 0, "smpte2084", false), "none"},
		{"profile 8.0", dv(8, 0, "smpte2084", false), "none"},
		{"profile 7", dv(7, 6, "smpte2084", false), "hdr10"},
		{"profile 7 with HDR10+", dv(7, 6, "smpte2084", true), "hdr10-plus"},
		{"profile 8.1", dv(8, 1, "smpte2084", false), "hdr10"},
		{"profile 8.1 with HDR10+", dv(8, 1, "smpte2084", true), "hdr10-plus"},
		{"profile 8.2", dv(8, 2, "bt709", false), "sdr"},
		{"profile 8.4", dv(8, 4, "arib-std-b67", false), "hlg"},
		{"profile 10.1", dv(10, 1, "smpte2084", false), "hdr10"},
		{"profile 8.3 with PQ", dv(8, 3, "smpte2084", false), "hdr10"},
		{"profile 8.3 with HDR10+", dv(8, 3, "smpte2084", true), "hdr10-plus"},
		{"profile 10.3 with HLG", dv(10, 3, "arib-std-b67", false), "hlg"},
		{"a compatibility nobody defines", dv(8, 6, "smpte2084", false), "none"},
		{"no Dolby Vision", media.Picture{Transfer: "smpte2084"}, ""},
	} {
		if got := each.picture.WithoutDolbyVision(); got != each.want {
			t.Errorf("%s: %q, want %q", each.name, got, each.want)
		}
	}
}

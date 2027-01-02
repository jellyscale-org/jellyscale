package config

import (
	"strings"
	"testing"

	"jellyscale/internal/spec"
)

// The largest picture is a width and a height, and zero, which means no limit,
// where the file does not set it.
func TestTheLargestPictureIsReadAsAWidthAndHeight(t *testing.T) {
	for value, want := range map[string]spec.Box{"1920x1080": {Width: 1920, Height: 1080}, "1x1": {Width: 1, Height: 1}} {
		cfg, err := readWith(t, "playback.maxPicture = "+value)
		if err != nil || cfg.PlaybackMaxPicture != want {
			t.Errorf("%s: %v (%v), want %v", value, cfg.PlaybackMaxPicture, err, want)
		}
	}
	if cfg, err := readWith(t); err != nil || cfg.PlaybackMaxPicture != (spec.Box{}) {
		t.Errorf("unset: %v (%v), want no limit", cfg.PlaybackMaxPicture, err)
	}
}

// A value that is no size stops the role at start, naming the setting, its line
// and what it must be.
func TestABadLargestPictureIsRefused(t *testing.T) {
	for _, value := range []string{"1080p", "1920", "1920x", "x1080", "0x1080", "1920x0", "-1x1080", "1920X1080", "1920 x 1080", "1.5x2", "1920x1080x1", "2147483648x1080"} {
		_, err := readWith(t, "playback.maxPicture = "+value)
		if err == nil || !strings.Contains(err.Error(), "Not started: setting playback.maxPicture at line 10") ||
			!strings.Contains(err.Error(), "WIDTHxHEIGHT") {
			t.Errorf("%q: %v", value, err)
		}
	}
}

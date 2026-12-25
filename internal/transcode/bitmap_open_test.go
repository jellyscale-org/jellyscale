package transcode

import (
	"testing"

	"jellyscale/internal/media"
	"jellyscale/internal/subtitles"
)

func TestBitmapAskWindow(t *testing.T) {
	ticks := func(ms int64) int64 { return ms * (ticksPerSecond / 1000) }
	longFilm := media.Source{RunTimeTicks: ticks(24 * subtitles.BitmapWindowMs)}

	for _, tc := range []struct {
		name       string
		source     media.Source
		positionMs int64
		want       int
	}{
		{"zero length film", media.Source{}, 600_000, -1},
		{"single window film", media.Source{RunTimeTicks: ticks(120_000)}, 90_000, -1},
		{"start of film", longFilm, 0, -1},
		{"still in window 0", longFilm, subtitles.BitmapWindowMs - 1, -1},
		{"exactly window 1", longFilm, subtitles.BitmapWindowMs, 1},
		{"40 minutes watched from zero", longFilm, 40 * 60_000, 8},
		{"mid-film window 18", longFilm, 5_403_547, 18},
		{"past end clamps to last window", longFilm, 99 * subtitles.BitmapWindowMs, 23},
		{"before startMs clamps to window 0", media.Source{RunTimeTicks: longFilm.RunTimeTicks, StartMs: 5_000}, 1_000, -1},
		{"positive startMs shifts cue clock", media.Source{RunTimeTicks: longFilm.RunTimeTicks, StartMs: 2_000}, 301_999, -1},
		{"positive startMs crosses window 1", media.Source{RunTimeTicks: longFilm.RunTimeTicks, StartMs: 2_000}, 302_000, 1},
		{"negative startMs shifts cue clock", media.Source{RunTimeTicks: longFilm.RunTimeTicks, StartMs: -1_000}, 299_000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := bitmapAskWindow(tc.source, tc.positionMs); got != tc.want {
				t.Errorf("bitmapAskWindow(%+v, %d) = %d, want %d", tc.source, tc.positionMs, got, tc.want)
			}
		})
	}
}

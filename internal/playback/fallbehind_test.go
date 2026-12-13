package playback

import "testing"

// A report ends a playback when its sample meets the end's threshold (under
// 20 s ahead, over 12 s short), as it always has. A report is warned when its
// sample, projected one report interval ahead at the rate the film was made over
// its span, meets that threshold; every sample that ends is warned too.
func TestAFallingBehindWarningForecastsTheEndAReportIntervalAhead(t *testing.T) {
	cases := []struct {
		name                         string
		aheadMs, acrossMs, shortfall int64
		warns, ends                  bool
	}{
		// A pair made at 0.4x: at 20 s still within the slack, at 30 s past it.
		{"slow pair at 20 s is warned", 12_000, 8_500, 11_500, true, false},
		{"slow pair at 30 s ends", 6_000, 12_000, 18_000, true, true},
		// 24 s made, then nothing: the first judged report, at 20 s, ends it at
		// once, though no report warned before it.
		{"a buffer of 24 s with nothing more made ends at 20 s", 4_000, 0, 20_000, true, true},
		{"a film keeping up is not warned", 15_000, 19_000, 1_000, false, false},
		{"a film made faster than watched projects no gain", 19_000, 30_000, -10_000, false, false},
		{"nothing made, the window and part of an interval ahead", 25_000, 0, 20_000, true, false},
		{"nothing made, an interval more than the window ahead", 30_000, 0, 20_000, false, false},
		{"a made frontier gone back projects no worse than nothing made", 31_000, -5_000, 25_000, false, false},
		// Projected to 19,999.52 ms ahead and 12,000.48 ms short: under and over, untruncated.
		{"a projection just past the threshold", 20_000, 249_988_000, 12_000, true, false},
		{"caught up after a warning", 6_000, 60_000, 0, false, false},
		{"not judged this report", 4_000, 0, 0, false, false},
	}
	for _, each := range cases {
		sample := madeSample{aheadMs: each.aheadMs, acrossMs: each.acrossMs, shortfallMs: each.shortfall}
		if got := sample.endsSoon(); got != each.warns {
			t.Errorf("%s: warns %v, want %v", each.name, got, each.warns)
		}
		if got := sample.fell(); got != each.ends {
			t.Errorf("%s: ends %v, want %v", each.name, got, each.ends)
		}
	}
}

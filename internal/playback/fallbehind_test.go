package playback

import (
	"testing"
	"time"

	"jellyscale/internal/spec"
)

// A report ends a playback when its sample meets the end's threshold (under one
// piece ahead, over 12 s short). A report is warned when its sample, projected
// one report interval ahead at the rate the film was made over its span, meets
// that threshold; every sample that ends is warned too.
func TestAFallingBehindWarningForecastsTheEndAReportIntervalAhead(t *testing.T) {
	cases := []struct {
		name                         string
		aheadMs, acrossMs, shortfall int64
		warns, ends                  bool
	}{
		// A pair made at 0.4x: at 20 s still within the slack, at 30 s past it.
		{"slow pair at 20 s is warned", 8_000, 8_500, 11_500, true, false},
		{"slow pair at 30 s with its film spent ends", 2_000, 12_000, 18_000, true, true},
		{"slow pair at 30 s with a piece and more ahead plays on", 6_000, 12_000, 18_000, true, false},
		// 24 s made, then nothing: the viewer has 4 s at the first judged report, at
		// 20 s, which it plays out, and none at the next, which ends it.
		{"a buffer of 24 s with nothing more made is warned at 20 s", 4_000, 0, 20_000, true, false},
		{"a buffer of 24 s with nothing more made ends once spent", 0, 0, 30_000, true, true},
		{"a viewer with film ahead is not ended however far behind the film is", 60_000, 0, 60_000, false, false},
		{"a film keeping up is not warned", 15_000, 19_000, 1_000, false, false},
		{"a film made faster than watched projects no gain", 19_000, 30_000, -10_000, false, false},
		{"nothing made, an interval and part of a piece ahead", 13_000, 0, 20_000, true, false},
		{"nothing made, an interval and a piece ahead", 14_000, 0, 20_000, false, false},
		{"a made frontier gone back projects no worse than nothing made", 14_000, -5_000, 25_000, false, false},
		// Projected to 3,999.52 ms ahead and 12,000.48 ms short: under and over, untruncated.
		{"a projection just past the threshold", 4_000, 249_988_000, 12_000, true, false},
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

// timeline is a conversion and the viewer it feeds, on a virtual clock in
// milliseconds. Nothing in it reads the time, so every run is the same.
type timeline struct {
	rate   float64    // Film made per second of clock while the conversion makes film.
	leadMs int64      // Film made before the clock starts.
	dips   [][2]int64 // Where the conversion makes nothing: the clock it stops at, and for how long.
}

// madeAt is the film made by the clock: whole pieces, as the made location holds them.
func (line timeline) madeAt(clock int64) int64 {
	making := clock
	for _, dip := range line.dips {
		making -= min(max(clock-dip[0], 0), dip[1])
	}
	piece := int64(spec.SegmentSeconds * 1000)
	return line.leadMs + int64(float64(making)*line.rate)/piece*piece
}

// played is how a timeline went: the clock of the report that ended its
// playback (0 when none did), what that report found, whether the report before
// it forecast the end, and how long the viewer waited for film.
type played struct {
	endedAt  time.Duration
	ended    madeSample
	forecast bool
	waitedMs int64
}

// play runs the timeline for an hour. The viewer plays at real time while film
// is made ahead and waits at the made frontier when none is, and reports every
// ReportEvery: the first report anchors the span, and each later one is judged
// by the rule Report applies.
func (line timeline) play() played {
	const step, horizon = 100, 3_600_000
	var out played
	var position, anchorMs, anchorAt int64
	for clock := int64(step); clock <= horizon; clock += step {
		made := line.madeAt(clock)
		moved := min(step, made-position)
		position += moved
		out.waitedMs += step - moved
		if clock%ReportEvery.Milliseconds() != 0 {
			continue
		}
		sample := madeSample{valid: true, madeMs: made, aheadMs: made - position}
		if clock == ReportEvery.Milliseconds() {
			anchorMs, anchorAt = made, clock
			continue
		}
		fell := sample.judge(anchorMs, time.Duration(clock-anchorAt)*time.Millisecond)
		if sample.write {
			anchorMs, anchorAt = made, clock
		}
		if fell {
			out.endedAt, out.ended = time.Duration(clock)*time.Millisecond, sample
			return out
		}
		out.forecast = sample.endsSoon()
	}
	return out
}

// A viewer is ended when the film made ahead of it is spent and the conversion
// is over three pieces short of real time, never while it has film ahead: a
// conversion below real time plays for as long as the film made ahead holds, one
// at real time or better never ends, and a dip the film ahead or the slack
// covers does not end it. Each case is a conversion and a viewer on a virtual
// clock, reporting as a player does.
func TestAConversionBelowRealTimeEndsOnlyOnceTheFilmMadeAheadIsSpent(t *testing.T) {
	for _, each := range []struct {
		name     string
		line     timeline
		endsAt   time.Duration // The clock of the report that ends the playback; 0 when none does.
		forecast bool          // The report before it forecast the end.
		unwaited bool          // The viewer never waited for film.
	}{
		// 0.86x loses 1.4 s of every 10: 40 s ahead lasts 250 s, a minute 390 s.
		{"0.86x with 40 s made ahead plays until it is spent", timeline{rate: 0.86, leadMs: 40_000}, 250 * time.Second, true, true},
		{"0.86x with a minute made ahead plays until it is spent", timeline{rate: 0.86, leadMs: 60_000}, 390 * time.Second, true, true},
		// With nothing ahead the viewer waits a little for each piece, and is ended
		// once the film is over three pieces short.
		{"0.86x with nothing made ahead ends once over three pieces are lost", timeline{rate: 0.86}, 100 * time.Second, true, false},
		{"1.0x with nothing made ahead never ends", timeline{rate: 1}, 0, false, false},
		{"1.0x with a piece made ahead never ends", timeline{rate: 1, leadMs: 4_000}, 0, false, true},
		{"1.2x with nothing made ahead never ends", timeline{rate: 1.2}, 0, false, false},
		// A dip at the made frontier makes the viewer wait, and ends nobody under the slack.
		{"a dip of two pieces at the made frontier does not end it", timeline{rate: 1, dips: [][2]int64{{60_000, 8_000}}}, 0, false, false},
		{"a conversion recovering from a dip of 10 s at 1.1x does not end", timeline{rate: 1.1, dips: [][2]int64{{40_000, 10_000}}}, 0, false, false},
		// Film made ahead covers even a dip over the slack.
		{"30 s made ahead covers a dip of 20 s", timeline{rate: 1, leadMs: 30_000, dips: [][2]int64{{100_000, 20_000}}}, 0, false, true},
		// A stall past the slack with nothing made ahead is starving the viewer.
		{"a stall of 30 s with nothing made ahead ends", timeline{rate: 1, dips: [][2]int64{{100_000, 30_000}}}, 120 * time.Second, false, false},
	} {
		out := each.line.play()
		if out.endedAt != each.endsAt {
			t.Errorf("%s: ended at %v, want %v", each.name, out.endedAt, each.endsAt)
			continue
		}
		if out.endedAt != 0 && out.ended.aheadMs >= filmSpentMs {
			t.Errorf("%s: ended with %d ms of film ahead", each.name, out.ended.aheadMs)
		}
		if out.forecast != each.forecast {
			t.Errorf("%s: the report before the end forecast it %v, want %v", each.name, out.forecast, each.forecast)
		}
		if each.unwaited && out.waitedMs != 0 {
			t.Errorf("%s: the viewer waited %d ms for film, want none", each.name, out.waitedMs)
		}
	}
}

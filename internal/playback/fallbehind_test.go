package playback

import (
	"testing"
	"time"

	"jellyscale/internal/spec"
)

// A report ends a playback when its sample meets the end's threshold (under one
// piece ahead, over 12 s short) once an earlier report found the film spent. A
// report is warned when its sample, projected one report interval ahead at the
// rate the film was made over its span, meets that threshold; every sample that
// ends is warned too.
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
		sample := madeSample{aheadMs: each.aheadMs, acrossMs: each.acrossMs, shortfallMs: each.shortfall, lostMs: pieceMs}
		if got := sample.endsSoon(); got != each.warns {
			t.Errorf("%s: warns %v, want %v", each.name, got, each.warns)
		}
		if got := sample.fell(); got != each.ends {
			t.Errorf("%s: ends %v, want %v", each.name, got, each.ends)
		}
	}
}

// An end needs a report that found the film spent before it: the film ahead
// spent, a whole piece lost since, and production over the slack short. Without
// all three a viewer plays on.
func TestAnEndNeedsAnEarlierReportThatFoundTheFilmSpent(t *testing.T) {
	spent := madeSample{aheadMs: 2_000, acrossMs: 12_000, shortfallMs: 18_000, lostMs: pieceMs}
	for _, each := range []struct {
		name   string
		sample func(madeSample) madeSample
		ends   bool
	}{
		{"film spent, a piece lost since an earlier report found it so, and behind", func(s madeSample) madeSample { return s }, true},
		{"the first report that finds the film spent", func(s madeSample) madeSample { s.lostMs = 0; return s }, false},
		{"less than a piece lost since", func(s madeSample) madeSample { s.lostMs = pieceMs - 1; return s }, false},
		{"film made again since", func(s madeSample) madeSample { s.lostMs = -6_000; return s }, false},
		{"a piece ahead again", func(s madeSample) madeSample { s.aheadMs = pieceMs; return s }, false},
		{"within the slack of real time", func(s madeSample) madeSample { s.shortfallMs = madeSlackMs; return s }, false},
	} {
		if got := each.sample(spent).fell(); got != each.ends {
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

// shifted is the timeline with every dip starting later by phase ms, so a dip
// meets the reports and the pieces at each alignment.
func (line timeline) shifted(phase int64) timeline {
	dips := make([][2]int64, len(line.dips))
	for i, dip := range line.dips {
		dips[i] = [2]int64{dip[0] + phase, dip[1]}
	}
	line.dips = dips
	return line
}

// phases are the alignments a timeline's dips are run at: one per second of a
// report interval, so a dip meets every offset to the reports.
func (line timeline) phases() []int64 {
	if len(line.dips) == 0 {
		return []int64{0}
	}
	var phases []int64
	for phase := int64(0); phase < ReportEvery.Milliseconds(); phase += 1_000 {
		phases = append(phases, phase)
	}
	return phases
}

// dipsEnd is the clock the last dip ends at.
func (line timeline) dipsEnd() time.Duration {
	var end int64
	for _, dip := range line.dips {
		end = max(end, dip[0]+dip[1])
	}
	return time.Duration(end) * time.Millisecond
}

// played is how a timeline went: the clock of the report that ended its
// playback (0 when none did), what that report found, whether the report before
// it forecast the end, how many reports forecast one and the clock of the last,
// the clock of the last report that found the conversion over the slack behind
// (the warning mark stays until a report finds it within), and how long the
// viewer waited for film.
type played struct {
	endedAt    time.Duration
	ended      madeSample
	forecast   bool
	forecasts  int
	forecastAt time.Duration
	markedAt   time.Duration
	waitedMs   int64
}

// play runs the timeline for an hour. The viewer plays at real time while film
// is made ahead and waits at the made frontier when none is, and reports every
// ReportEvery: the first report anchors the span, and each later one is judged
// by the rule Report applies and leaves the span it writes.
func (line timeline) play() played {
	const step, horizon = 100, 3_600_000
	epoch := time.Unix(0, 0)
	var out played
	var position int64
	var row *span
	for clock := int64(step); clock <= horizon; clock += step {
		made := line.madeAt(clock)
		moved := min(step, made-position)
		position += moved
		out.waitedMs += step - moved
		if clock%ReportEvery.Milliseconds() != 0 {
			continue
		}
		sample := madeSample{valid: true, madeMs: made, at: epoch.Add(time.Duration(clock) * time.Millisecond), aheadMs: made - position}
		if row == nil {
			sample.restart()
			row = &sample.span
			continue
		}
		fell := sample.judge(*row)
		if sample.write {
			row = &sample.span
		}
		if fell {
			out.endedAt, out.ended = time.Duration(clock)*time.Millisecond, sample
			return out
		}
		out.forecast = sample.endsSoon()
		if out.forecast {
			out.forecasts++
			out.forecastAt = time.Duration(clock) * time.Millisecond
		}
		if sample.shortfallMs > madeSlackMs {
			out.markedAt = time.Duration(clock) * time.Millisecond
		}
	}
	return out
}

// A viewer is ended when the film made ahead of it is spent and the conversion
// is over three pieces short of real time and has lost a piece since a report
// found the film spent: it plays for as long as the film made ahead holds, then
// is ended by the second report that finds none. Each case is a conversion and a
// viewer on a virtual clock, reporting as a player does, and every dip is run at
// ten alignments to the reports.
func TestAConversionBelowRealTimeEndsOnlyOnceTheFilmMadeAheadIsSpent(t *testing.T) {
	for _, each := range []struct {
		name     string
		line     timeline
		endsAt   time.Duration // The clock of the report that ends the playback at the first alignment.
		forecast bool          // The report before it forecast the end, at the first alignment.
	}{
		// 0.86x loses 1.4 s of every 10: 40 s ahead lasts about 290 s, a minute 430 s.
		{"0.86x with 40 s made ahead plays until it is spent", timeline{rate: 0.86, leadMs: 40_000}, 290 * time.Second, true},
		{"0.86x with a minute made ahead plays until it is spent", timeline{rate: 0.86, leadMs: 60_000}, 430 * time.Second, true},
		// With nothing ahead the viewer waits a little for each piece, and is ended
		// once the film is over three pieces short.
		{"0.86x with nothing made ahead ends once over three pieces are lost", timeline{rate: 0.86}, 100 * time.Second, true},
		{"half of real time with nothing made ahead ends within a minute", timeline{rate: 0.5}, 50 * time.Second, true},
		{"a quarter of real time with nothing made ahead ends within a minute", timeline{rate: 0.25}, 40 * time.Second, true},
		// A stall past the slack with nothing made ahead is starving the viewer, and
		// the report after the one that finds the film spent ends it.
		{"a stall of 30 s with nothing made ahead ends", timeline{rate: 1, dips: [][2]int64{{100_000, 30_000}}}, 120 * time.Second, false},
		// The recovery window that closes at 90 s starts the span afresh where it began,
		// not at 90 s, so a stall that follows is judged by the next report.
		{"a stall of 20 s just after a recovery window closed ends", timeline{rate: 1, dips: [][2]int64{{91_000, 20_000}}}, 110 * time.Second, false},
		{"film made ahead that is spent by a stall of 40 s ends", timeline{rate: 1, leadMs: 30_000, dips: [][2]int64{{100_000, 40_000}}}, 140 * time.Second, true},
		{"a conversion that stops with a minute made ahead ends once it is spent", timeline{rate: 1, leadMs: 60_000, dips: [][2]int64{{100_000, 3_600_000}}}, 170 * time.Second, true},
	} {
		for _, phase := range each.line.phases() {
			out := each.line.shifted(phase).play()
			if out.endedAt == 0 || (phase == 0 && out.endedAt != each.endsAt) {
				t.Errorf("%s, dips %d ms later: ended at %v, want %v", each.name, phase, out.endedAt, each.endsAt)
				continue
			}
			if out.ended.aheadMs >= filmSpentMs {
				t.Errorf("%s, dips %d ms later: ended with %d ms of film ahead", each.name, phase, out.ended.aheadMs)
			}
			if phase == 0 && out.forecast != each.forecast {
				t.Errorf("%s: the report before the end forecast it %v, want %v", each.name, out.forecast, each.forecast)
			}
			// What the viewer waits for film after its made film is spent is the
			// report that finds it so and the report that confirms it.
			if each.line.leadMs > 0 && out.waitedMs > 2*ReportEvery.Milliseconds() {
				t.Errorf("%s, dips %d ms later: the viewer waited %d ms for film before the end", each.name, phase, out.waitedMs)
			}
		}
	}
}

// A conversion at real time or better, or a dip that recovers, never ends a
// viewer, however long the playback and however many dips: the film made is whole
// pieces, so one at real time loses under one piece over any window, and each
// dip the conversion recovers from is forgiven once a recovery window shows it.
// Every dip is run at ten alignments to the reports.
func TestAConversionThatKeepsUpOrRecoversNeverEndsItsViewer(t *testing.T) {
	for _, each := range []struct {
		name     string
		line     timeline
		unwaited bool // The film made ahead covers the viewer throughout.
	}{
		{"1.0x with nothing made ahead", timeline{rate: 1}, false},
		{"1.0x with a piece made ahead", timeline{rate: 1, leadMs: 4_000}, true},
		{"1.2x with nothing made ahead", timeline{rate: 1.2}, false},
		// A conversion a hair under real time loses only what whole pieces round off
		// for the first minutes, and the film it falls behind by is not a starved
		// viewer: it is never ended however long the playback.
		{"0.99x with nothing made ahead", timeline{rate: 0.99}, false},
		{"0.99x with 20 s made ahead", timeline{rate: 0.99, leadMs: 20_000}, false},
		{"0.995x with 20 s made ahead", timeline{rate: 0.995, leadMs: 20_000}, false},
		// A dip at the made frontier makes the viewer wait, and ends nobody under the slack.
		{"a dip of two pieces at the made frontier", timeline{rate: 1, dips: [][2]int64{{60_000, 8_000}}}, false},
		{"a conversion recovering from a dip of 10 s at 1.1x", timeline{rate: 1.1, dips: [][2]int64{{40_000, 10_000}}}, false},
		// Dips that recovered do not add up, however many come: each is a short dip
		// at the made frontier a conversion at real time recovers from.
		{"two dips of 7 s two minutes apart", timeline{rate: 1, dips: [][2]int64{{60_000, 7_000}, {180_000, 7_000}}}, false},
		{"two dips of 7 s half an hour apart", timeline{rate: 1, dips: [][2]int64{{60_000, 7_000}, {1_860_000, 7_000}}}, false},
		{"three dips of 5 s twenty minutes apart", timeline{rate: 1, dips: [][2]int64{{60_000, 5_000}, {1_260_000, 5_000}, {2_460_000, 5_000}}}, false},
		{"a dip of 6 s every five minutes", timeline{rate: 1, dips: [][2]int64{{60_000, 6_000}, {360_000, 6_000}, {660_000, 6_000}, {960_000, 6_000}, {1_260_000, 6_000}, {1_560_000, 6_000}, {1_860_000, 6_000}}}, false},
		// Film made ahead covers even a dip over the slack: the viewer never waits,
		// though the dip leaves it under a piece ahead at the reports after it.
		{"30 s made ahead covers a dip of 20 s", timeline{rate: 1, leadMs: 30_000, dips: [][2]int64{{100_000, 20_000}}}, true},
		{"30 s made ahead covers a dip of 26 s", timeline{rate: 1, leadMs: 30_000, dips: [][2]int64{{100_000, 26_000}}}, true},
		// Film made ahead that a dip all but spends, so the viewer waits a second.
		{"30 s made ahead and a dip of 27 s", timeline{rate: 1, leadMs: 30_000, dips: [][2]int64{{100_000, 27_000}}}, false},
		{"20 s made ahead and a dip of 14 s", timeline{rate: 1, leadMs: 20_000, dips: [][2]int64{{100_000, 14_000}}}, true},
		{"24 s made ahead and a dip of 16 s", timeline{rate: 1, leadMs: 24_000, dips: [][2]int64{{100_000, 16_000}}}, true},
		{"a dip of 7 s at the made frontier", timeline{rate: 1, dips: [][2]int64{{100_000, 7_000}}}, false},
		{"a dip of 10 s at the made frontier", timeline{rate: 1, dips: [][2]int64{{100_000, 10_000}}}, false},
	} {
		for _, phase := range each.line.phases() {
			out := each.line.shifted(phase).play()
			if out.endedAt != 0 {
				t.Errorf("%s, dips %d ms later: the playback ended at %v", each.name, phase, out.endedAt)
				continue
			}
			if each.unwaited && out.waitedMs != 0 {
				t.Errorf("%s, dips %d ms later: the viewer waited %d ms for film, want none", each.name, phase, out.waitedMs)
			}
			// Once a recovery window and the one before it have gone by after the
			// last dip, the report finds the conversion within the slack, which
			// clears the warning mark, and forecasts no end.
			if len(each.line.dips) == 0 {
				continue
			}
			settled := each.line.shifted(phase).dipsEnd() + 2*recoveryWindow + ReportEvery
			if out.markedAt > settled {
				t.Errorf("%s, dips %d ms later: a report at %v still found the conversion over the slack behind, after %v", each.name, phase, out.markedAt, settled)
			}
			if out.forecastAt > settled {
				t.Errorf("%s, dips %d ms later: a report at %v still forecast an end, after %v", each.name, phase, out.forecastAt, settled)
			}
		}
	}
}

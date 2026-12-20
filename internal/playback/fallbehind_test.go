package playback

import (
	"testing"
	"time"
)

// A warning stands once two pieces of film are lost to real time over a judged
// span: a piece for a conversion's start, which takes its time, and the piece a
// conversion at real time never loses. Once raised it holds until less than a
// piece is lost, so a dip that recovers clears it and a loss hovering at the
// threshold does not raise it again and again. A span not judged yet warns of
// nothing, and clears a warning an earlier span raised.
func TestAWarningStandsFromTwoLostPiecesAndClearsBelowOne(t *testing.T) {
	for _, each := range []struct {
		name        string
		spanned     bool
		shortfallMs int64
		warned      bool // A warning stood at the report before.
		stands      bool
	}{
		{"just under two pieces lost", true, 2*pieceMs - 1, false, false},
		{"two pieces lost", true, 2 * pieceMs, false, true},
		{"far behind", true, 60_000, false, true},
		{"a warning holds under two pieces", true, 2*pieceMs - 1, true, true},
		{"a warning holds at a piece", true, pieceMs, true, true},
		{"a warning clears under a piece", true, pieceMs - 1, true, false},
		{"a warning clears once production is ahead of real time", true, -6_000, true, false},
		{"a span not judged yet", false, 60_000, false, false},
		{"a span not judged yet clears a warning", false, 60_000, true, false},
	} {
		sample := madeSample{spanned: each.spanned, shortfallMs: each.shortfallMs}
		if got := sample.warns(each.warned); got != each.stands {
			t.Errorf("%s: a warning stands %v, want %v", each.name, got, each.stands)
		}
	}
}

// Where film is stored just past the made frontier, which steps over it where its
// own film reaches it, the frontier reads short of real time by as much as two
// workers that together hold it fall behind between two steps. A report that finds
// it so warns only past the slack an end takes, or where the film ahead is spent
// by the next report and the end is then forecast, so a warning is never later than
// the report before an end, and holds once raised as any does.
func TestAWarningOfFilmMadeInStepsWaitsForTheSlackOrTheForecastOfAnEnd(t *testing.T) {
	const ample = 40_000 // Film ahead that outlasts the next report.
	for _, each := range []struct {
		name                           string
		aheadMs, acrossMs, shortfallMs int64
		warned                         bool
		stands                         bool
	}{
		{"two pieces lost", ample, 12_000, 2 * pieceMs, false, false},
		{"at the slack", ample, 12_000, madeSlackMs, false, false},
		{"over the slack", ample, 12_000, madeSlackMs + 1, false, true},
		{"a warning holds at the slack", ample, 12_000, madeSlackMs, true, true},
		{"a warning holds at a piece", ample, 12_000, pieceMs, true, true},
		{"a warning clears under a piece", ample, 12_000, pieceMs - 1, true, false},
		{"film ahead spent by the next report, the end forecast", 2_000, 20_000, 10_000, false, true},
		{"film ahead spent by the next report, the end not forecast", 2_000, 24_000, 6_000, false, false},
		{"the end forecast, film ahead outlasting the next report", ample, 20_000, 10_000, false, false},
	} {
		sample := madeSample{spanned: true, stepped: true, aheadMs: each.aheadMs, acrossMs: each.acrossMs, shortfallMs: each.shortfallMs}
		if got := sample.warns(each.warned); got != each.stands {
			t.Errorf("%s: a warning stands %v, want %v", each.name, got, each.stands)
		}
	}
	over := madeSample{spanned: true, stepped: true, aheadMs: 2_000, lostMs: pieceMs, shortfallMs: madeSlackMs + 1}
	if !over.fell() || !over.warns(false) {
		t.Errorf("a stepped report over the slack with its film spent ends %v and warns %v, want it to warn when it ends", over.fell(), over.warns(false))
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

// A report judges the span its row keeps unless it begins one afresh: the first
// report, a pause, a seek by more than the window, and a made frontier below the
// one the span began at. A viewer who seeks back within the window into film that
// was never made reads a frontier below the span's anchor, so what was made since
// would count as less than none and the whole way back as film lost.
func TestAReportBeginsASpanAfreshWhenTheViewerMovedOrTheFilmMadeFellBack(t *testing.T) {
	row := &span{since: anchor{madeMs: 60_000}}
	for _, each := range []struct {
		name    string
		row     *span
		paused  bool
		movedMs int64
		madeMs  int64
		starts  bool
	}{
		{"the first report", nil, false, 0, 60_000, true},
		{"a report that plays on", row, false, 10_000, 70_000, false},
		{"a report of a viewer who paused", row, true, 0, 70_000, true},
		{"a seek of the window", row, false, fallBehindWindow.Milliseconds(), 70_000, false},
		{"a seek by more than the window", row, false, fallBehindWindow.Milliseconds() + 1, 70_000, true},
		{"a frontier where the span began", row, false, 0, 60_000, false},
		{"a seek back within the window into film not made", row, false, 15_000, 45_000, true},
		{"a frontier a piece below where the span began", row, false, 0, 56_000, true},
	} {
		sample := madeSample{madeMs: each.madeMs}
		if got := sample.starts(each.row, each.paused, each.movedMs); got != each.starts {
			t.Errorf("%s: begins a span afresh %v, want %v", each.name, got, each.starts)
		}
	}
}

// timeline is a conversion and the viewer it feeds, on a virtual clock in
// milliseconds. Nothing in it reads the time, so every run is the same.
type timeline struct {
	rate   float64    // Film made per second of clock while the conversion makes film.
	leadMs int64      // Film made before the clock starts.
	dips   [][2]int64 // Where the conversion makes nothing: the clock it stops at, and for how long.
	// chunkMs, when set, makes the conversion a shared pair: two makers each at rate,
	// one on a chunk of this many ms and the other on the chunk after it. The made
	// frontier follows the first, then jumps a chunk where the first ends and meets
	// the second's.
	chunkMs int64
}

// madeBy is the film one maker has made by the clock, in the chunks it has
// started: the time it spent making, at its rate.
func (line timeline) madeBy(clock int64) int64 {
	making := clock
	for _, dip := range line.dips {
		making -= min(max(clock-dip[0], 0), dip[1])
	}
	return int64(float64(making) * line.rate)
}

// madeAt is the film made by the clock: whole pieces, as the made location holds them.
func (line timeline) madeAt(clock int64) int64 {
	made := line.madeBy(clock)
	if line.chunkMs > 0 {
		made += made / line.chunkMs * line.chunkMs
	}
	return line.leadMs + made/pieceMs*pieceMs
}

// steppedAt says the second maker's film is stored past the frontier at the clock:
// it has made a piece of its chunk, and the frontier is yet to reach it.
func (line timeline) steppedAt(clock int64) bool {
	return line.chunkMs > 0 && line.madeBy(clock)%line.chunkMs >= pieceMs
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
// playback (0 when none did) and what that report found, the clock of the first
// report a warning stood at, how many warnings were raised, the clock of the last
// report one stood at (it stands until a report finds the conversion within a
// piece of real time), and how long the viewer waited for film.
type played struct {
	endedAt    time.Duration
	ended      madeSample
	warnedAt   time.Duration
	warnings   int
	standingAt time.Duration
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
	var warned bool
	for clock := int64(step); clock <= horizon; clock += step {
		made := line.madeAt(clock)
		moved := min(step, made-position)
		position += moved
		out.waitedMs += step - moved
		if clock%ReportEvery.Milliseconds() != 0 {
			continue
		}
		at := time.Duration(clock) * time.Millisecond
		sample := madeSample{valid: true, madeMs: made, at: epoch.Add(at), aheadMs: made - position, stepped: line.steppedAt(clock)}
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
			out.endedAt, out.ended = at, sample
			return out
		}
		standing := sample.warns(warned)
		if standing {
			if !warned {
				out.warnings++
			}
			if out.warnedAt == 0 {
				out.warnedAt = at
			}
			out.standingAt = at
		}
		warned = standing
	}
	return out
}

// A viewer is ended when the film made ahead of it is spent and the conversion
// is over three pieces short of real time and has lost a piece since a report
// found the film spent: it plays for as long as the film made ahead holds, then
// is ended by the second report that finds none. A conversion that falls behind
// steadily is warned long before: at the first report that finds two pieces lost,
// however much film is made ahead. A stall may come between two reports too fast
// to be warned before the report that ends it, which warns itself. Each case is a
// conversion and a viewer on a virtual clock, reporting as a player does, and
// every dip is run at ten alignments to the reports.
func TestAConversionBelowRealTimeEndsOnlyOnceTheFilmMadeAheadIsSpent(t *testing.T) {
	for _, each := range []struct {
		name     string
		line     timeline
		endsAt   time.Duration // The clock of the report that ends the playback at the first alignment.
		warnedAt time.Duration // The clock of the first report that warns, at the first alignment.
	}{
		// 0.86x loses 1.4 s of every 10: 40 s ahead lasts about 290 s, a minute 430 s.
		{"0.86x with 40 s made ahead plays until it is spent", timeline{rate: 0.86, leadMs: 40_000}, 290 * time.Second, 50 * time.Second},
		{"0.86x with a minute made ahead plays until it is spent", timeline{rate: 0.86, leadMs: 60_000}, 430 * time.Second, 50 * time.Second},
		// With nothing ahead the viewer waits a little for each piece, and is ended
		// once the film is over three pieces short.
		{"0.86x with nothing made ahead ends once over three pieces are lost", timeline{rate: 0.86}, 100 * time.Second, 50 * time.Second},
		{"half of real time with nothing made ahead ends within a minute", timeline{rate: 0.5}, 50 * time.Second, 30 * time.Second},
		{"a quarter of real time with nothing made ahead ends within a minute", timeline{rate: 0.25}, 40 * time.Second, 30 * time.Second},
		// A stall past the slack with nothing made ahead is starving the viewer, and
		// the report after the one that finds the film spent ends it.
		{"a stall of 30 s with nothing made ahead ends", timeline{rate: 1, dips: [][2]int64{{100_000, 30_000}}}, 120 * time.Second, 110 * time.Second},
		// The recovery window that closes at 90 s starts the span afresh where it began,
		// not at 90 s, so a stall that follows is judged by the next report.
		{"a stall of 20 s just after a recovery window closed ends", timeline{rate: 1, dips: [][2]int64{{91_000, 20_000}}}, 110 * time.Second, 100 * time.Second},
		{"film made ahead that is spent by a stall of 40 s ends", timeline{rate: 1, leadMs: 30_000, dips: [][2]int64{{100_000, 40_000}}}, 140 * time.Second, 110 * time.Second},
		{"a conversion that stops with a minute made ahead ends once it is spent", timeline{rate: 1, leadMs: 60_000, dips: [][2]int64{{100_000, 3_600_000}}}, 170 * time.Second, 110 * time.Second},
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
			// Every end is warned by the ending report itself, and a steady one, from before it.
			if steady := len(each.line.dips) == 0; steady && (out.warnedAt == 0 || out.warnedAt >= out.endedAt || out.standingAt != out.endedAt-ReportEvery) {
				t.Errorf("%s: warned from %v to %v, want a warning from before the end at %v to the report before it",
					each.name, out.warnedAt, out.standingAt, out.endedAt)
			}
			if phase == 0 && out.warnedAt != each.warnedAt {
				t.Errorf("%s: first warned at %v, want %v", each.name, out.warnedAt, each.warnedAt)
			}
			if !out.ended.warns(false) {
				t.Errorf("%s, dips %d ms later: the ending report found %d ms short, which warns no one", each.name, phase, out.ended.shortfallMs)
			}
			// What the viewer waits for film after its made film is spent is the
			// report that finds it so and the report that confirms it.
			if each.line.leadMs > 0 && out.waitedMs > 2*ReportEvery.Milliseconds() {
				t.Errorf("%s, dips %d ms later: the viewer waited %d ms for film before the end", each.name, phase, out.waitedMs)
			}
		}
	}
}

// A conversion under real time is warned within a few reports of the first,
// whatever film it has made ahead of the viewer and wherever its pieces fall
// among the reports. The first judged report is 20 s on and a frontier is whole
// pieces, so a conversion at 0.6x or under shows its two lost pieces there, one
// at 0.7x to 0.8x at the report after or the one after that, and 0.86x within
// five. Each case is run with the conversion starting at ten offsets to the reports.
func TestAConversionBelowRealTimeIsWarnedWithinAFewReports(t *testing.T) {
	for _, each := range []struct {
		rate   float64
		within time.Duration // Of the first report.
	}{
		{0.5, 20 * time.Second},
		{0.6, 20 * time.Second},
		{0.7, 40 * time.Second},
		{0.75, 40 * time.Second},
		{0.8, 40 * time.Second},
		{0.86, 60 * time.Second},
	} {
		for _, lead := range []int64{0, 10_000, 40_000} {
			for start := int64(0); start < ReportEvery.Milliseconds(); start += 1_000 {
				out := timeline{rate: each.rate, leadMs: lead, dips: [][2]int64{{0, start}}}.play()
				if out.warnedAt == 0 || out.warnedAt > ReportEvery+each.within {
					t.Errorf("%.2fx with %d ms made ahead, starting %d ms late: first warned at %v, want within %v of the first report",
						each.rate, lead, start, out.warnedAt, each.within)
				}
			}
		}
	}
}

// Two workers that each make film under real time and together over it make the
// film in steps: the frontier climbs at the rate of the worker whose chunk it is
// in, and jumps over the other's film where it reaches it. Between two steps it
// reads as short of real time as a conversion that cannot hold it would, and by
// more as each worker makes less, so a stepped report warns only over the slack
// an end takes. At 0.6x to 0.78x each, no report warns, wherever they fall among
// the steps and whatever film was made ahead. A pair under about 0.6x each can be
// warned though together it holds real time.
func TestASharedPairThatHoldsRealTimeIsNotWarned(t *testing.T) {
	for _, rate := range []float64{0.6, 0.65, 0.7, 0.78} { // Each worker's, so 1.2x to 1.56x together.
		for _, lead := range []int64{0, 10_000, 40_000} {
			for start := int64(0); start < ReportEvery.Milliseconds(); start += 1_000 {
				out := timeline{rate: rate, leadMs: lead, chunkMs: 16_000, dips: [][2]int64{{0, start}}}.play()
				if out.warnings != 0 || out.endedAt != 0 {
					t.Errorf("a pair at %.2fx each with %d ms made ahead, starting %d ms late: %d warnings and ended at %v, want neither",
						rate, lead, start, out.warnings, out.endedAt)
				}
			}
		}
	}
}

// A pair that together makes less than real time is warned before its end,
// whatever film was made ahead: past the slack an end takes while film is made
// ahead, and at the report before the end where the film ahead is nearly spent.
func TestASharedPairThatFallsBehindRealTimeIsWarned(t *testing.T) {
	for _, rate := range []float64{0.3, 0.4} { // Each worker's, so 0.6x and 0.8x together.
		for _, lead := range []int64{0, 10_000, 40_000} {
			for start := int64(0); start < ReportEvery.Milliseconds(); start += 1_000 {
				out := timeline{rate: rate, leadMs: lead, chunkMs: 16_000, dips: [][2]int64{{0, start}}}.play()
				if out.warnedAt == 0 || out.endedAt != 0 && out.warnedAt >= out.endedAt {
					t.Errorf("a pair at %.2fx each with %d ms made ahead, starting %d ms late: first warned at %v and ended at %v, want a warning before any end",
						rate, lead, start, out.warnedAt, out.endedAt)
				}
			}
		}
	}
}

// A conversion at real time or better is not warned for a start up to a piece
// late: the first report finds nothing made and the first piece comes after it. A
// piece is what a start may take, and what a conversion at real time never loses.
func TestAConversionThatStartsAPieceLateIsNotWarned(t *testing.T) {
	for _, rate := range []float64{1, 1.1, 1.2, 1.5} {
		for late := int64(0); late <= pieceMs; late += 1_000 {
			out := timeline{rate: rate, dips: [][2]int64{{0, ReportEvery.Milliseconds() + late}}}.play()
			if out.warnings != 0 || out.endedAt != 0 {
				t.Errorf("%.1fx starting %d ms after the first report: %d warnings and ended at %v, want neither", rate, late, out.warnings, out.endedAt)
			}
		}
	}
}

// A stall of one piece at the made frontier, such as a slow upload, warns no one
// wherever it falls among the reports.
func TestAStallOfOnePieceIsNotWarned(t *testing.T) {
	line := timeline{rate: 1, dips: [][2]int64{{60_000, pieceMs}}}
	for _, phase := range line.phases() {
		if out := line.shifted(phase).play(); out.warnings != 0 || out.endedAt != 0 {
			t.Errorf("a stall of one piece, %d ms later: %d warnings and ended at %v, want neither", phase, out.warnings, out.endedAt)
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
		// A start more than a piece late may be warned, and is cleared once the span
		// is judged afresh, as any conversion that recovered.
		{"a first piece 8 s after the first report at 1.0x", timeline{rate: 1, dips: [][2]int64{{0, 18_000}}}, false},
		{"a first piece 14 s after the first report at 1.5x", timeline{rate: 1.5, dips: [][2]int64{{0, 24_000}}}, false},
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
			// last dip, the report finds the conversion within a piece of real
			// time, which clears the warning.
			if len(each.line.dips) == 0 {
				continue
			}
			settled := each.line.shifted(phase).dipsEnd() + 2*recoveryWindow + ReportEvery
			if out.standingAt > settled {
				t.Errorf("%s, dips %d ms later: a warning still stood at %v, after %v", each.name, phase, out.standingAt, settled)
			}
		}
	}
}

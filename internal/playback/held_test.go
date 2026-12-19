package playback

import (
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// reportedAhead is how many film-ahead figures the report histogram holds under
// an event and whether an ask was held, and their sum in seconds.
func reportedAhead(t *testing.T, event string, held bool) (uint64, float64) {
	t.Helper()
	observer, err := reportFilmAhead.GetMetricWith(prometheus.Labels{"event": event, "held": strconv.FormatBool(held)})
	if err != nil {
		t.Fatal(err)
	}
	var m dto.Metric
	if err := observer.(prometheus.Metric).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

// A report that judged a re-encode adds the film it found ahead of the viewer, in
// seconds, under what the report brought (nothing, a warning or the end) and
// whether a segment ask was held since the report before. A report that judged
// nothing adds no figure, since it has none.
func TestAJudgedReportIsCountedByWhatItBroughtAndWhetherAnAskWasHeld(t *testing.T) {
	judged := func(held bool) madeSample { return madeSample{valid: true, aheadMs: 12_500, held: held} }
	for _, row := range []struct {
		name  string
		out   reportOutcome
		event string // "" when the report is not counted.
		held  bool
	}{
		{"nothing brought, no ask held", reportOutcome{sample: judged(false)}, "ok", false},
		{"nothing brought, an ask held", reportOutcome{sample: judged(true)}, "ok", true},
		{"a warning, no ask held", reportOutcome{sample: judged(false), behind: &behindNotice{}}, "warned", false},
		{"a warning, an ask held", reportOutcome{sample: judged(true), behind: &behindNotice{}}, "warned", true},
		{"the end, an ask held", reportOutcome{sample: judged(true), ended: &fellBehindEnd{}}, "ended", true},
		{"the end that also warned is the end", reportOutcome{sample: judged(false), behind: &behindNotice{}, ended: &fellBehindEnd{}}, "ended", false},
		{"nothing judged", reportOutcome{sample: madeSample{aheadMs: 99_000, held: true}}, "", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			type series struct {
				event string
				held  bool
			}
			counts, sums := map[series]uint64{}, map[series]float64{}
			for _, event := range []string{"ok", "warned", "ended"} {
				for _, held := range []bool{false, true} {
					counts[series{event, held}], sums[series{event, held}] = reportedAhead(t, event, held)
				}
			}
			countReport(row.out)
			for each := range counts {
				count, sum := reportedAhead(t, each.event, each.held)
				wantCount, wantSum := uint64(0), 0.0
				if each == (series{row.event, row.held}) {
					wantCount, wantSum = 1, 12.5
				}
				if count-counts[each] != wantCount || sum-sums[each] != wantSum {
					t.Errorf("event %q held %v took %d figures summing %v, want %d summing %v",
						each.event, each.held, count-counts[each], sum-sums[each], wantCount, wantSum)
				}
			}
		})
	}
}

// noted is one note a watch wrote of an ask: how long the ask had waited and the
// moment it was noted as.
type noted struct {
	held time.Duration
	at   time.Time
}

// The answer is noted as it came, not as the note is written: a note written a
// minute after the ask began, as one is when Postgres is slow, says the ask
// waited until its answer, never until the write.
func TestAnAnswerIsNotedAsOfTheAnswerWhenItsNoteIsWrittenLater(t *testing.T) {
	asked := time.Now().Add(-time.Minute)
	ask := &heldAsk{asked: asked, answeredAt: asked.Add(1500 * time.Millisecond), answered: make(chan struct{})}
	close(ask.answered)
	var got []noted
	ask.note(nil, func(held time.Duration, at time.Time) bool {
		got = append(got, noted{held, at})
		return true
	})
	if len(got) != 1 {
		t.Fatalf("an ask answered before its first note was written was noted %d times, want once", len(got))
	}
	if got[0].held != 1500*time.Millisecond || !got[0].at.Equal(ask.answeredAt) {
		t.Errorf("the note says held %v as of %v, want 1.5 s as of the answer", got[0].held, got[0].at)
	}
}

// An answer that comes while a note is being written is noted once more, as of the
// answer, and ends the watch, though the next tick is ready too: the tick never
// wins over the answer, which would write a note the answer makes needless.
func TestAnAnswerWhileANoteIsWrittenIsNotedOnceMoreAndEndsTheWatch(t *testing.T) {
	// A select takes one of two ready cases at random, so a watch that lets the
	// tick win notes an extra time in about half of the runs of this one.
	for range 32 {
		asked := time.Now().Add(-time.Minute)
		ask := &heldAsk{asked: asked, answeredAt: asked.Add(3 * time.Second), answered: make(chan struct{})}
		ticks := make(chan time.Time, 1)
		ticks <- time.Now()
		var got []noted
		ask.note(ticks, func(held time.Duration, at time.Time) bool {
			got = append(got, noted{held, at})
			if len(got) == 1 {
				close(ask.answered) // The answer comes while the first note is written.
			}
			return true
		})
		if len(got) != 2 {
			t.Fatalf("the watch wrote %d notes, want the first and one as it was answered", len(got))
		}
		if got[1].held != 3*time.Second || !got[1].at.Equal(ask.answeredAt) {
			t.Fatalf("the last note says held %v as of %v, want 3 s as of the answer", got[1].held, got[1].at)
		}
	}
}

// A held ask is noted as soon as it is held, at each tick while it waits, and as
// it is answered, and the watch ends with that note.
func TestAHeldAskIsNotedAtEachTickAndWhenItIsAnswered(t *testing.T) {
	asked := time.Now().Add(-time.Minute)
	ask := &heldAsk{asked: asked, answered: make(chan struct{})}
	ticks, wrote, finished := make(chan time.Time), make(chan noted), make(chan struct{})
	go func() {
		defer close(finished)
		ask.note(ticks, func(held time.Duration, at time.Time) bool {
			wrote <- noted{held, at}
			return true
		})
	}()
	<-wrote // The first, as the ask is held.
	ticks <- time.Now()
	<-wrote // The tick's.
	ask.answer()
	last := <-wrote
	<-finished
	if last.held != ask.answeredAt.Sub(asked) || !last.at.Equal(ask.answeredAt) {
		t.Errorf("the last note says held %v as of %v, want it as of the answer at %v", last.held, last.at, ask.answeredAt)
	}
}

// A note that failed is said once by its writer and ends the watch, as the ask
// is answered as ever: no later tick or answer writes again.
func TestAWatchEndsWithTheNoteThatFailed(t *testing.T) {
	ask := &heldAsk{asked: time.Now(), answered: make(chan struct{})}
	ticks := make(chan time.Time, 2)
	ticks <- time.Now()
	ticks <- time.Now()
	notes := 0
	ask.note(ticks, func(time.Duration, time.Time) bool {
		notes++
		if notes == 2 {
			ask.answer() // A watch that went on past the failed note is let end, to say so.
		}
		return false
	})
	if notes != 1 {
		t.Errorf("the watch wrote %d notes, want it to end with the one that failed", notes)
	}
}

package playback

import (
	"testing"
	"time"
)

// pointAt is an anchor: the made frontier in seconds of film and the clock in
// seconds of a playback that began at a fixed instant.
func pointAt(clock, madeSeconds int64) anchor {
	return anchor{madeMs: madeSeconds * 1000, at: time.Unix(1_000+clock, 0)}
}

// A report moves the span it judges as the rule says, and writes only the
// span it leaves. Each case is a span the row kept and a report later, with the
// clock, the film made and the film ahead in seconds.
func TestAJudgedReportLeavesTheSpanTheRuleSays(t *testing.T) {
	since := pointAt(20, 20)
	for _, each := range []struct {
		name            string
		row             span
		clock, made     int64
		ahead           int64
		fell, write     bool
		want            span
		wantShortfallMs int64 // Only when the report is judged.
	}{
		{"a span shorter than the window is not judged and keeps its row",
			span{since: since}, 30, 28, 0, false, false, span{since: since}, 0},
		{"film refilled to the window starts the span afresh at the report",
			span{since: since}, 50, 80, 30, false, true, span{since: pointAt(50, 80)}, -30_000},
		{"a recovery window that lost under a piece forgives the span from the window's start",
			span{since: since}, 60, 60, 5, false, true, span{since: since, recovery: pointAt(60, 60)}, 0},
		{"a recovery window that lost a piece keeps the span and begins the next window",
			span{since: since}, 60, 56, 5, false, true, span{since: since, recovery: pointAt(60, 56)}, 4_000},
		{"a window begun by a checkpoint is the one judged",
			span{since: since, recovery: pointAt(40, 50)}, 80, 90, 5, false, true, span{since: pointAt(40, 50), recovery: pointAt(80, 90)}, 0},
		{"a window not yet a recovery window leaves the span as it was",
			span{since: since, recovery: pointAt(40, 50)}, 70, 80, 5, false, true, span{since: since, recovery: pointAt(40, 50)}, -10_000},
		{"film spent and short of real time arms a checkpoint and does not end",
			span{since: since}, 50, 36, 2, false, true, span{since: since, spent: pointAt(50, 36)}, 14_000},
		{"film spent again, a piece lost since the checkpoint, ends and writes nothing",
			span{since: since, spent: pointAt(50, 36)}, 58, 36, 0, true, false, span{since: since, spent: pointAt(50, 36)}, 22_000},
		{"film spent again but made since the checkpoint does not end",
			span{since: pointAt(20, 30), spent: pointAt(50, 36)}, 58, 48, 0, false, true, span{since: pointAt(20, 30), spent: pointAt(50, 36)}, 20_000},
		{"film ahead again drops the checkpoint",
			span{since: since, spent: pointAt(50, 36)}, 58, 50, 25, false, true, span{since: since}, 8_000},
	} {
		sample := madeSample{valid: true, madeMs: each.made * 1000, at: time.Unix(1_000+each.clock, 0), aheadMs: each.ahead * 1000}
		fell := sample.judge(each.row)
		if fell != each.fell {
			t.Errorf("%s: fell %v, want %v", each.name, fell, each.fell)
		}
		if sample.write != each.write {
			t.Errorf("%s: writes %v, want %v", each.name, sample.write, each.write)
		}
		if sample.span != each.want {
			t.Errorf("%s: span %+v, want %+v", each.name, sample.span, each.want)
		}
		if sample.spanned && sample.shortfallMs != each.wantShortfallMs {
			t.Errorf("%s: shortfall %d ms, want %d", each.name, sample.shortfallMs, each.wantShortfallMs)
		}
	}
}

// A playback row carries a span in six columns that a replica of the release
// before this one never writes: it moves the anchor and leaves the checkpoints,
// which are then older than the anchor and are none.
func TestACheckpointOlderThanTheAnchorIsNone(t *testing.T) {
	ms := func(v int64) *int64 { return &v }
	at := func(clock int64) *time.Time { t := time.Unix(1_000+clock, 0); return &t }
	for _, each := range []struct {
		name string
		cols spanColumns
		want *span
	}{
		{"a row no report anchored", spanColumns{}, nil},
		{"an anchor without its clock", spanColumns{madeMs: ms(20_000)}, nil},
		{"an anchor alone", spanColumns{madeMs: ms(20_000), madeAt: at(0)}, &span{since: pointAt(0, 20)}},
		{"both checkpoints", spanColumns{madeMs: ms(20_000), madeAt: at(0), recoveryMs: ms(50_000), recoveryAt: at(30), spentMs: ms(60_000), spentAt: at(40)},
			&span{since: pointAt(0, 20), recovery: pointAt(30, 50), spent: pointAt(40, 60)}},
		{"a checkpoint written with the anchor", spanColumns{madeMs: ms(20_000), madeAt: at(0), recoveryMs: ms(20_000), recoveryAt: at(0)},
			&span{since: pointAt(0, 20), recovery: pointAt(0, 20)}},
		{"checkpoints left before the anchor moved", spanColumns{madeMs: ms(90_000), madeAt: at(80), recoveryMs: ms(50_000), recoveryAt: at(30), spentMs: ms(60_000), spentAt: at(40)},
			&span{since: pointAt(80, 90)}},
		{"a checkpoint without its clock", spanColumns{madeMs: ms(20_000), madeAt: at(0), recoveryMs: ms(50_000), spentAt: at(40)},
			&span{since: pointAt(0, 20)}},
	} {
		got := each.cols.span()
		switch {
		case got == nil && each.want != nil, got != nil && each.want == nil:
			t.Errorf("%s: span %+v, want %+v", each.name, got, each.want)
		case got != nil && *got != *each.want:
			t.Errorf("%s: span %+v, want %+v", each.name, *got, *each.want)
		}
	}
}

// A span's columns are what the row keeps: a none is NULL, and reading them back
// gives the same span.
func TestASpanRoundTripsThroughItsColumns(t *testing.T) {
	for _, each := range []span{
		{since: pointAt(0, 20)},
		{since: pointAt(0, 20), recovery: pointAt(40, 60)},
		{since: pointAt(0, 20), spent: pointAt(30, 36)},
		{since: pointAt(0, 20), recovery: pointAt(40, 60), spent: pointAt(50, 62)},
	} {
		got := each.columns().span()
		if got == nil || *got != each {
			t.Errorf("span %+v read back as %+v", each, got)
		}
		cols := each.columns()
		if (cols.recoveryMs == nil) != !each.recovery.set() || (cols.spentAt == nil) != !each.spent.set() {
			t.Errorf("span %+v writes checkpoint columns %+v, want NULL for a none", each, cols)
		}
	}
}

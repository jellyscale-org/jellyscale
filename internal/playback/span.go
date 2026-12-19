package playback

import "time"

// anchor is a made frontier and the clock of the report that read it; the zero
// anchor is none.
type anchor struct {
	madeMs int64
	at     time.Time
}

func (a anchor) set() bool { return !a.at.IsZero() }

// columns are the anchor's two row values, both NULL for none.
func (a anchor) columns() (*int64, *time.Time) {
	if !a.set() {
		return nil, nil
	}
	return &a.madeMs, &a.at
}

// span is what a playback row keeps between its reports of a re-encode, and the
// film made is judged against.
//
//	since    is where the shortfall is counted from.
//	recovery is where the current recovery window began; none means since.
//	spent    is where a report first found the film made ahead of the viewer
//	         spent; none means no report has.
type span struct {
	since, recovery, spent anchor
}

// spanColumns are the playback row's span columns as read: all NULL until a
// report anchors the span.
type spanColumns struct {
	madeMs, recoveryMs, spentMs *int64
	madeAt, recoveryAt, spentAt *time.Time
}

// span is the row's span, nil before a report anchored one. A checkpoint older
// than the anchor was left before another replica moved the anchor, and is none.
func (c spanColumns) span() *span {
	if c.madeMs == nil || c.madeAt == nil {
		return nil
	}
	since := anchor{*c.madeMs, *c.madeAt}
	checkpoint := func(madeMs *int64, at *time.Time) anchor {
		if madeMs == nil || at == nil || at.Before(since.at) {
			return anchor{}
		}
		return anchor{*madeMs, *at}
	}
	return &span{since: since, recovery: checkpoint(c.recoveryMs, c.recoveryAt), spent: checkpoint(c.spentMs, c.spentAt)}
}

// columns are the span's six row values, a none as NULL.
func (s span) columns() spanColumns {
	var c spanColumns
	c.madeMs, c.madeAt = s.since.columns()
	c.recoveryMs, c.recoveryAt = s.recovery.columns()
	c.spentMs, c.spentAt = s.spent.columns()
	return c
}

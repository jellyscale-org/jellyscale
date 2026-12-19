package playback

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/spec"
)

const (
	// heldAfter is how long a segment ask waits before it counts as held. An ask
	// answered sooner, as nearly every ask is, writes nothing.
	heldAfter = time.Second
	// heldBeat is how often a held ask notes itself on its playback while it waits.
	heldBeat = 2 * time.Second
	// lateHold is one segment. An ask that waits longer, past a report that warned
	// of a fall behind, saw film made slower than it plays.
	lateHold = spec.SegmentSeconds * time.Second
)

// heldAsk is one segment ask that waits, as its watch knows it.
type heldAsk struct {
	asked      time.Time
	answeredAt time.Time     // Set before answered closes.
	answered   chan struct{} // Closed when the ask is answered.
}

// answer ends the ask's wait. It never waits for Postgres.
func (ask *heldAsk) answer() {
	ask.answeredAt = time.Now()
	close(ask.answered)
}

// moment is what the ask is noted as: the moment it was answered once it is, so
// a note written long after says no more than the ask did, else now.
func (ask *heldAsk) moment() (at time.Time, answered bool) {
	select {
	case <-ask.answered:
		return ask.answeredAt, true
	default:
		return time.Now(), false
	}
}

// note has beat note the ask at once, at every tick while it waits, and as it is
// answered, the last note of the watch. The answer is looked at before each note,
// so it never loses to a tick that is ready too, and one note follows it. A beat
// that says false ends the watch.
func (ask *heldAsk) note(ticks <-chan time.Time, beat func(held time.Duration, at time.Time) bool) {
	for {
		at, answered := ask.moment()
		if !beat(at.Sub(ask.asked), at) || answered {
			return
		}
		select {
		case <-ticks:
		case <-ask.answered:
		}
	}
}

// watchHold has a segment ask that waits past heldAfter note itself on its
// playback's row, so the report of any replica reads it. The answered it returns
// ends the watch with the ask, and never waits for Postgres.
func (service *Service) watchHold(ctx context.Context, playbackID string) (answered func()) {
	ask := &heldAsk{asked: time.Now(), answered: make(chan struct{})}
	timer := time.AfterFunc(heldAfter, func() {
		ticks := time.NewTicker(heldBeat)
		defer ticks.Stop()
		ask.note(ticks.C, func(held time.Duration, at time.Time) bool {
			return service.beat(context.WithoutCancel(ctx), playbackID, held, at)
		})
	})
	return func() {
		timer.Stop()
		ask.answer()
	}
}

// beat notes the ask and counts it when it is late. It says whether to go on: a
// failed note is said once and ends the watch, so the figures miss this ask and
// the ask is answered as ever.
func (service *Service) beat(ctx context.Context, playbackID string, held time.Duration, at time.Time) bool {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	late, err := service.beatHeld(ctx, playbackID, held, at)
	if err != nil {
		service.log().Warn("noting that a segment ask is held failed; the held-ask figures miss it", "playback", playbackID, "error", err)
		return false
	}
	if late {
		heldAfterWarning.Inc()
		service.log().Info("a segment ask was held more than 4 s after the report that warned of a fall behind",
			"playback", playbackID, "held_s", float64(held.Milliseconds())/1000)
	}
	return true
}

// beatHeld notes on the playback's row that an ask of it was held at the moment
// at, and spends the flag of the report that warned when the ask, held for held,
// is late after it: more than lateHold, and held past a flag that old. The row
// is stamped as of at, not as of the write, so a wait for Postgres lengthens no
// hold and no note moves the stamp back. One statement, so two replicas' beats
// never count the same report twice.
func (service *Service) beatHeld(ctx context.Context, playbackID string, held time.Duration, at time.Time) (late bool, err error) {
	// The age of at is read once a connection is in hand, so a wait for one is no part of it.
	conn, err := service.Pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	err = conn.QueryRow(ctx, `UPDATE playbacks SET held_at = GREATEST(held_at, moment.seen),
			behind_flagged_at = CASE WHEN $2::bigint > $4::bigint
				AND behind_flagged_at < moment.seen - $4::bigint * interval '1 millisecond' THEN NULL ELSE behind_flagged_at END
		FROM (SELECT now() - $3::bigint * interval '1 millisecond' AS seen) AS moment
		WHERE id = $1::uuid
		RETURNING old.behind_flagged_at IS NOT NULL AND new.behind_flagged_at IS NULL`,
		playbackID, held.Milliseconds(), time.Since(at).Milliseconds(), lateHold.Milliseconds()).Scan(&late)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // The playback went meanwhile: nothing to note.
	}
	return late, err
}

// countReport adds the film a judged re-encode had ahead of its viewer to the
// report histogram, under what the report brought (nothing, a warning or the end)
// and whether an ask was held since the report before. A report that judged
// nothing has no figure.
func countReport(out reportOutcome) {
	if !out.sample.valid {
		return
	}
	event := "ok"
	switch {
	case out.ended != nil:
		event = "ended"
	case out.behind != nil:
		event = "warned"
	}
	reportFilmAhead.WithLabelValues(event, strconv.FormatBool(out.sample.held)).Observe(float64(out.sample.aheadMs) / 1000)
}

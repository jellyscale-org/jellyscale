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
	// of a fall behind or ended its playback, saw film made slower than it plays.
	lateHold = spec.SegmentSeconds * time.Second
)

// watchHold has a segment ask that waits past heldAfter note itself on its
// playback's row, so the report of any replica reads it. The answered it returns
// ends the watch with the ask, and never waits for Postgres.
func (service *Service) watchHold(ctx context.Context, playbackID string) (answered func()) {
	asked := time.Now()
	done := make(chan struct{})
	timer := time.AfterFunc(heldAfter, func() {
		service.noteHeld(context.WithoutCancel(ctx), playbackID, asked, done)
	})
	return func() {
		timer.Stop()
		close(done)
	}
}

// noteHeld notes the ask once it is held, every heldBeat after, and once more as
// it is answered, so the whole wait is on the row and an ask that ends between
// beats is still measured.
func (service *Service) noteHeld(ctx context.Context, playbackID string, asked time.Time, done <-chan struct{}) {
	beats := time.NewTicker(heldBeat)
	defer beats.Stop()
	for going := service.beat(ctx, playbackID, asked); going; {
		select {
		case <-beats.C:
			going = service.beat(ctx, playbackID, asked)
		case <-done:
			service.beat(ctx, playbackID, asked)
			return
		}
	}
}

// beat notes the ask and counts it when it is late. It says whether to go on: a
// failed note is said once and ends the watch, so the figures miss this ask and
// the ask is answered as ever.
func (service *Service) beat(ctx context.Context, playbackID string, asked time.Time) bool {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	held := time.Since(asked)
	event, err := service.beatHeld(ctx, playbackID, held)
	if err != nil {
		service.log().Warn("noting that a segment ask is held failed; the held-ask figures miss it", "playback", playbackID, "error", err)
		return false
	}
	if event != "" {
		heldAfterReport.WithLabelValues(event).Inc()
		service.log().Info("a segment ask was held more than 4 s after the report that warned of a fall behind or ended its playback",
			"playback", playbackID, "event", event, "held_s", float64(held.Milliseconds())/1000)
	}
	return true
}

// beatHeld notes on the playback's row that an ask of it is held now, and spends
// the flag of the report that warned or ended it when the ask is late after it:
// held for asked, more than lateHold, past a flag that old. event is what the flag
// was, "warned" or "ended", or "" for an ask that is not late. One statement, so
// two replicas' beats never count the same report twice.
func (service *Service) beatHeld(ctx context.Context, playbackID string, asked time.Duration) (event string, err error) {
	var late, ended bool
	err = service.Pool.QueryRow(ctx, `UPDATE playbacks SET held_at = clock_timestamp(),
			behind_flagged_at = CASE WHEN $2::bigint > $3::bigint
				AND behind_flagged_at < clock_timestamp() - $3::bigint * interval '1 millisecond' THEN NULL ELSE behind_flagged_at END
		WHERE id = $1::uuid
		RETURNING old.behind_flagged_at IS NOT NULL AND new.behind_flagged_at IS NULL,
			COALESCE(old.ended_at = old.behind_flagged_at, false)`,
		playbackID, asked.Milliseconds(), lateHold.Milliseconds()).Scan(&late, &ended)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil // The playback went meanwhile: nothing to note.
	case err != nil:
		return "", err
	case !late:
		return "", nil
	case ended:
		return "ended", nil
	}
	return "warned", nil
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

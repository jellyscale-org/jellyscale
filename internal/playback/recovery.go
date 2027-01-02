package playback

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/people"
)

// RecoveryBudget is how long a playback keeps waiting for what the server cannot
// give it yet, a worker that takes no job or a made location that fails, before
// it ends at the viewer's position. It is an engineering default and no part of
// the contract: a viewer is told nothing of it, only that a segment is asked for
// again.
const RecoveryBudget = 20 * time.Second

// EscalationIncidentThreshold is the distinct starvation incident count within
// the healthy reset window that triggers escalation on unlocked playback.
const escalationIncidentThreshold = 2

// incident is what a playback row keeps of its recovery: the budget its refused
// asks have spent since the playback last played on healthily, the distinct
// incident count within the healthy reset window, and the clocks that tell when.
// The zero incident is none.
//
//	used    is the budget spent: the time the viewer waited on refusals, the hold
//	        each was answered after included.
//	count   is the number of distinct starvation incidents since the last 40 s
//	        healthy reset window (retries inside an open incident do not add).
//	at      is when the latest wait charged ends; none means no incident.
//	healthy is when the healthy stretch since the latest refusal began; none
//	        means none has.
//	from    is the film position, in ms, the stretch began at: the position it
//	        is held to keep the clock's time from.
type incident struct {
	used    time.Duration
	count   int
	at      time.Time
	healthy time.Time
	from    int64
}

// open says the viewer is still waiting out an incident: the wait its latest
// refusal was charged has not ended, or ended within a report interval, in which
// the player's next ask is due.
func (i incident) open(now time.Time) bool {
	return !i.at.IsZero() && now.Sub(i.at) <= ReportEvery
}

// refuse charges an ask refused at now, which waited so long and is held remaining
// more: the wait the viewer is given, which is the whole of its hold however soon
// the refusal came. An incident that begins charges that hold; one that goes on
// charges the time since the wait before ended as well, for the viewer waited
// through it. Refusals side by side, the picture's and the sound's, are one
// wait. A wait the budget cannot pay is not given: the refusal is charged what
// the viewer has waited so far, and the budget is spent. It says whether the
// refusal began an incident, and whether the budget is spent.
func (i incident) refuse(now time.Time, waited, remaining, budget time.Duration) (next incident, began, spent bool) {
	began = !i.open(now)
	from := now.Add(-waited)
	if !began {
		from = i.at
	}
	until := now.Add(remaining)
	spent = i.used+max(until.Sub(from), 0) > budget
	if spent {
		until = now
	}
	i.used += max(until.Sub(from), 0)
	if began {
		i.count++
	}
	i.at, i.healthy, i.from = laterOf(i.at, until), time.Time{}, 0
	return i, began, spent
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// reportInterval is what a report shows of the time since the report before it.
type reportInterval struct {
	elapsed time.Duration // The clock between the two reports.
	advance time.Duration // How far the position moved, back as negative.
	paused  bool          // Either report found the viewer paused.
}

// healthy says the viewer played on through the interval at real time: the clock
// ran, the position moved by as much of it as a report's timing and a hiccup take
// from it (a quarter, or a second), and the viewer did not pause. A rebuffer, a
// seek either way, a silence and a player at another speed than 1x are none of
// that, and earn no credit.
func (r reportInterval) healthy() bool {
	return !r.paused && r.elapsed > 0 && r.elapsed <= 2*ReportEvery && r.advance > 0 &&
		max(r.advance-r.elapsed, r.elapsed-r.advance) <= max(r.elapsed/4, time.Second)
}

// keptUp says the position moved by the clock's time since the stretch began,
// give or take a piece. An interval a little fast or slow is healthy, and a player
// that is so in every one drifts from real time over the stretch.
func (i incident) keptUp(now time.Time, position int64) bool {
	drift := time.Duration(position-i.from)*time.Millisecond - now.Sub(i.healthy)
	return max(drift, -drift) <= pieceMs*time.Millisecond
}

// reported is the incident after a report that found the viewer at position. A
// healthy report begins the healthy stretch, and the healthy report a recovery
// window after it forgives what the incidents spent; any other report ends the
// stretch, and so does one that finds the position has drifted from the clock
// since the stretch began, which begins a stretch of its own. A playback with no
// incident has nothing to forgive and keeps no stretch. It says whether the
// report forgave an incident.
func (i incident) reported(now time.Time, position int64, interval reportInterval) (next incident, reset bool) {
	if i.at.IsZero() {
		return i, false
	}
	switch {
	case !interval.healthy():
		i.healthy, i.from = time.Time{}, 0
	case i.healthy.IsZero() || !i.keptUp(now, position):
		i.healthy, i.from = now, position
	case now.Sub(i.healthy) >= recoveryWindow:
		return incident{}, true
	}
	return i, false
}

// incidentColumns are a playback row's incident columns as read: all NULL until
// a refusal is charged (count defaults to 0).
type incidentColumns struct {
	usedMs, fromMs *int64
	count          int
	at, healthy    *time.Time
}

// incident is the row's incident, none while it holds no refusal.
func (c incidentColumns) incident() incident {
	var row incident
	if c.usedMs != nil {
		row.used = time.Duration(*c.usedMs) * time.Millisecond
	}
	if c.at != nil {
		row.at = *c.at
		row.count = c.count
	}
	if c.healthy != nil {
		row.healthy = *c.healthy
	}
	if c.fromMs != nil {
		row.from = *c.fromMs
	}
	return row
}

// columns are the incident's row values, a none as NULL (count 0).
func (i incident) columns() incidentColumns {
	var c incidentColumns
	if i.at.IsZero() {
		return c
	}
	usedMs := i.used.Milliseconds()
	c.usedMs, c.at, c.count = &usedMs, &i.at, i.count
	if !i.healthy.IsZero() {
		c.healthy, c.fromMs = &i.healthy, &i.from
	}
	return c
}

// recoveryEvent is what became of a playback's incident.
type recoveryEvent string

const (
	recoveryStarted   recoveryEvent = "started"   // A refused ask began an incident.
	recoveryEscalated recoveryEvent = "escalated" // Repeated starvation or worker loss moved playback to a sustainable alternative.
	recoveryExhausted recoveryEvent = "exhausted" // The budget was spent and the playback ended.
	recoveryReset     recoveryEvent = "reset"     // Healthy playback forgave the incident.
)

// recordRecovery tells the operator what became of a playback's incident, in the
// log and the counters: why it began or ended, and the budget it had spent, which
// an end also measures. A reset has no cause.
func (service *Service) recordRecovery(event recoveryEvent, playbackID, deviceID, app string, why cause, used time.Duration) {
	label := "none"
	if event != recoveryReset {
		label = causeLabel(why)
	}
	recoveries.WithLabelValues(people.AppKind(app), string(event), label).Inc()
	log := playbackLog(service.log(), playbackID, deviceID, app)
	attrs := []any{"event", string(event), "used_s", used.Seconds(), "budget_s", service.recovery().Seconds()}
	switch event {
	case recoveryStarted:
		log.Warn("a playback's ask was refused; it waits and asks again within its recovery budget", append(attrs, "cause", why.why, "fix", why.fix)...)
	case recoveryEscalated:
		log.Warn("a playback escalated to a sustainable alternative rendition", append(attrs, "cause", why.why, "fix", why.fix)...)
	case recoveryExhausted:
		recoverySpent.WithLabelValues(string(event)).Observe(used.Seconds())
		log.Warn("a playback's recovery budget is spent; it ends at the viewer's position", append(attrs, "cause", why.why, "fix", why.fix)...)
	case recoveryReset:
		recoverySpent.WithLabelValues(string(event)).Observe(used.Seconds())
		log.Info("a playback played on healthily; its recovery budget is whole again", attrs...)
	}
}

// recovery is the budget a playback's refused asks may spend.
func (service *Service) recovery() time.Duration {
	if service.Recovery > 0 {
		return service.Recovery
	}
	return RecoveryBudget
}

// segmentAsk is a segment request of the stream role: when it began, and the
// channel its hold closes when it ends.
type segmentAsk struct {
	begin   time.Time
	expired chan struct{}
}

var errStreamMoved = errors.New("active stream moved")

// waitOut is what an ask the server cannot answer for now means for its
// playback: a segment no machine takes the job for, or a made location that
// fails. The wait the viewer is given, the ask's whole hold, is charged to the
// playback's incident when the ask is refused, and the ask is held to the end of
// it, so the player's retries pass no faster than the wait does, then answered to
// be asked again. The ask whose hold the budget cannot pay ends the playback at
// the viewer's place, for why, after beforeStop has said so.
func (service *Service) waitOut(ctx context.Context, link Link, streamName string, ask segmentAsk, why cause, bottleneck bottleneckKind, immediateEscalate bool, beforeStop func()) error {
	waited := min(time.Since(ask.begin), service.hold())
	row, began, spent, err := service.charge(ctx, link.PlaybackID, streamName, waited, service.hold()-waited, why == storeKeptFailing)
	if errors.Is(err, pgx.ErrNoRows) {
		return Ended // The playback ended while its ask was refused.
	}
	if errors.Is(err, errStreamMoved) {
		return StreamMoved // Another ask moved the active stream; do not charge the new stream.
	}
	if err != nil {
		// Nothing says what the viewer has waited, so the wait goes on: a playback is not ended on a guess.
		service.linkLog(link).Warn("charging a refused ask to its playback's recovery failed", "error", err)
		return WaitAgain
	}
	if began {
		service.recordRecovery(recoveryStarted, link.PlaybackID, link.DeviceID, link.App, why, row.used)
	}
	// Escalate on 2nd distinct starvation incident within the 40 s reset window,
	// when the recovery budget is exhausted, or immediately when the last
	// compatible worker/pipeline is lost.
	var lockedRendition bool
	if immediateEscalate || row.count >= escalationIncidentThreshold || spent {
		var escalated, applied bool
		var escErr error
		escalated, applied, lockedRendition, escErr = service.escalate(ctx, link, bottleneck, why)
		if errors.Is(escErr, Ended) {
			return Ended
		}
		if errors.Is(escErr, WaitAgain) {
			return WaitAgain
		}
		if escErr != nil {
			service.linkLog(link).Warn("escalating a starved playback failed", "error", escErr)
		}
		if escalated {
			if applied {
				service.recordRecovery(recoveryEscalated, link.PlaybackID, link.DeviceID, link.App, why, row.used)
			}
			return StreamMoved
		}
	}
	if spent {
		endCause := why
		if lockedRendition {
			endCause = renditionLockedUnsustainable
		}
		return service.endWith(ctx, link, ConversionStopped, endCause, func() {
			service.recordRecovery(recoveryExhausted, link.PlaybackID, link.DeviceID, link.App, endCause, row.used)
			beforeStop()
		})
	}
	select {
	case <-ask.expired:
		if retired, _ := service.streamRetired(ctx, link.PlaybackID, streamName); retired {
			return StreamMoved
		}
		return WaitAgain
	case <-ctx.Done():
		return ctx.Err()
	}
}

// charge writes an ask the server refused, which waited so long and is held
// remaining more, to the live playback's incident, and says whether the refusal
// began an incident and whether the budget is spent. A made location that fails
// is also noted on the playback, for the next Play and the autoscaler's figures.
// A playback that has ended has no row to charge: pgx.ErrNoRows. A request on a
// stream that is no longer active returns errStreamMoved without charging.
func (service *Service) charge(ctx context.Context, playbackID, streamName string, waited, remaining time.Duration, store bool) (row incident, began, spent bool, err error) {
	err = pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
		var planRaw []byte
		var read incidentColumns
		var now time.Time
		// A refusal ends the healthy stretch, so the row's is not read.
		if err := tx.QueryRow(ctx, `SELECT plan, incident_used_ms, incident_at, incident_count, clock_timestamp()
			FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL FOR UPDATE`, playbackID).Scan(&planRaw, &read.usedMs, &read.at, &read.count, &now); err != nil {
			return err
		}
		if streamName != "" {
			var plan Plan
			if err := json.Unmarshal(planRaw, &plan); err != nil {
				return err
			}
			// Audio streams of a separate-audio playback are never retired
			// picture streams and must never answer stream-moved (409).
			if s, ok := plan.Streams[streamName]; ok {
				if !isActiveOrAudioStream(plan, streamName, s) {
					return errStreamMoved
				}
			} else if plan.activeStream() != streamName {
				return errStreamMoved
			}
		}
		row, began, spent = read.incident().refuse(now, waited, remaining, service.recovery())
		written := row.columns()
		_, err := tx.Exec(ctx, `UPDATE playbacks SET incident_used_ms = $2, incident_at = $3, incident_count = $4, healthy_since = $5, healthy_from_ms = $6,
			store_failing_since = CASE WHEN $7 THEN COALESCE(store_failing_since, $3) ELSE store_failing_since END
			WHERE id = $1::uuid`, playbackID, written.usedMs, written.at, written.count, written.healthy, written.fromMs, store)
		return err
	})
	return row, began, spent, err
}

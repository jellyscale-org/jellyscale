package playback

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// fallBehindWindow is 20 s of film: the 10 s report interval, the 7 s hold and
// a margin. A film ahead under it, making more than three pieces short of real
// time over at least it, ends its playback before the picture freezes.
const fallBehindWindow = 20 * time.Second

// madeSlackMs is the quantisation slack: three 4 s pieces cover whole-segment
// boundaries, an in-flight upload and a shared pair's chunk sawtooth so a film
// keeping up at real time is never ended as fallen behind.
const madeSlackMs = 3 * spec.SegmentSeconds * 1000

// madeSample is what one report found of a re-encode: how much film is stored
// ahead of the reported position, and whether the film as a whole kept up over
// the span anchored on the playback row.
type madeSample struct {
	valid   bool
	hash    string
	version int // Output version the plan was made on, for joining capacity.
	item    string
	write   bool // Starts or rolls the span anchor on the playback row.
	madeMs  int64
	at      time.Time

	aheadMs, acrossMs, shortfallMs int64
	spanned                        bool // The span reached the window, so across and shortfall were judged.
}

// joinDecision says how a report treats joining capacity. joinCheck makes one
// quick read and may hold the end for a wait outside the transaction;
// joinSpared follows a join that resolved, so this report cannot end the
// playback; joinExpired follows a wait that ran out or a read that failed, so
// the sample alone decides the end.
type joinDecision int

const (
	joinCheck joinDecision = iota
	joinSpared
	joinExpired
)

// joinHold is a falling sample with capacity still joining. Its report left the
// transaction without writing, so the bounded wait runs on the pool and the
// outcome is written in a fresh short transaction.
type joinHold struct {
	sample madeSample
	failed bool // The joining read failed; judge on the sample alone.
}

// fallBehind samples a live re-encode from Postgres alone (no film or store
// reads) and reports whether it fell behind real time. now is Postgres's clock
// from the same transaction, so replica clock skew never enters.
//
// It never ends a playback when:
//   - the rest of the film is already made to its end;
//   - the viewer is paused;
//   - the viewer sought by more than the window (starts a new span);
//   - the span is shorter than the 20 s window.
//
// When a healthy film has kept up over at least the window with at least the
// window buffered ahead, the span anchor rolls forward so early fast surplus
// never hides a later slowdown.
func (service *Service) fallBehind(ctx context.Context, tx pgx.Tx, rawPlan []byte, positionMs, lastPosition int64, paused bool, now time.Time, before *int64, beforeAt *time.Time) (madeSample, bool) {
	var plan Plan
	if json.Unmarshal(rawPlan, &plan) != nil {
		return madeSample{}, false
	}
	stream, ok := plan.Streams[pictureStream]
	if !ok || !stream.Reencoded || service.Making == nil {
		return madeSample{}, false
	}
	if stream.Spec.Prepared {
		// A prepared rendition stored whole is made already, so it never falls behind; one the sweep removed is made
		// again while the viewer waits, and is judged as any re-encode.
		whole, err := transcode.PreparedWhole(ctx, tx, stream.Hash)
		if err != nil {
			slog.Warn("reading whether a prepared rendition is whole failed; the playback is not judged this report", "error", err)
			return madeSample{}, false
		}
		if whole {
			return madeSample{}, false
		}
	}
	layout := spec.EncodedLayout(stream.LengthMs * ticksPerMs)
	position := max(positionMs-stream.StreamStartMs, 0)
	from := int(position / (spec.SegmentSeconds * 1000))
	if layout.Count() > 0 {
		from = layout.At(position * ticksPerMs)
	}
	end, covered, err := service.Making.MadeRunIn(ctx, tx, stream.Hash, from)
	if err != nil {
		slog.Warn("reading a film's made pieces failed; the playback is not judged this report", "error", err)
		return madeSample{}, false
	}
	if !covered {
		end = from // Nothing is stored ahead of the reported position.
	}
	atMs := func(segment int) int64 {
		if layout.Count() > 0 {
			if segment >= layout.Count() {
				return layout.End / ticksPerMs
			}
			start, _ := layout.Segment(segment)
			return start / ticksPerMs
		}
		return int64(segment) * spec.SegmentSeconds * 1000
	}
	sample := madeSample{valid: true, hash: stream.Hash, version: stream.OutputVersion, item: stream.Spec.Item, madeMs: atMs(end), at: now}
	sample.aheadMs = max(sample.madeMs-position, 0)
	// A film already made to its last segment can never fall behind.
	if layout.Count() > 0 && end >= layout.Count() {
		return sample, false
	}
	if before == nil || beforeAt == nil || paused || distance(positionMs, lastPosition) > fallBehindWindow.Milliseconds() {
		sample.write = true
		return sample, false
	}
	elapsed := now.Sub(*beforeAt)
	if elapsed < fallBehindWindow {
		return sample, false
	}
	sample.acrossMs = sample.madeMs - *before
	sample.shortfallMs = elapsed.Milliseconds() - sample.acrossMs
	sample.spanned = true
	if sample.aheadMs >= fallBehindWindow.Milliseconds() && sample.shortfallMs <= 0 {
		sample.write = true
		return sample, false
	}
	if !sample.fell() {
		return sample, false
	}
	// Whether capacity is joining is read once by report, outside this sample.
	// A wait belongs on the pool, never inside Report's transaction: it would
	// hold the device lock, freeze now() and poison later writes on a read error.
	// Record the final made frontier on the ended playback row.
	sample.write = true
	return sample, true
}

// fell says a judged sample ends its playback: less than the window made ahead
// and production more than the slack behind real time over the span.
func (sample madeSample) fell() bool {
	return sample.aheadMs < fallBehindWindow.Milliseconds() && sample.shortfallMs > madeSlackMs
}

// endsSoon says a judged sample is heading for a fall-behind end: projected one
// report interval ahead, at the rate the film was made over the span the end
// decision measures and with the viewer playing on, it meets the end's own
// threshold. It is a forecast, not a precondition: a report that meets the
// threshold ends the playback whether or not one came before. The rate is
// clamped to [0, 1], so a fast span never projects an improvement, and a film
// keeping up projects onto itself.
func (sample madeSample) endsSoon() bool {
	elapsedMs := float64(sample.acrossMs + sample.shortfallMs)
	if elapsedMs <= 0 {
		return false // Not judged this report.
	}
	rate := min(max(float64(sample.acrossMs)/elapsedMs, 0), 1)
	lostMs := float64(ReportEvery.Milliseconds()) * (1 - rate)
	return float64(sample.aheadMs)-lostMs < float64(fallBehindWindow.Milliseconds()) && float64(sample.shortfallMs)+lostMs > madeSlackMs
}

type fallBehindNotice struct {
	sample  madeSample
	cause   string
	workers []string
}

// recordFallBehind writes the spec's slow record inside Report's transaction
// and returns the notice to log and count once the transaction commits.
func (service *Service) recordFallBehind(ctx context.Context, tx pgx.Tx, sample madeSample, since *time.Time) *fallBehindNotice {
	cause, workers := "machine", []string(nil)
	var spanStart time.Time
	if since != nil {
		spanStart = *since
	}
	if service.Making != nil && sample.valid {
		written, named, err := service.Making.MakeSlowIn(ctx, tx, sample.hash, "", spanStart)
		if err != nil {
			slog.Warn("recording that a conversion fell behind failed", "error", err)
		} else {
			cause, workers = written, named
		}
	}
	return &fallBehindNotice{sample: sample, cause: cause, workers: workers}
}

// emitFallBehind increments the operator counter once and logs one warning
// line after the report transaction has committed.
func (service *Service) emitFallBehind(notice *fallBehindNotice) {
	if notice == nil {
		return
	}
	transcode.CountFallBehind(notice.cause)
	attrs := []any{
		"spec", notice.sample.hash, "workers", notice.workers, "cause", notice.cause,
		"film_ahead_s", float64(notice.sample.aheadMs) / 1000,
		"made_s", float64(notice.sample.acrossMs) / 1000,
		"shortfall_s", float64(notice.sample.shortfallMs) / 1000,
	}
	if notice.cause == "store" {
		location := ""
		if service.Making != nil {
			location = service.Making.SegmentsURI
		}
		attrs = append(attrs, "made_location", location)
		slog.Warn("a conversion fell behind real time because the made location could not keep up and its playback ended", attrs...)
		return
	}
	slog.Warn("a conversion fell behind real time and its playback ended", attrs...)
}

// noteSlowEnd records an end the stream role itself found (a made location that
// refused writes or kept failing), counting it once and naming the made location
// in the operator's warning line.
func (service *Service) noteSlowEnd(ctx context.Context, hash, cause string) {
	written, workers := cause, []string(nil)
	location := ""
	if service.Making != nil {
		location = service.Making.SegmentsURI
		if recorded, named, err := service.Making.MakeSlow(ctx, hash, cause); err != nil {
			slog.Warn("recording that a conversion fell behind failed", "error", err)
		} else {
			written, workers = recorded, named
		}
	}
	transcode.CountFallBehind(written)
	if written == "store" {
		slog.Warn("a conversion fell behind real time because the made location could not keep up and its playback ended",
			"spec", hash, "workers", workers, "cause", written, "made_location", location)
		return
	}
	slog.Warn("a conversion fell behind real time and its playback ended",
		"spec", hash, "workers", workers, "cause", written)
}

func distance(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

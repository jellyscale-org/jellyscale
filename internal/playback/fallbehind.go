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

// fallBehindWindow is 20 s of film: the 10 s report interval, the 7 s hold and a
// margin. A film ahead under it, making more than three pieces short of real time
// over at least it, ends its playback before the picture freezes.
const fallBehindWindow = 20 * time.Second

// madeSample is what one report found of a re-encode: how much film is stored
// ahead of the position, and whether the film as a whole kept up over the span
// the row's sample started. It is written on the playback's row when it starts a sample.
type madeSample struct {
	valid bool // A re-encode's stream was read.
	hash  string
	// write says this sample starts the span the rate is judged over: the first
	// report, or one whose position jumped. Every other report keeps the sample
	// already on the row, so a span grows to the window rather than being reset
	// to the last ten seconds on every report.
	write  bool
	madeMs int64
	at     time.Time
	// aheadMs is the stored film ahead of the reported position; acrossMs and
	// shortfallMs are what the film made over the sample's span and how far short
	// of real time that was.
	aheadMs, acrossMs, shortfallMs int64
}

// madeSlackMs is the quantisation the rate is judged with. The made end counts
// whole 4 s pieces only, so over any span a film making exactly real time reads
// up to one piece short, plus the piece being stored when the report is read:
// three pieces leave room for both and a film at real time is never read as
// fallen behind.
const madeSlackMs = 3 * spec.SegmentSeconds * 1000

// fallBehind samples the playback's film from Postgres and says whether it fell behind: the run of stored pieces from
// the position the report carries, and the rate the film made over the span since the sample on the row, once that
// span is at least the window. A report that moves the position by more than the window starts a new sample: a seek is
// never read as a film that fell behind. The span is kept across reports, so a film that is a little under real time is
// told from one at real time by a shortfall that grows, not by one ten-second interval.
func (service *Service) fallBehind(ctx context.Context, rawPlan []byte, positionMs, lastPosition int64, before *int64, beforeAt *time.Time) (madeSample, bool) {
	var plan Plan
	if json.Unmarshal(rawPlan, &plan) != nil {
		return madeSample{}, false
	}
	stream, ok := plan.Streams[pictureStream]
	if !ok || !stream.Reencoded || service.Making == nil {
		return madeSample{}, false
	}
	layout := spec.EncodedLayout(stream.LengthMs * ticksPerMs)
	position := max(positionMs-stream.StreamStartMs, 0)
	from := int(position / (spec.SegmentSeconds * 1000))
	if layout.Count() > 0 {
		from = layout.At(position * ticksPerMs)
	}
	end, covered, err := service.Making.MadeRun(ctx, stream.Hash, from)
	if err != nil {
		slog.Warn("reading a film's made pieces failed; the playback is not judged this report", "error", err)
		return madeSample{}, false
	}
	if !covered {
		end = from // Nothing is stored ahead of the position.
	}
	at := func(segment int) int64 {
		if layout.Count() > 0 {
			if segment >= layout.Count() {
				return layout.End / ticksPerMs
			}
			start, _ := layout.Segment(segment)
			return start / ticksPerMs
		}
		return int64(segment) * spec.SegmentSeconds * 1000
	}
	sample := madeSample{valid: true, hash: stream.Hash, madeMs: at(end), at: time.Now()}
	sample.aheadMs = max(sample.madeMs-position, 0)
	if before == nil || beforeAt == nil || distance(positionMs, lastPosition) > fallBehindWindow.Milliseconds() {
		sample.write = true
		return sample, false
	}
	elapsed := time.Since(*beforeAt)
	if elapsed < fallBehindWindow {
		return sample, false
	}
	sample.acrossMs = sample.madeMs - *before
	sample.shortfallMs = elapsed.Milliseconds() - sample.acrossMs
	return sample, sample.aheadMs < fallBehindWindow.Milliseconds() && sample.shortfallMs > madeSlackMs
}

// noteFallBehind writes what ended the playback on the spec's record and the operator's line, and counts it once.
func (service *Service) noteFallBehind(ctx context.Context, tx pgx.Tx, rawPlan []byte, sample madeSample) {
	cause, workers := "machine", []string(nil)
	if service.Making != nil && sample.valid {
		written, named, err := service.Making.MakeSlowIn(ctx, tx, sample.hash, "")
		if err != nil {
			slog.Warn("recording that a conversion fell behind failed", "error", err)
		} else {
			cause, workers = written, named
		}
	}
	transcode.CountFallBehind(cause)
	slog.Warn("a conversion fell behind real time and its playback ended",
		"spec", sample.hash, "workers", workers, "cause", cause,
		"film_ahead_s", float64(sample.aheadMs)/1000, "made_s", float64(sample.acrossMs)/1000,
		"shortfall_s", float64(sample.shortfallMs)/1000)
}

// noteSlowEnd records an end the stream itself found: a made location that kept failing, or a job whose own slow_cause
// was the store. It counts once and says why in the operator's line.
func (service *Service) noteSlowEnd(ctx context.Context, hash, cause string) {
	written, workers := cause, []string(nil)
	if service.Making != nil {
		if recorded, named, err := service.Making.MakeSlow(ctx, hash, cause); err != nil {
			slog.Warn("recording that a conversion fell behind failed", "error", err)
		} else {
			written, workers = recorded, named
		}
	}
	transcode.CountFallBehind(written)
	slog.Warn("a conversion fell behind real time and its playback ended",
		"spec", hash, "workers", workers, "cause", written)
}

func distance(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

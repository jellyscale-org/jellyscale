package playback

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/people"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// fallBehindWindow is 20 s of film: the 10 s report interval, the 7 s hold and
// a margin. It is the shortest span production is judged over, the film ahead
// that lets a healthy span start afresh, and the seek that starts a new one.
const fallBehindWindow = 20 * time.Second

// recoveryWindow is ten whole pieces. A conversion at real time or better makes
// every whole piece that elapses, so over any window it loses under one piece;
// one at 0.86x or less loses one or more over a window this long.
const recoveryWindow = 10 * spec.SegmentSeconds * time.Second

// madeSlackMs is the quantisation slack: three 4 s pieces cover whole-segment
// boundaries, an in-flight upload and a shared pair's chunk sawtooth so a film
// keeping up at real time is never ended as fallen behind.
const madeSlackMs = 3 * spec.SegmentSeconds * 1000

// pieceMs is one piece of film: what a conversion at real time or better never
// loses over a window, and the loss that tells one still falling behind.
const pieceMs = spec.SegmentSeconds * 1000

// filmSpentMs is the film ahead under which the made film is spent: not a whole
// piece is made beyond the one playing, so the next piece is what the viewer
// waits for. Only a viewer this near a wait can be ended.
const filmSpentMs = pieceMs

// madeSample is what one report found of a re-encode: how much film is stored
// ahead of the reported position, and whether the film as a whole kept up over
// the span the playback row keeps.
type madeSample struct {
	valid   bool
	hash    string
	version int // Output version the plan was made on, for joining capacity.
	item    string
	write   bool // Writes span to the playback row.
	span    span // The span this report leaves.
	madeMs  int64
	at      time.Time

	aheadMs, acrossMs, shortfallMs int64
	spanned                        bool  // The span reached the window, so across and shortfall were judged.
	stepped                        bool  // Film is stored just past the made frontier, which steps over it where its own film reaches it.
	lostMs                         int64 // Film lost against real time since an earlier report found the film spent; 0 while none did.
	held                           bool  // A segment ask of the playback was held since the report before.
}

// joinDecision says how a report treats a sample that fell behind. joinCheck
// holds the end: the report leaves its transaction without writing, so joining
// capacity is read and waited for on the pool; joinSpared follows a join that
// resolved, so this report cannot end the playback; joinExpired follows no
// join, a wait that ran out or a read that failed, so the sample alone decides.
type joinDecision int

const (
	joinCheck joinDecision = iota
	joinSpared
	joinExpired
	joinOtherVersion
)

// fallBehind samples a live re-encode from Postgres alone (no film or store
// reads) and reports whether it fell behind real time. now is Postgres's clock
// from the same transaction, so replica clock skew never enters. row is the
// span the playback row kept, nil before a report anchored one.
//
// It never ends a playback when:
//   - the rest of the film is already made to its end;
//   - the viewer is paused;
//   - the viewer sought by more than the window, or back to film not made (starts a new span);
//   - the span is shorter than the 20 s window;
//   - a piece or more of film is made ahead of the viewer, however slowly it is made;
//   - no earlier report found the film spent, or less than a piece was lost since
//     one did: a dip that recovers is not an end.
func (service *Service) fallBehind(ctx context.Context, tx pgx.Tx, rawPlan []byte, positionMs, lastPosition int64, paused bool, now time.Time, row *span) (madeSample, bool) {
	return service.fallBehindForAudio(ctx, tx, rawPlan, "", "", positionMs, lastPosition, paused, now, row)
}

func (service *Service) fallBehindForAudio(ctx context.Context, tx pgx.Tx, rawPlan []byte, activeTrackID, activeRendID string, positionMs, lastPosition int64, paused bool, now time.Time, row *span) (madeSample, bool) {
	var plan Plan
	if json.Unmarshal(rawPlan, &plan) != nil {
		return madeSample{}, false
	}
	stream, ok := plan.activePlanStream()
	if !ok || !stream.Reencoded || service.Making == nil {
		return madeSample{}, false
	}
	videoWhole := false
	if stream.Spec.Prepared {
		// A prepared rendition stored whole is made already, so it never falls behind; one the sweep removed is made
		// again while the viewer waits, and is judged as any re-encode.
		whole, err := transcode.PreparedWhole(ctx, tx, stream.Hash)
		if err != nil {
			slog.Warn("reading whether a prepared rendition is whole failed; the playback is not judged this report", "error", err)
			return madeSample{}, false
		}
		videoWhole = whole
	}
	if videoWhole && !plan.isSeparateAudio() {
		return madeSample{}, false
	}
	layout := spec.EncodedLayout(stream.LengthMs * ticksPerMs)
	position := max(positionMs-stream.StreamStartMs, 0)
	from := int(position / (spec.SegmentSeconds * 1000))
	if layout.Count() > 0 {
		from = layout.At(position * ticksPerMs)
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
	var end int
	var stepped bool
	if videoWhole {
		end = layout.Count()
	} else {
		var covered bool
		var err error
		end, covered, stepped, err = service.Making.MadeRunIn(ctx, tx, stream.Hash, from)
		if err != nil {
			slog.Warn("reading a film's made pieces failed; the playback is not judged this report", "error", err)
			return madeSample{}, false
		}
		if !covered {
			end = from // Nothing is stored ahead of the reported position.
		}
	}
	sample := madeSample{valid: true, hash: stream.Hash, version: stream.OutputVersion, item: stream.Spec.Item, madeMs: atMs(end), at: now, stepped: stepped}
	// Dual-frontier check for separate video and audio: judge against the
	// trailing unfinished rendition so a stalled audio job is detected too.
	audioDone := true
	if plan.isSeparateAudio() {
		member, found := findPlanAudioMember(plan, activeTrackID, activeRendID)
		if !found {
			member, found = defaultPlanAudioMember(plan)
		}
		if found {
			if audioStream, ok := plan.Streams[member.Stream]; ok && audioStream.Hash != "" {
				audioWhole, err := transcode.PreparedWhole(ctx, tx, audioStream.Hash)
				if err != nil {
					slog.Warn("reading whether a prepared audio rendition is whole failed; the playback is not judged this report", "error", err)
					return madeSample{}, false
				}
				if audioWhole {
					audioDone = true
				} else {
					audioEnd, audioCovered, audioStepped, err := service.Making.MadeRunIn(ctx, tx, audioStream.Hash, from)
					if err != nil {
						slog.Warn("reading an audio stream's made pieces failed; judging video frontier only", "error", err)
					} else {
						if !audioCovered {
							audioEnd = from
						}
						audioDone = layout.Count() > 0 && audioEnd >= layout.Count()
						if !audioDone {
							audioMadeMs := atMs(audioEnd)
							if audioMadeMs < sample.madeMs || videoWhole {
								sample.madeMs = audioMadeMs
								sample.hash = audioStream.Hash
							}
							sample.stepped = sample.stepped || audioStepped
						}
					}
				}
			}
		}
	}
	sample.aheadMs = max(sample.madeMs-position, 0)
	// A film already made to its last segment on every active stream can never fall behind.
	videoDone := videoWhole || (layout.Count() > 0 && end >= layout.Count())
	if videoDone && audioDone {
		return sample, false
	}
	if sample.starts(row, paused, distance(positionMs, lastPosition)) {
		sample.restart()
		return sample, false
	}
	// A fallen sample keeps its span: report decides whether this one ends the
	// playback, and only an end writes the final made frontier to the row.
	return sample, sample.judge(*row)
}

// starts says this report begins the span afresh instead of judging the row's:
// there is none yet, the viewer paused or moved by more than the window, or the
// made frontier is below the one the span began at. That is a viewer who sought
// back into film that was never made, or film made that is gone: what was made
// since the span began reads as less than none, and nothing says a conversion fell
// behind.
func (sample madeSample) starts(row *span, paused bool, movedMs int64) bool {
	return row == nil || paused || movedMs > fallBehindWindow.Milliseconds() || sample.madeMs < row.since.madeMs
}

// here is the made frontier this report read, with its clock.
func (sample madeSample) here() anchor { return anchor{sample.madeMs, sample.at} }

// restart starts the span afresh at this report's frontier.
func (sample *madeSample) restart() {
	sample.span = span{since: sample.here()}
	sample.write = true
}

// lostSince is the film production fell behind real time since the anchor: the
// time that went by less the film made. It is a piece or more over any window
// only for a conversion slower than real time, as made frontiers are whole pieces.
func (sample madeSample) lostSince(from anchor) int64 {
	return sample.at.Sub(from.at).Milliseconds() - (sample.madeMs - from.madeMs)
}

// measure judges production over the span from the anchor.
func (sample *madeSample) measure(from anchor) {
	sample.acrossMs = sample.madeMs - from.madeMs
	sample.shortfallMs = sample.lostSince(from)
	sample.spanned = true
}

// judge measures the film made over the span the row keeps and says whether the
// playback fell behind. A span shorter than the window is not judged. Three
// things move the span, each written to the row (a fell sample writes nothing):
//
//   - A film that kept up with the window buffered ahead starts the span afresh,
//     so early fast surplus never hides a later slowdown.
//   - A recovery window that lost under a piece forgives the span: it starts
//     afresh where that window began. Only a conversion at real time or better
//     loses so little over ten pieces' time, so a dip that recovered, however
//     many came before, cannot add up to an end, and a conversion that keeps
//     running slow is told apart from it.
//   - A report that finds the film spent arms a checkpoint, and an end waits for a
//     later report that finds a whole piece lost since: a brief dip that drains
//     the film ahead is given the time to recover.
func (sample *madeSample) judge(row span) bool {
	sample.span = row
	if sample.at.Sub(row.since.at) < fallBehindWindow {
		return false
	}
	sample.measure(row.since)
	here := sample.here()
	if sample.aheadMs >= fallBehindWindow.Milliseconds() && sample.shortfallMs <= 0 {
		sample.span = span{since: here}
		sample.write = true
		return false
	}
	window := row.recovery
	if !window.set() {
		window = row.since
	}
	if sample.at.Sub(window.at) >= recoveryWindow {
		sample.span.recovery = here
		if sample.lostSince(window) < pieceMs {
			// The span restarts where the window began, not here, so a stall that
			// follows is judged by the next report and not left for one 20 s on.
			sample.span = span{since: window, recovery: here}
			sample.measure(window)
			sample.write = true
			return false
		}
	}
	if sample.aheadMs >= fallBehindWindow.Milliseconds() {
		sample.span.spent = anchor{}
	}
	if sample.aheadMs < filmSpentMs {
		if sample.span.spent.set() {
			sample.lostMs = sample.lostSince(sample.span.spent)
		} else {
			sample.span.spent = here
		}
	}
	fell := sample.fell()
	sample.write = !fell
	return fell
}

// fell says a judged sample ends its playback: the film made ahead is spent, an
// earlier report found it spent and a whole piece has been lost since, and
// production is more than the slack behind real time over the span. A viewer with
// film ahead is never ended, however slow the conversion: it plays until that
// film is spent, and a dip the film ahead covers cannot end it. One whose film is
// spent is ended only once a later report shows the conversion still behind.
func (sample madeSample) fell() bool {
	return sample.aheadMs < filmSpentMs && sample.lostMs >= pieceMs && sample.shortfallMs > madeSlackMs
}

// endsSoon says a judged sample is heading for a fall-behind end: projected one
// report interval ahead, at the rate the film was made over the span the end
// decision measures and with the viewer playing on, its film ahead is spent and
// production is more than the slack behind. It is a forecast, not a precondition:
// a report that meets the end's conditions ends the playback whether or not one
// came before. The rate is clamped to [0, 1], so a fast span never projects an
// improvement, and a film keeping up projects onto itself.
func (sample madeSample) endsSoon() bool {
	elapsedMs := float64(sample.acrossMs + sample.shortfallMs)
	if elapsedMs <= 0 {
		return false // Not judged this report.
	}
	rate := min(max(float64(sample.acrossMs)/elapsedMs, 0), 1)
	lostMs := float64(ReportEvery.Milliseconds()) * (1 - rate)
	return float64(sample.aheadMs)-lostMs < filmSpentMs && float64(sample.shortfallMs)+lostMs > madeSlackMs
}

// warns says a judged sample shows production falling behind real time, which
// the playback's client and the operator are told while the film made ahead may
// still last. It takes two pieces lost over the span: one for a conversion's
// start, as its first piece takes its time, and the one a conversion at real time
// never loses. warned is whether a warning stood at the report before; it then
// holds until under a piece is lost, so a dip that recovers clears it and a loss
// hovering at the threshold does not raise it again and again. A span not judged
// yet warns of nothing, and so clears the warning an earlier span raised. It is
// position-free, as the shortfall is, so a seek or a pause cannot raise it.
//
// Film stored just past the made frontier makes it step: two workers that each
// make under real time and together over it leave the frontier short of real time
// between two steps, by two pieces at two thirds of real time each and more as each
// makes less. A stepped report warns only past the slack an end takes, and an end
// still warns, as it is over the slack. It also warns where the end is forecast, so
// a pair that falls behind with little film made ahead is warned the report before
// its end. A pair making about 0.6x each or less can be warned though together it
// holds real time.
func (sample madeSample) warns(warned bool) bool {
	if !sample.spanned {
		return false
	}
	switch {
	case warned:
		return sample.shortfallMs >= pieceMs
	case sample.stepped:
		return sample.shortfallMs > madeSlackMs || sample.endsSoon()
	}
	return sample.shortfallMs >= 2*pieceMs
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
func (service *Service) emitFallBehind(log *slog.Logger, notice *fallBehindNotice, app string) {
	if notice == nil {
		return
	}
	transcode.CountFallBehind(people.AppKind(app), notice.cause)
	attrs := []any{
		"spec", notice.sample.hash, "workers", notice.workers, "cause", notice.cause,
		"film_ahead_s", float64(notice.sample.aheadMs) / 1000, "held", notice.sample.held,
		"made_s", float64(notice.sample.acrossMs) / 1000,
		"shortfall_s", float64(notice.sample.shortfallMs) / 1000,
	}
	if notice.cause == "store" {
		location := ""
		if service.Making != nil {
			location = service.Making.SegmentsURI
		}
		attrs = append(attrs, "made_location", location)
		log.Warn("a conversion fell behind real time because the made location could not keep up and its playback ended", attrs...)
		return
	}
	if notice.cause == "film" {
		log.Warn("a conversion fell behind real time because the film could not be read fast enough and its playback ended", attrs...)
		return
	}
	log.Warn("a conversion fell behind real time and its playback ended", attrs...)
}

// noteSlowEnd records an end the stream role itself found (a made location that
// refused writes or kept failing), counting it once and naming the made location
// in the operator's warning line.
func (service *Service) noteSlowEnd(ctx context.Context, link Link, hash, cause string) {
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
	transcode.CountFallBehind(people.AppKind(link.App), written)
	log := service.linkLog(link)
	if written == "store" {
		log.Warn("a conversion fell behind real time because the made location could not keep up and its playback ended",
			"spec", hash, "workers", workers, "cause", written, "made_location", location)
		return
	}
	log.Warn("a conversion fell behind real time and its playback ended",
		"spec", hash, "workers", workers, "cause", written)
}

func distance(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

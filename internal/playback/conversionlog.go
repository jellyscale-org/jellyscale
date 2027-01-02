package playback

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

func (service *Service) log() *slog.Logger {
	if service.Log == nil {
		return slog.Default()
	}
	return service.Log
}

// logStart writes the one line of a started playback. A converted one says why
// it converts and whether its delivery is made already, in progress or new. The
// playback, device, app, title, version, item and spec name it; no viewer or
// link does.
func (service *Service) logStart(ctx context.Context, who Who, app, playbackID, titleID string, chosen candidate, startMs int64, delivery string) {
	log := playbackLog(service.log(), playbackID, who.DeviceID, app)
	converted := chosen.conversion
	if converted == nil || service.Making == nil {
		log.Info("a playback started", "title", titleID, "version", chosen.version.ID, "kind", "file")
		return
	}
	hash := converted.made.Hash()
	if converted.separate != nil {
		hash = converted.separate.videoSpec.Hash()
	}
	start := converted.layout.At(startMs*ticksPerMs - converted.firstKeyframe)
	kind := "picture-as-it-is"
	if converted.reencoded {
		kind = "re-encode"
	}
	attrs := []any{"title", titleID, "version", chosen.version.ID, "item", converted.made.Item,
		"spec", hash, "output_version", spec.OutputVersion, "kind", kind, "cause", converted.why}
	if converted.separate != nil {
		attrs = append(attrs, "separate_audio", true)
	}
	if delivery == "" {
		var err error
		delivery, err = service.Making.Delivery(ctx, hash, start, converted.layout.Count())
		if err != nil {
			log.Warn("whether a playback's delivery is made already could not be read", append(attrs, "error", err)...)
			return
		}
	}
	switch delivery {
	case transcode.DeliveryMade:
		log.Info("a playback reuses a delivery already made", append(attrs, "delivery", delivery)...)
	case transcode.DeliveryInProgress:
		log.Info("a playback reuses a conversion in progress", append(attrs, "delivery", delivery)...)
	default:
		log.Info("a playback needs a new conversion", append(attrs, "delivery", delivery)...)
	}
}

// behindNotice is a fall-behind warning collected inside a report's transaction
// and logged only once it commits, so a rolled-back report leaves no warning for
// state Postgres never kept. A report that ends the playback collects one too,
// so a conversion already behind at its first qualifying report is warned
// before its end lines, as a stall that warned while buffered is warned again
// as it ends.
type behindNotice struct {
	playback string
	job      int64
	jobErr   error
	sample   madeSample
}

// fallingBehind collects the warning for a re-encode that makes film slower
// than real time over a judged span. It warns once per stall, marking the
// playback row in this transaction so every replica suppresses repeats; a
// report that finds production within a piece of real time, or a span begun
// afresh, clears the mark, so falling behind afresh warns again. The report that
// ends the playback warns whatever the mark says. Nil when this report is not one.
//
// The warning also flags the playback with the report's clock, for the
// operator's count of asks held after it. The flag goes with the mark, or sooner
// when an ask is counted, so a stall is counted once however many reports it
// outlasts.
func (service *Service) fallingBehind(ctx context.Context, tx pgx.Tx, playbackID string, sample madeSample, warned *time.Time) *behindNotice {
	if !sample.valid {
		return nil
	}
	if !sample.warns(warned != nil) {
		if warned != nil {
			// Recovered, or a span begun afresh by a pause or a seek: the next stall warns afresh, and is flagged afresh.
			if _, err := tx.Exec(ctx, `UPDATE playbacks SET behind_warned_at = NULL, behind_flagged_at = NULL WHERE id = $1::uuid`, playbackID); err != nil {
				slog.Warn("clearing a playback's falling-behind warning mark failed; it may not warn afresh", "error", err)
			}
		}
		return nil
	}
	if !sample.fell() {
		if warned != nil {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE playbacks SET behind_warned_at = now(), behind_flagged_at = $2::timestamptz WHERE id = $1::uuid`, playbackID, sample.at); err != nil {
			slog.Warn("marking a playback's falling-behind warning failed; it may warn again", "error", err)
		}
	}
	job, err := service.Making.WatchedJobIn(ctx, tx, playbackID, sample.hash)
	return &behindNotice{playback: playbackID, job: job, jobErr: err, sample: sample}
}

// emitBehind logs one collected fall-behind warning after its report committed.
func (service *Service) emitBehind(notice *behindNotice, deviceID, app string) {
	if notice == nil {
		return
	}
	attrs := []any{"job", notice.job, "spec", notice.sample.hash, "item", notice.sample.item,
		"film_ahead_s", float64(notice.sample.aheadMs) / 1000, "held", notice.sample.held, "made_s", float64(notice.sample.acrossMs) / 1000,
		"shortfall_s", float64(notice.sample.shortfallMs) / 1000}
	if notice.jobErr != nil {
		attrs = append(attrs, "job_error", notice.jobErr)
	}
	playbackLog(service.log(), notice.playback, deviceID, app).Warn("a conversion is falling behind real time; its playback ends if it stays behind", attrs...)
}

package playback

import (
	"context"
	"log/slog"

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

// logConversion says, once per Play of a converted version, why it converts and
// whether its delivery is made already, in progress or new. The playback, title,
// version, item and spec name it; no viewer, device or link does.
func (service *Service) logConversion(ctx context.Context, playbackID, titleID string, chosen candidate, startMs int64) {
	converted := chosen.conversion
	if converted == nil || service.Making == nil {
		return
	}
	hash := converted.made.Hash()
	start := converted.layout.At(startMs*ticksPerMs - converted.firstKeyframe)
	kind := "picture-as-it-is"
	if converted.reencoded {
		kind = "re-encode"
	}
	attrs := []any{"playback", playbackID, "title", titleID, "version", chosen.version.ID, "item", converted.made.Item,
		"spec", hash, "output_version", spec.OutputVersion, "kind", kind, "cause", converted.why}
	delivery, err := service.Making.Delivery(ctx, hash, start, converted.layout.Count())
	if err != nil {
		service.log().Warn("whether a playback's delivery is made already could not be read", append(attrs, "error", err)...)
		return
	}
	switch delivery {
	case transcode.DeliveryMade:
		service.log().Info("a playback reuses a delivery already made", append(attrs, "delivery", delivery)...)
	case transcode.DeliveryInProgress:
		service.log().Info("a playback reuses a conversion in progress", append(attrs, "delivery", delivery)...)
	default:
		service.log().Info("a playback needs a new conversion", append(attrs, "delivery", delivery)...)
	}
}

// behindNotice is a fall-behind warning collected inside a report's transaction
// and logged only once it commits, so a rolled-back report leaves no warning for
// state Postgres never kept. A report that ends the playback collects one too,
// so a conversion already behind at its first qualifying report is warned
// before its end lines.
type behindNotice struct {
	playback string
	job      int64
	jobErr   error
	sample   madeSample
}

// fallingBehind collects the warning for a re-encode that makes film slower
// than real time once less than the window of film stays ahead of the viewer:
// reports while at least the window is buffered warn nothing, however far
// behind making has fallen. Nil when this report is not one.
func (service *Service) fallingBehind(ctx context.Context, tx pgx.Tx, playbackID string, sample madeSample) *behindNotice {
	if !sample.valid || sample.shortfallMs <= madeSlackMs || sample.aheadMs >= fallBehindWindow.Milliseconds() {
		return nil
	}
	job, err := service.Making.WatchedJobIn(ctx, tx, playbackID, sample.hash)
	return &behindNotice{playback: playbackID, job: job, jobErr: err, sample: sample}
}

// emitBehind logs one collected fall-behind warning after its report committed.
func (service *Service) emitBehind(notice *behindNotice) {
	if notice == nil {
		return
	}
	attrs := []any{"playback", notice.playback, "job", notice.job, "spec", notice.sample.hash, "item", notice.sample.item,
		"film_ahead_s", float64(notice.sample.aheadMs) / 1000, "made_s", float64(notice.sample.acrossMs) / 1000,
		"shortfall_s", float64(notice.sample.shortfallMs) / 1000}
	if notice.jobErr != nil {
		attrs = append(attrs, "job_error", notice.jobErr)
	}
	service.log().Warn("a conversion is falling behind real time; its playback ends if it stays behind", attrs...)
}

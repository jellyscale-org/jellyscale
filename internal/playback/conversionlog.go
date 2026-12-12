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

// warnFallingBehind says a live re-encode makes film slower than real time while
// its viewer still has the window ahead, before a later report ends it. A report
// that ends the playback logs the end instead.
func (service *Service) warnFallingBehind(ctx context.Context, tx pgx.Tx, playbackID string, sample madeSample, fell bool) {
	if fell || !sample.valid || sample.shortfallMs <= madeSlackMs {
		return
	}
	job, err := service.Making.WatchedJobIn(ctx, tx, playbackID, sample.hash)
	if err != nil {
		service.log().Warn("reading a playback's job failed", "playback", playbackID, "spec", sample.hash, "error", err)
	}
	service.log().Warn("a conversion is falling behind real time; its playback ends if it stays behind",
		"playback", playbackID, "job", job, "spec", sample.hash, "item", sample.item,
		"film_ahead_s", float64(sample.aheadMs)/1000, "made_s", float64(sample.acrossMs)/1000,
		"shortfall_s", float64(sample.shortfallMs)/1000)
}

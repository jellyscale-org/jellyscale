package transcode

import (
	"context"
	"errors"
	"log/slog"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// deriveText reads the text of picture subtitle track index of the film and stores it.
// Whatever fails is the derived track's alone: the picture track stays listed and
// playable, so nothing here is library.MarkUnreadable, which hides a track from the
// film. A film that proves bad is remembered by the job's own row (permanent).
func (w *Worker) deriveText(ctx context.Context, source media.Source, films, assets store.Store, index int, log *slog.Logger) error {
	cues, err := w.Sources.ImageCues(ctx, source.ID)
	if err != nil {
		return err
	}
	stats, err := subtitles.DeriveText(ctx, source, films, assets, cues, w.Pictures, index, w.SubtitleTimeout, log)
	textDerivations.WithLabelValues(stats.Path, derivationResult(err)).Inc()
	if stats.Path != subtitles.PathNone {
		textDerivationFilmBytes.WithLabelValues(stats.Path).Add(float64(stats.FilmBytes))
	}
	return err
}

func derivationResult(err error) string {
	switch {
	case err == nil:
		return "stored"
	case errors.Is(err, subtitles.ErrBadFile):
		return "refused"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "failed"
	}
}

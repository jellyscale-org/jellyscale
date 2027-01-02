package subtitles

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
)

// fillByIndex makes the film's text and image tracks from a copy of the blocks
// its index leads to (library.CopySubtitleTracks), with the arguments of a read
// of the whole film, so the assets are the same. done is false where the whole
// film has to be read, and nothing is stored then: the index is not enough, or
// ffmpeg complained, which the whole read is left to judge. err is the store's,
// or the run's being ended.
func fillByIndex(ctx context.Context, src media.Source, films, textAssets, imageAssets store.Store, text, images []int, timeout, stall time.Duration, log *slog.Logger) (done bool, err error) {
	if src.Container != "mkv" || len(text)+len(images) == 0 {
		return false, nil
	}
	dir, err := os.MkdirTemp("", "subtitles-index-")
	if err != nil {
		return true, err
	}
	defer os.RemoveAll(dir)
	copied := filepath.Join(dir, "film.mkv")
	file, err := os.Create(copied)
	if err != nil {
		return true, err
	}
	defer file.Close()

	began := time.Now()
	runCtx, cancel := mediatool.WithTimeout(ctx, timeout)
	defer cancel()
	object := store.Object{Key: src.Key, Size: src.Size, ETag: src.ETag}
	streams := slices.Concat(text, images)
	// A run that was ended says why, and not what that made a read or ffmpeg
	// say of the film.
	ended := func() error {
		return fmt.Errorf("reading the film by its index: %w", context.Cause(runCtx))
	}
	err = library.CopySubtitleTracks(runCtx, films, object, streams, file)
	if err != nil && runCtx.Err() != nil {
		return true, ended()
	}
	if errors.Is(err, library.ErrIndexNotEnough) {
		log.Info("subtitle tracks are read from the whole film", "reason", err)
		return false, nil
	}
	if err != nil {
		return true, err
	}
	// The copy begins at its first subtitle, not where the film does, so the
	// film's own times are kept and its start taken off the text, as for a
	// read that makes both.
	args := sharedFFmpegArgs(copied, text, images, src, dir, false, true)
	if err := runFFmpegStalling(runCtx, args, stall, nil); err != nil {
		if runCtx.Err() != nil {
			return true, ended()
		}
		log.Warn("subtitle tracks are read from the whole film: the copy made by its index was not accepted", "error", err)
		return false, nil
	}
	putCtx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	if err := errors.Join(storeText(putCtx, textAssets, src, dir, text), storeImages(putCtx, imageAssets, src, dir, images)); err != nil {
		return true, err
	}
	log.Info("subtitle tracks made by the film's index", "text", text, "images", images, "duration", time.Since(began))
	return true, nil
}

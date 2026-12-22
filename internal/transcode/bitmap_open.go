package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

var (
	// ErrNotYetRead says the cues asked for are not stored yet: a worker reads them, and the
	// ask is answered once it has. Nothing waits for it.
	ErrNotYetRead = errors.New("the cues are not read yet")
	// ErrNoSuchWindow says the film has no window of the number asked for.
	ErrNoSuchWindow = errors.New("the film has no such window")
)

// OpenBitmapManifest opens the manifest of picture subtitle track index of the pinned copy,
// which lists the cues of the windows a worker has read so far. Without one it queues the
// worker's job, once for every viewer, and answers ErrNotYetRead at once.
func (jobs *Jobs) OpenBitmapManifest(ctx context.Context, titleID, copyID, token string, index int) (io.ReadCloser, error) {
	source, err := jobs.bitmapSource(ctx, titleID, copyID, token, index)
	if err != nil {
		return nil, err
	}
	body, _, err := jobs.Segments.Open(ctx, subtitles.BitmapManifestKey(source, index), 0, "")
	if !errors.Is(err, store.ErrNotFound) {
		return body, err
	}
	return nil, jobs.askBitmap(ctx, titleID, source, index, -1)
}

// OpenBitmapWindow opens the pack of window of the same track, and its size. A pack not stored
// yet is asked of the job to read next, however far into the film it is, and is ErrNotYetRead
// until it is: a viewer who seeks is not made to wait for the windows before it.
func (jobs *Jobs) OpenBitmapWindow(ctx context.Context, titleID, copyID, token string, index, window int) (io.ReadCloser, int64, error) {
	source, err := jobs.bitmapSource(ctx, titleID, copyID, token, index)
	if err != nil {
		return nil, 0, err
	}
	if window < 0 || window >= subtitles.BitmapWindowCount(bitmapLengthMs(source)) {
		return nil, 0, ErrNoSuchWindow
	}
	body, object, err := jobs.Segments.Open(ctx, subtitles.BitmapWindowKey(source, index, window), 0, "")
	if !errors.Is(err, store.ErrNotFound) {
		return body, object.Size, err
	}
	return nil, 0, jobs.askBitmap(ctx, titleID, source, index, window)
}

// bitmapSource is the pinned copy's file when it is the one the playback was made for and
// has a picture subtitle track of its own at index.
func (jobs *Jobs) bitmapSource(ctx context.Context, titleID, copyID, token string, index int) (media.Source, error) {
	sources := library.Sources{Pool: jobs.Pool, Made: jobs.SegmentsURI}
	source, found, err := sources.Source(ctx, titleID, copyID)
	if err != nil {
		return media.Source{}, err
	}
	if !found || source.ETag != token || !slices.Contains(subtitles.ImageTracks(source), index) {
		return media.Source{}, ErrUnreadable
	}
	return source, nil
}

// askBitmap queues the job that reads track index unless one is live, and puts window, if it is
// one, last in the windows the job reads first (see Worker.nextBitmapWindow). It never waits.
// A job that failed for the track's own reason is not queued again; the track is unreadable.
func (jobs *Jobs) askBitmap(ctx context.Context, titleID string, source media.Source, index, window int) error {
	key := subtitles.BitmapManifestKey(source, index)
	if reason, failed, err := failedForGood(ctx, jobs.Pool, key); err != nil || failed {
		if err == nil {
			err = fmt.Errorf("%w: %s", ErrUnreadable, reason)
		}
		return err
	}
	if err := enqueueJob(ctx, jobs.Pool, subtitleJob{Key: key, Kind: "track", Item: titleID, Source: source.ID, Index: index}, failureMemory); err != nil {
		return err
	}
	if window >= 0 {
		// Written only when it changes who is next, so that an app asking every second costs no write.
		_, err := jobs.Pool.Exec(ctx, `UPDATE subtitle_jobs SET wanted = array_append(array_remove(wanted, $2), $2)
			WHERE key = $1 AND wanted[cardinality(wanted)] IS DISTINCT FROM $2`, key, int32(window))
		if err != nil {
			return fromPool(err)
		}
	}
	Notify(ctx, jobs.Pool, subtitleHint)
	return ErrNotYetRead
}

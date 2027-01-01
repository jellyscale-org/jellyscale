package transcode

import (
	"context"
	"errors"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// A job that could not read its film counts no attempt: the file was moved, removed or changed, or storage was out of
// reach.

// readError is a failed job whose read of the film the store failed too, which ffmpeg's own error does not say. It
// unwraps to the job's failure alone, so how the job ends is not changed by it.
type readError struct{ job, read error }

func (e *readError) Error() string { return e.job.Error() }
func (e *readError) Unwrap() error { return e.job }

func withRead(ended, read error) error {
	if ended == nil || read == nil {
		return ended
	}
	return &readError{ended, read}
}

// filmUnread says whether a failed job could not read its film. A missing file is recorded as gone, as Play records
// it, and a changed one is checked again; either is worked on once a check or scan has seen it. A file the store failed
// to give keeps what is known of it, and is left alone for a while, as is one not found where nothing is listed. version is the file's that the job was made for, or "" for any. No answer from the store by
// answerBy counts as storage away.
func (w *Worker) filmUnread(ctx context.Context, answerBy time.Time, item, sourceID, version string, failed error) bool {
	if errors.Is(failed, library.ErrUnchecked) {
		return true
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	source, found, err := w.Sources.Source(ctx, item, sourceID)
	switch {
	case errors.Is(err, library.ErrUnchecked):
		return true
	case err != nil:
		w.Log.Error("finding a failed job's film failed", "source", sourceID, "error", err)
		return false
	case !found || version != "" && source.ETag != version:
		return true
	}
	var now store.Object
	films, err := w.Media(source.StoreURI)
	if err == nil {
		asking, answered := context.WithDeadline(ctx, answerBy)
		defer answered()
		now, err = films.Stat(asking, source.Key)
		if errors.Is(err, store.ErrNotFound) &&
			collection.RecordIfGone(asking, w.Pool, films, source.StoreURI, source.Key, source.ETag) {
			return true
		}
	}
	switch {
	case err == nil && now.ETag != source.ETag:
		if err := collection.Uncheck(ctx, w.Pool, source.ID, source.ETag); err != nil {
			w.Log.Error("having a changed file checked again failed", "source", source.ID, "error", err)
		}
		return true
	case errors.Is(failed, subtitles.ErrBadFile) && !errors.Is(err, store.ErrNotFound):
		// The film's own damage, though it may read like a fault of the store's: a track asking past the file's end.
		return false
	case err != nil || readFailed(failed, source.StoreURI):
		if err := collection.HoldCopy(ctx, w.Pool, source.ID); err != nil {
			w.Log.Error("holding jobs off a file the store did not give failed", "source", source.ID, "error", err)
		}
		return true
	}
	// Storage the job writes to may be out of reach instead, which is no fault of the film's either.
	return errors.Is(failed, store.ErrUnreachable) || errors.Is(failed, store.ErrTimeout)
}

// readFailed says whether the failure is the film store's.
func readFailed(failed error, films string) bool {
	var watched *readError
	var stored *storeError
	switch {
	case errors.As(failed, &watched):
		return true
	case errors.As(failed, &stored):
		return stored.uri == films
	}
	// A subtitle pass hands on its read's fault unmarked.
	for _, fault := range []error{store.ErrUnreachable, store.ErrTimeout, store.ErrRefused, store.ErrInterrupted, store.ErrFailed} {
		if errors.Is(failed, fault) {
			return true
		}
	}
	return false
}

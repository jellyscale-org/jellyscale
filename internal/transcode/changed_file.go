package transcode

import (
	"context"
	"errors"
	"io"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

// pinnedFilm asks every read of a film for the version a job is made for.
type pinnedFilm struct {
	store.Store
	version string
}

func (film pinnedFilm) Open(ctx context.Context, key string, from int64, _ string) (io.ReadCloser, store.Object, error) {
	return film.Store.Open(ctx, key, from, film.version)
}

// fileChanged has a copy checked again when a read of it, pinned to version,
// failed because the file changed. A failed read of a file beside it has that
// file checked again instead.
func (w *Worker) fileChanged(ctx context.Context, mediaSourceID, version string, failed error) {
	if !errors.Is(failed, store.ErrChanged) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	uncheck := func() error { return collection.Uncheck(ctx, w.Pool, mediaSourceID, version) }
	var beside *library.BesideReadError
	if errors.As(failed, &beside) {
		uncheck = func() error {
			return collection.UncheckBeside(ctx, w.Pool, beside.Source, beside.Path, beside.Version)
		}
	}
	if err := uncheck(); err != nil {
		w.Log.Error("having a changed file checked again failed", "source", mediaSourceID, "error", err)
	}
}

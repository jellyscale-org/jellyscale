package transcode

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// errImagesPending ends a bitmap job whose film has no index to read the track by and
// whose image tracks are not yet stored. The job runs again at the next ask once its
// failure is old enough (enqueueJob); it is the images job's wait, not a fault.
var errImagesPending = errors.New("the film's image tracks are not stored yet")

// storeBitmapCues reads picture subtitle track index of the film a window at a time and
// stores each window's pack and then the manifest that lists it, so that a pack
// answers as soon as the manifest names it. One job serves every viewer of the track.
// The window a viewer asked for last is read first (see nextBitmapWindow), then the first
// not yet read, and a run cut short goes on from the manifest it left. Never the whole
// track at once: a window is as much picture as one subtitle slot holds.
func (w *Worker) storeBitmapCues(ctx context.Context, source media.Source, films, assets store.Store, job subtitleJob, log *slog.Logger) error {
	ctx, stop := context.WithTimeout(ctx, cmp.Or(w.SubtitleTimeout, time.Hour))
	defer stop()
	cues, err := w.Sources.ImageCues(ctx, source.ID)
	if err != nil {
		return err
	}
	lengthMs := bitmapLengthMs(source)
	reader, err := subtitles.OpenImageTrack(ctx, films, assets, source, cues, job.Index, subtitles.ImageTrackOptions{
		FileStartMs: source.StartMs,
		LengthMs:    lengthMs,
		SlotBytes:   playback.LightMemory,
		Logger:      log,
		EnsureImages: func(ctx context.Context, src media.Source) error {
			return StartImageTracks(ctx, w.Pool, assets, job.Item, src)
		},
		SaveImageCues: func(ctx context.Context, src media.Source, refreshed library.ImageCues) error {
			_, err := w.Sources.SaveImageCues(ctx, src.ID, src.ETag, refreshed)
			return err
		},
	})
	if errors.Is(err, subtitles.ErrStoredImagesUnavailable) {
		gaveUp, askErr := imagesGaveUp(ctx, w.Pool, source, job.Index)
		switch {
		case askErr != nil:
			return askErr
		case gaveUp:
			return fmt.Errorf("%w: the film cannot give the track: %w", subtitles.ErrBadFile, err)
		}
		return fmt.Errorf("%w: %w", errImagesPending, err)
	}
	if err != nil {
		return filmsOwn(err)
	}

	run := bitmapRun{windows: subtitles.BitmapWindowCount(lengthMs), lengthMs: lengthMs}
	// What an earlier run stored stays listed. A manifest that can't be read is stored over.
	switch manifest, found, err := subtitles.ReadBitmapManifest(ctx, assets, job.Key); {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		log.Warn("the stored cue manifest can't be read; the track is read again", "error", err)
	case found:
		run.canvas, run.forced, run.ready, run.cues = manifest.Canvas, manifest.Forced, manifest.ReadyWindows, manifest.Cues
	}
	if run.windows == 0 {
		// A film with no length has no window to list; its canvas is still the track's own.
		first, err := reader.DecodeWindow(ctx, 0, subtitles.BitmapWindowMs)
		if err != nil {
			return filmsOwn(err)
		}
		run.canvas, run.forced = first.Canvas, first.Forced
		return run.store(ctx, assets, source, job.Index)
	}
	for {
		window, ok, err := w.nextBitmapWindow(ctx, job.Key, run)
		if err != nil || !ok {
			return err
		}
		start := int64(window) * subtitles.BitmapWindowMs
		decoded, err := reader.DecodeWindow(ctx, start, start+subtitles.BitmapWindowMs)
		if err != nil {
			return fmt.Errorf("window %d: %w", window, filmsOwn(err))
		}
		pack, windowCues, err := subtitles.BuildBitmapWindow(decoded.Cues, window)
		if err != nil {
			return fmt.Errorf("window %d: %w", window, err)
		}
		if err := subtitles.WriteBitmapWindow(ctx, assets, source, job.Index, window, pack); err != nil {
			return fromStore(source.AssetStoreURI, err)
		}
		if decoded.CanvasKnown || run.canvas.Width <= 0 || run.canvas.Height <= 0 {
			// A packet-less window's codec default is only a placeholder until
			// a real canvas arrives from stream metadata or a later packet.
			run.canvas = decoded.Canvas
		}
		run.forced = decoded.Forced
		run.add(window, windowCues)
		if err := run.store(ctx, assets, source, job.Index); err != nil {
			return err
		}
		if _, err := w.Pool.Exec(ctx, "UPDATE subtitle_jobs SET wanted = array_remove(wanted, $3) WHERE key = $1 AND worker = $2", job.Key, w.ID, int32(window)); err != nil {
			return fromPool(err)
		}
	}
}

// bitmapRun is what a job knows of the manifest it writes: the track's canvas and forced
// flag, once a window has given them, and the windows stored with their cues.
type bitmapRun struct {
	windows  int
	lengthMs int64
	canvas   subtitles.BitmapCanvas
	forced   bool
	ready    []int
	cues     []subtitles.BitmapCue
}

// add lists window as stored, with its cues in place of any listed before: a window a viewer
// asked for again is read again because its pack was gone.
func (run *bitmapRun) add(window int, cues []subtitles.BitmapCue) {
	run.cues = slices.DeleteFunc(run.cues, func(cue subtitles.BitmapCue) bool { return cue.Window == window })
	run.cues = append(run.cues, cues...)
	if !slices.Contains(run.ready, window) {
		run.ready = append(run.ready, window)
	}
}

func (run *bitmapRun) store(ctx context.Context, assets store.Store, source media.Source, index int) error {
	manifest := subtitles.BuildBitmapManifest(run.canvas, run.lengthMs, run.forced, run.ready, len(run.ready) == run.windows, run.cues)
	return fromStore(source.AssetStoreURI, subtitles.WriteBitmapManifest(ctx, assets, source, index, manifest))
}

// nextBitmapWindow is the window to read now: the one a viewer asked for last, which may
// be listed already when its pack was lost, else the first not listed. None is left to read
// when every window is.
func (w *Worker) nextBitmapWindow(ctx context.Context, key string, run bitmapRun) (window int, found bool, err error) {
	var wanted []int32
	if err := w.Pool.QueryRow(ctx, "SELECT wanted FROM subtitle_jobs WHERE key = $1 AND worker = $2", key, w.ID).Scan(&wanted); err != nil {
		return 0, false, fromPool(err)
	}
	for _, asked := range slices.Backward(wanted) {
		if int(asked) < run.windows {
			return int(asked), true, nil
		}
	}
	for window := range run.windows {
		if !slices.Contains(run.ready, window) {
			return window, true, nil
		}
	}
	return 0, false, nil
}

// imagesGaveUp says whether the job that stores the film's image tracks will not give track
// index until the film changes: it failed for the film's own reason, or it ended and left the
// track out (StartImageTracks). A track it has not stored yet, or is still storing, is not one.
func imagesGaveUp(ctx context.Context, pool *pgxpool.Pool, source media.Source, index int) (bool, error) {
	var state string
	var permanent bool
	var skipped []int32
	err := pool.QueryRow(ctx, "SELECT state, permanent, skipped FROM subtitle_jobs WHERE key = $1", subtitles.ImagesKey(source)).Scan(&state, &permanent, &skipped)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fromPool(err)
	}
	return (state == "failed" && permanent) || (state == "done" && slices.Contains(skipped, int32(index))), nil
}

// filmsOwn marks a read that failed because of the track itself, which no other try will
// change, as the file's fault (subtitles.ErrBadFile): the job ends for good and the viewer is
// told the track is unavailable. A store or database failure is left as it is.
func filmsOwn(err error) error {
	for _, own := range []error{library.ErrBlockTooLarge, library.ErrLookbackLimit, library.ErrUnknownPicture, library.ErrDamagedTrack, subtitles.ErrDecodedBudgetExceeded} {
		if errors.Is(err, own) {
			return fmt.Errorf("%w: %w", subtitles.ErrBadFile, err)
		}
	}
	return err
}

// bitmapLengthMs is the film's length on the cue clock, which the number of its windows follows.
func bitmapLengthMs(source media.Source) int64 {
	return source.RunTimeTicks / (ticksPerSecond / 1000)
}

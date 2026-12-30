package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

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
// worker's job, once for every viewer, and answers ErrNotYetRead at once. An incomplete
// manifest asks for the rest to be read when no job is live, and a job that failed for good
// refuses the track even when part of it is stored.
func (jobs *Jobs) OpenBitmapManifest(ctx context.Context, titleID, copyID, token string, index int) (io.ReadCloser, error) {
	return jobs.openBitmapManifest(ctx, titleID, copyID, token, index, false, 0)
}

// OpenBitmapManifestAt is OpenBitmapManifest seeding the job's wanted window
// from positionMs (on the version's own clock) only when no manifest exists
// yet, so a mid-film pick reads the viewer's current window first without
// later polls re-requesting stored windows or overtaking seeks.
func (jobs *Jobs) OpenBitmapManifestAt(ctx context.Context, titleID, copyID, token string, index int, positionMs int64) (io.ReadCloser, error) {
	return jobs.openBitmapManifest(ctx, titleID, copyID, token, index, true, positionMs)
}

func (jobs *Jobs) openBitmapManifest(ctx context.Context, titleID, copyID, token string, index int, hasPosition bool, positionMs int64) (io.ReadCloser, error) {
	source, err := jobs.bitmapSource(ctx, titleID, copyID, token, index)
	if err != nil {
		return nil, err
	}
	key := subtitles.BitmapManifestKey(source, index)
	if err := jobs.refuseBitmapFailedForGood(ctx, key); err != nil {
		return nil, err
	}
	window := -1
	if hasPosition {
		window = bitmapAskWindow(source, positionMs)
	}
	body, _, err := jobs.Segments.Open(ctx, key, 0, "")
	if errors.Is(err, store.ErrNotFound) {
		res, askErr := jobs.askBitmapResult(ctx, titleID, source, index, window, key)
		if errors.Is(askErr, ErrNotYetRead) {
			switch res {
			case enqueueFresh:
				if jobs.bitmapSourcePrepared(ctx, source, index) {
					CountSubtitleDelivery("bitmap", "warming")
				} else {
					CountSubtitleDelivery("bitmap", "cold")
				}
			case enqueuePromoted:
				CountSubtitleDelivery("bitmap", "warming")
			}
		}
		return nil, askErr
	}
	if err != nil {
		return nil, err
	}
	defer body.Close()
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	var header struct {
		Complete bool `json:"complete"`
	}
	if json.Unmarshal(raw, &header) == nil {
		if header.Complete {
			CountSubtitleDelivery("bitmap", "prepared")
		} else {
			if err := jobs.askBitmap(ctx, titleID, source, index, -1, key); err != nil && !errors.Is(err, ErrNotYetRead) && !errors.Is(err, ErrNoSubtitleWorker) && !errors.Is(err, ErrJobFailed) {
				return nil, err
			}
		}
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}

// bitmapAskWindow returns the cue window covering positionMs on the version's
// clock, clamped to [0, windowCount-1]. Window 0 and films with no windows
// return -1 because window 0 is already the worker's default read order.
func bitmapAskWindow(source media.Source, positionMs int64) int {
	count := subtitles.BitmapWindowCount(bitmapLengthMs(source))
	if count <= 1 {
		return -1
	}
	cueMs := positionMs - source.StartMs
	if cueMs < subtitles.BitmapWindowMs {
		return -1
	}
	return min(int(cueMs/subtitles.BitmapWindowMs), count-1)
}

// OpenBitmapWindow opens the pack of window of the same track, and its size. A pack not stored
// yet is asked of the job to read next, however far into the film it is, and is ErrNotYetRead
// until it is: a viewer who seeks is not made to wait for the windows before it. A job that
// failed for good refuses the track even when its pack is stored.
func (jobs *Jobs) OpenBitmapWindow(ctx context.Context, titleID, copyID, token string, index, window int) (io.ReadCloser, int64, error) {
	source, err := jobs.bitmapSource(ctx, titleID, copyID, token, index)
	if err != nil {
		return nil, 0, err
	}
	if window < 0 || window >= subtitles.BitmapWindowCount(bitmapLengthMs(source)) {
		return nil, 0, ErrNoSuchWindow
	}
	if err := jobs.refuseBitmapFailedForGood(ctx, subtitles.BitmapManifestKey(source, index)); err != nil {
		return nil, 0, err
	}
	windowKey := subtitles.BitmapWindowKey(source, index, window)
	body, object, err := jobs.Segments.Open(ctx, windowKey, 0, "")
	if !errors.Is(err, store.ErrNotFound) {
		return body, object.Size, err
	}
	return nil, 0, jobs.askBitmap(ctx, titleID, source, index, window, windowKey)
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
// A cue-less film whose images job gave up on the track is refused at once, not failed over
// and over while the images job's failure is still remembered.
func (jobs *Jobs) askBitmap(ctx context.Context, titleID string, source media.Source, index, window int, targetKey string) error {
	_, err := jobs.askBitmapResult(ctx, titleID, source, index, window, targetKey)
	return err
}

func (jobs *Jobs) askBitmapResult(ctx context.Context, titleID string, source media.Source, index, window int, targetKey string) (enqueueResult, error) {
	key := subtitles.BitmapManifestKey(source, index)
	if err := jobs.refuseBitmapFailedForGood(ctx, key); err != nil {
		return enqueueExisting, err
	}
	if err := jobs.refuseIfImagesGaveUp(ctx, source, index); err != nil {
		return enqueueExisting, err
	}
	res, err := enqueueJobResult(ctx, jobs.Pool, subtitleJob{Key: key, Kind: "track", Item: titleID, Source: source.ID, Index: index, Priority: SubtitlePriorityViewer, Location: source.StoreURI}, failureMemory)
	if err != nil {
		return enqueueExisting, err
	}
	if window >= 0 {
		// Written only when it changes who is next, so that an app asking every second costs no write.
		_, err := jobs.Pool.Exec(ctx, `UPDATE subtitle_jobs SET wanted = array_append(array_remove(wanted, $2), $2)
			WHERE key = $1 AND wanted[cardinality(wanted)] IS DISTINCT FROM $2`, key, int32(window))
		if err != nil {
			return enqueueExisting, fromPool(err)
		}
	}
	Notify(ctx, jobs.Pool, subtitleHint)
	return res, jobs.bitmapJobStatus(ctx, source, index, key, targetKey)
}

func (jobs *Jobs) bitmapJobStatus(ctx context.Context, source media.Source, index int, key, targetKey string) error {
	var state, reason string
	var permanent, alive, unclaimed, extracting, staleQueue bool
	err := jobs.Pool.QueryRow(ctx, `SELECT COALESCE(j.state, ''), COALESCE(j.error, ''), COALESCE(j.permanent, false), `+workerAliveSQL+`,
			COALESCE(j.state = 'queued' OR (j.state = 'running' AND j.lease_expires_at <= now()), false),
			EXISTS (SELECT 1 FROM subtitle_jobs WHERE state = 'running' AND lease_expires_at > now() AND kind NOT IN ('chapters', 'images')),
			COALESCE(j.created_at < now() - make_interval(secs => $3), false)
		FROM (SELECT 1) one LEFT JOIN subtitle_jobs j ON j.key = $2`,
		liveTiming("counted").Seconds(), key, queueTimeout.Seconds()).Scan(&state, &reason, &permanent, &alive, &unclaimed, &extracting, &staleQueue)
	if err != nil {
		return fromPool(err)
	}
	switch state {
	case "failed":
		if permanent {
			return fmt.Errorf("%w: %s", ErrUnreadable, reason)
		}
		// Waiting on the film's images job is recorded as a non-permanent failed row
		// aged past failureMemory so the next ask retries immediately; report pending
		// whenever the images job itself is still healthy and a live worker is running.
		if strings.HasPrefix(reason, errImagesPending.Error()) {
			return jobs.imagesPendingStatus(ctx, source, index)
		}
		return fmt.Errorf("%w: %s", ErrJobFailed, reason)
	case "done":
		// If the worker finished between Segments.Open and this check, tell the
		// caller to retry rather than reporting a spurious failure.
		if _, err := jobs.Segments.Stat(ctx, targetKey); err == nil {
			return ErrNotYetRead
		} else if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: its result is missing", ErrJobFailed)
		} else {
			return err
		}
	case "running":
		if alive && !unclaimed {
			return ErrNotYetRead
		}
		return ErrNoSubtitleWorker
	case "queued":
		if alive && (extracting || !staleQueue) {
			return ErrNotYetRead
		}
		return ErrNoSubtitleWorker
	default:
		if alive {
			return ErrNotYetRead
		}
		return ErrNoSubtitleWorker
	}
}

func (jobs *Jobs) imagesPendingStatus(ctx context.Context, source media.Source, index int) error {
	gaveUp, err := imagesGaveUp(ctx, jobs.Pool, source, index)
	if err != nil {
		return err
	}
	if gaveUp {
		return fmt.Errorf("%w: the film cannot give the track", ErrUnreadable)
	}
	var state, reason string
	var permanent, alive, unclaimed, imagesRunning, staleQueue bool
	err = jobs.Pool.QueryRow(ctx, `SELECT COALESCE(j.state, ''), COALESCE(j.error, ''), COALESCE(j.permanent, false), `+workerAliveSQL+`,
			COALESCE(j.state = 'queued' OR (j.state = 'running' AND j.lease_expires_at <= now()), false),
			EXISTS (SELECT 1 FROM subtitle_jobs WHERE kind = 'images' AND state = 'running' AND lease_expires_at > now()),
			COALESCE(j.created_at < now() - make_interval(secs => $3), false)
		FROM (SELECT 1) one LEFT JOIN subtitle_jobs j ON j.key = $2`,
		liveTiming("counted").Seconds(), subtitles.ImagesKey(source), queueTimeout.Seconds()).Scan(&state, &reason, &permanent, &alive, &unclaimed, &imagesRunning, &staleQueue)
	if err != nil {
		return fromPool(err)
	}
	switch state {
	case "running":
		if alive && !unclaimed {
			return ErrNotYetRead
		}
		return ErrNoSubtitleWorker
	case "queued":
		if alive && (imagesRunning || !staleQueue) {
			return ErrNotYetRead
		}
		return ErrNoSubtitleWorker
	case "failed":
		if permanent {
			return fmt.Errorf("%w: %s", ErrUnreadable, reason)
		}
		return fmt.Errorf("%w: %s", ErrJobFailed, reason)
	default:
		if alive {
			return ErrNotYetRead
		}
		return ErrNoSubtitleWorker
	}
}

// bitmapSourcePrepared reports whether decoding bitmap cues for track index
// avoids rereading the original source file (either because MKV cue points are
// indexed or because the extracted single-track image asset is already stored).
func (jobs *Jobs) bitmapSourcePrepared(ctx context.Context, source media.Source, index int) bool {
	sources := library.Sources{Pool: jobs.Pool, Made: jobs.SegmentsURI}
	if cues, err := sources.ImageCues(ctx, source.ID); err == nil && cues != nil && len(cues[index].Points) > 0 {
		return true
	}
	if jobs.Segments != nil {
		if _, err := jobs.Segments.Stat(ctx, subtitles.ImageKey(source, index)); err == nil {
			return true
		}
	}
	return false
}

func (jobs *Jobs) refuseBitmapFailedForGood(ctx context.Context, key string) error {
	reason, failed, err := failedForGood(ctx, jobs.Pool, key)
	if err != nil || !failed {
		return err
	}
	return fmt.Errorf("%w: %s", ErrUnreadable, reason)
}

// refuseIfImagesGaveUp refuses a track that can only be read from the film's stored
// image track once the images job has permanently failed or left it out.
func (jobs *Jobs) refuseIfImagesGaveUp(ctx context.Context, source media.Source, index int) error {
	sources := library.Sources{Pool: jobs.Pool}
	cues, err := sources.ImageCues(ctx, source.ID)
	if err != nil {
		return fromPool(err)
	}
	if cues != nil && len(cues[index].Points) > 0 {
		return nil
	}
	if cues == nil && source.Container == "mkv" {
		// An older reading may not have stored the cue index yet; only
		// OpenImageTrack can tell whether the film's own cues serve the track.
		return nil
	}
	gaveUp, err := imagesGaveUp(ctx, jobs.Pool, source, index)
	if err != nil {
		return err
	}
	if !gaveUp {
		return nil
	}
	return fmt.Errorf("%w: the film cannot give the track", ErrUnreadable)
}

package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// OpenDerivedWebVTT opens the WebVTT read from PGS track index of the pinned
// copy, which a worker makes on the first ask and every ask after it takes from
// the store. Only this ask queues the job: listing a film's tracks never does.
// The send can outlive the wait for the job.
func (jobs *Jobs) OpenDerivedWebVTT(waiting, sending context.Context, titleID, copyID, token string, index int) (io.ReadCloser, error) {
	sources := library.Sources{Pool: jobs.Pool, Made: jobs.SegmentsURI}
	source, found, err := sources.Source(waiting, titleID, copyID)
	if err != nil {
		return nil, err
	}
	if !found || source.ETag != token {
		return nil, ErrUnreadable
	}
	if _, ok := subtitles.OCRPack(source, index); !ok {
		return nil, ErrUnreadable
	}
	key := subtitles.DerivedKey(source, index)
	body, _, err := jobs.Segments.Open(sending, key, 0, "")
	if err == nil {
		CountSubtitleDelivery("derived", "prepared")
		return body, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	CountSubtitleDelivery("derived", "cold")
	if reason, failed, err := failedForGood(waiting, jobs.Pool, key); err != nil || failed {
		if err == nil {
			err = fmt.Errorf("%w: %s", ErrUnreadable, reason)
		}
		return nil, err
	}
	job := subtitleJob{Key: key, Kind: "track", Item: titleID, Source: source.ID, Index: index, Priority: SubtitlePriorityViewer, Location: source.StoreURI}
	if err := awaitSubtitleJob(waiting, jobs.Pool, jobs.Hub, job, true); err != nil {
		return nil, err
	}
	body, _, err = jobs.Segments.Open(sending, key, 0, "")
	if errors.Is(err, store.ErrNotFound) {
		// Lost since the job put it, which is no fault of the film: the job runs again once its row is old enough (enqueueJob).
		return nil, fmt.Errorf("%w: its result is missing", ErrJobFailed)
	}
	return body, err
}

// failedForGood says whether the job of key ended for a reason that is the
// film's own, and why. Such a failure is remembered for as long as the daily
// sweep keeps the row, a day, and not for failureMemory: the film would be read
// and decoded again by every ask to fail the same way. awaitJob queues a failed
// row again once it is that old, so a failure for good must be seen first.
func failedForGood(ctx context.Context, pool *pgxpool.Pool, key string) (reason string, failed bool, err error) {
	err = pool.QueryRow(ctx, `SELECT COALESCE(error, '') FROM subtitle_jobs WHERE key = $1 AND state = 'failed' AND permanent`, key).Scan(&reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return reason, err == nil, fromPool(err)
}

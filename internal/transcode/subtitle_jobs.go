package transcode

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// A subtitle job is a track somebody wants and the asset store doesn't have
// yet. Any role asks for one with FetchSubtitle; a worker takes it and puts the
// track in the asset store. Extractions have capacity of their own, apart from
// the transcode slots, because jellyfin-web asks for a subtitle once and does
// not retry.

// subtitleHint wakes workers when a job is queued and waiters when one ends.
const subtitleHint = "subtitle"

const (
	// subtitleAttempts is how many times a lease may be lost, with the worker
	// gone, before the track is given up on.
	subtitleAttempts = 3
	// subtitleWaitLimit stops a request that outlives the longest extraction (a
	// pass of two runs, an hour each) and a wait in the queue.
	subtitleWaitLimit = 3 * time.Hour
	// subtitleSlots is how many extractions a worker runs at once, so a burst
	// of tracks can't use up CPU, connections or the object store.
	subtitleSlots = 4
	// failedJobMemory is how long the daily sweep keeps a failed job's row, which is how long a
	// failure for good is remembered (the sweep's "1 day").
	failedJobMemory = 24 * time.Hour
	// imageSlots is how many films' image tracks a worker extracts at once.
	// Nobody waits on one and its read is the whole film, up to an hour, so it
	// takes no subtitle slot either: a few burnt films must not hold up a viewer's
	// text track.
	imageSlots = 2
	// proactiveSlots is how many speculative jobs, subtitle passes and one film's
	// chapter pictures, a worker runs at once when idle.
	proactiveSlots = 1
)

// Priority levels on subtitle_jobs. Lower numbers are claimed first;
// viewer-requested work (0) always preempts speculative work (> 0).
const (
	SubtitlePriorityViewer      int16 = 0
	SubtitlePriorityNextEpisode int16 = 5
	SubtitlePriorityProactive   int16 = 10
	SubtitlePriorityPictures    int16 = 14
	SubtitlePriorityBackfill    int16 = 20
)

// errProactiveYield cancels a running speculative subtitle preparation job
// when a live viewer playback, transcode, or viewer subtitle extraction needs
// resources or I/O. The job is requeued with its priority intact.
var errProactiveYield = fmt.Errorf("background preparation yielded to live work: %w", library.ErrMadeWay)

var (
	// ErrNoSubtitleWorker means no worker is running to extract the track.
	ErrNoSubtitleWorker = errors.New("no worker is running to extract the subtitle track")
	// ErrUnreadable means the file can't be read for good (or the job was given
	// up on): asking again gets the same answer.
	ErrUnreadable = errors.New("the subtitle track could not be read")
	// ErrJobFailed means the job failed for a reason that may pass (the store, a
	// signal, a full disk). A job that failed within failureMemory is not run
	// again, so a failing one isn't run for every request, but a later ask is.
	ErrJobFailed = errors.New("the subtitle job failed")
)

// WorkerAlive says whether a process with the worker role has reported lately.
// Unlike the transcode check it doesn't need slots or a transcode store.
func WorkerAlive(ctx context.Context, pool *pgxpool.Pool) (alive bool, err error) {
	err = pool.QueryRow(ctx, "SELECT "+workerAliveSQL, liveTiming("counted").Seconds()).Scan(&alive)
	return alive, err
}

// workerAliveSQL takes the seconds a report counts for as $1.
const workerAliveSQL = `EXISTS (SELECT 1 FROM transcode_nodes
	WHERE roles ~ '(^|,)worker(,|$)' AND NOT draining AND seen_at > now() - make_interval(secs => $1))`

// FetchSubtitle returns stream index of src. A cached track is read at once.
// Otherwise it queues a job and waits for the
// track to appear in the asset store, for as long as a live worker is on it.
// A job queued behind busy workers waits its turn, because jellyfin-web doesn't
// ask twice. With no worker, or a job unclaimed while no extraction is running
// anywhere (a worker from before subtitle jobs), it gives up after queueTimeout
// with ErrNoSubtitleWorker rather than leave the viewer waiting on nothing.
//
// A text track inside the film is extracted by the film's pass job, which
// writes every such track from one read, so whoever asks for whichever track
// waits for the same job. A track the pass did not store, one ffmpeg could not
// extract, is ErrUnreadable. A file beside the film has a job of its own.
func FetchSubtitle(ctx context.Context, pool *pgxpool.Pool, hub *Hub, assets store.Store, itemID string, src media.Source, index int) (subtitles.Track, error) {
	key := subtitles.Key(src, index)
	if track, found, err := subtitles.Read(ctx, assets, key); found || err != nil {
		return track, fromStore(src.AssetStoreURI, err)
	}
	if subtitles.Unreadable(src, index) {
		return subtitles.Track{}, fmt.Errorf("%w: ffmpeg could not extract it", ErrUnreadable)
	}
	job := subtitleJob{Key: key, Kind: "track", Item: itemID, Source: src.ID, Index: index, Priority: SubtitlePriorityViewer, Location: src.StoreURI}
	if _, beside := subtitles.External(src, index); !beside && slices.Contains(subtitles.TextTracks(src), index) {
		job.Key = subtitles.PassKey(src)
	}
	if err := awaitJob(ctx, pool, hub, job); err != nil {
		return subtitles.Track{}, err
	}
	// Only now is the store worth asking: a job that says done has put it.
	track, found, err := subtitles.Read(ctx, assets, key)
	if err == nil && !found {
		err = fmt.Errorf("%w: its result is missing", ErrUnreadable)
	}
	return track, fromStore(src.AssetStoreURI, err)
}

// OpenWebVTT opens the pinned copy's text track, using the existing shared
// extraction pass on a cache miss. A text subtitle file beside the film is
// opened from the job of its own, which reads that file and never the film. The
// send can outlive the wait for the job.
func (jobs *Jobs) OpenWebVTT(waiting, sending context.Context, titleID, copyID, token string, index int) (io.ReadCloser, error) {
	sources := library.Sources{Pool: jobs.Pool, Made: jobs.SegmentsURI}
	source, found, err := sources.Source(waiting, titleID, copyID)
	if err != nil {
		return nil, err
	}
	if !found || source.ETag != token {
		return nil, ErrUnreadable
	}
	if file, beside := subtitles.External(source, index); beside {
		if !file.IsTextSubtitleStream {
			return nil, ErrUnreadable
		}
		return jobs.openBesideWebVTT(waiting, sending, titleID, source, index)
	}
	if !slices.Contains(subtitles.TextTracks(source), index) {
		return nil, ErrUnreadable
	}
	body, err := jobs.openStoredWebVTT(waiting, sending, source, index)
	if err == nil {
		CountSubtitleDelivery("webvtt", "prepared")
		return body, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	job := subtitleJob{Key: subtitles.PassKey(source), Kind: "track", Item: titleID, Source: source.ID, Index: index, Priority: SubtitlePriorityViewer, Location: source.StoreURI}
	if err := awaitSubtitleJobWithCold(waiting, jobs.Pool, jobs.Hub, job, true, "webvtt"); err != nil {
		return nil, err
	}
	body, _, err = jobs.Segments.Open(sending, subtitles.WebVTTKey(source, index), 0, "")
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrUnreadable
	}
	return body, err
}

// openBesideWebVTT opens the WebVTT of the text subtitle file beside the film that
// stream index of source is. The file has a job of its own, which stores the result
// or fails: a result that is missing once the job is done was lost since, which is
// no fault of the file, and the job runs again once it is old enough (enqueueJob).
func (jobs *Jobs) openBesideWebVTT(waiting, sending context.Context, titleID string, source media.Source, index int) (io.ReadCloser, error) {
	body, err := jobs.openStoredWebVTT(waiting, sending, source, index)
	if err == nil {
		CountSubtitleDelivery("webvtt", "prepared")
		return body, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if subtitles.Unreadable(source, index) {
		return nil, fmt.Errorf("%w: ffmpeg could not extract it", ErrUnreadable)
	}
	job := subtitleJob{Key: subtitles.Key(source, index), Kind: "track", Item: titleID, Source: source.ID, Index: index, Priority: SubtitlePriorityViewer, Location: source.StoreURI}
	if err := awaitSubtitleJobWithCold(waiting, jobs.Pool, jobs.Hub, job, true, "webvtt"); err != nil {
		return nil, err
	}
	body, err = jobs.openStoredWebVTT(waiting, sending, source, index)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: its result is missing", ErrJobFailed)
	}
	return body, err
}

// CachedWebVTT reports whether the WebVTT text for subtitle stream index of
// copyID is already stored (either as a standalone object or in the bundle) so
// an in-session stream move can keep it without needing a live worker.
func (jobs *Jobs) CachedWebVTT(ctx context.Context, titleID, copyID, token string, index int, derived bool) (bool, error) {
	if jobs.Segments == nil {
		return false, nil
	}
	sources := library.Sources{Pool: jobs.Pool, Made: jobs.SegmentsURI}
	source, found, err := sources.Source(ctx, titleID, copyID)
	if err != nil {
		return false, err
	}
	if !found || source.ETag != token {
		return false, nil
	}
	if derived {
		return subtitles.Exists(ctx, jobs.Segments, subtitles.DerivedKey(source, index)), nil
	}
	body, err := jobs.openStoredWebVTT(ctx, ctx, source, index)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_ = body.Close()
	return true, nil
}

// openStoredWebVTT opens the WebVTT that a job stored for text track index of
// source, with the send's context. A bundle stored without its WebVTT, or whose
// WebVTT was removed (a worker from before it was stored left only the bundle),
// still holds the text: no film read. A track with neither is store.ErrNotFound.
func (jobs *Jobs) openStoredWebVTT(waiting, sending context.Context, source media.Source, index int) (io.ReadCloser, error) {
	body, _, err := jobs.Segments.Open(sending, subtitles.WebVTTKey(source, index), 0, "")
	if !errors.Is(err, store.ErrNotFound) {
		return body, err
	}
	track, found, err := subtitles.Read(waiting, jobs.Segments, subtitles.Key(source, index))
	switch {
	case err != nil:
		return nil, err
	case !found:
		return nil, store.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(track.VTT)), nil
}

// FetchSup makes sure PGS track index of src is in the asset store as a .sup
// file (see subtitles.SupKey), asking a worker to copy it out of the film if
// not, and returns the object's key. As for a text track, one job serves
// everyone who asks.
func FetchSup(ctx context.Context, pool *pgxpool.Pool, hub *Hub, assets store.Store, itemID string, src media.Source, index int) (string, error) {
	key := subtitles.SupKey(src, index)
	if subtitles.Exists(ctx, assets, key) {
		return key, nil
	}
	if err := awaitJob(ctx, pool, hub, subtitleJob{Key: key, Kind: "sup", Item: itemID, Source: src.ID, Index: index, Priority: SubtitlePriorityViewer, Location: src.StoreURI}); err != nil {
		return "", err
	}
	if !subtitles.Exists(ctx, assets, key) {
		return "", fmt.Errorf("%w: its result is missing", ErrUnreadable)
	}
	return key, nil
}

// FetchFonts returns the hash of each font attached to src by attachment index
// (see subtitles.FontKey), asking a worker to take them out of the film if they
// are not in the asset store. One job serves the whole film, however many fonts
// it has and whoever asks.
func FetchFonts(ctx context.Context, pool *pgxpool.Pool, hub *Hub, assets store.Store, itemID string, src media.Source) (map[int]string, error) {
	if fonts, found, err := subtitles.ReadFonts(ctx, assets, src); found || err != nil {
		return fonts, fromStore(src.AssetStoreURI, err)
	}
	err := awaitJob(ctx, pool, hub, subtitleJob{Key: subtitles.FontsKey(src.ID, src.ETag), Kind: "fonts", Item: itemID, Source: src.ID, Priority: SubtitlePriorityViewer, Location: src.StoreURI})
	if err != nil {
		return nil, err
	}
	fonts, found, err := subtitles.ReadFonts(ctx, assets, src)
	if err == nil && !found {
		err = fmt.Errorf("%w: its result is missing", ErrUnreadable)
	}
	return fonts, fromStore(src.AssetStoreURI, err)
}

// StartFonts asks for src's fonts to be taken out of the film, without waiting
// for them, if they have not been (see FetchFonts). With lost, the fonts job
// runs again even if it ended a moment ago, because a font it stored is gone.
func StartFonts(ctx context.Context, pool *pgxpool.Pool, assets store.Store, itemID string, src media.Source, lost bool) error {
	if !lost {
		if _, found, err := subtitles.ReadFonts(ctx, assets, src); found || err != nil {
			return err
		}
	}
	memory := failureMemory
	if lost {
		memory = 0
	}
	if err := enqueueJob(ctx, pool, subtitleJob{Key: subtitles.FontsKey(src.ID, src.ETag), Kind: "fonts", Item: itemID, Source: src.ID, Priority: SubtitlePriorityViewer, Location: src.StoreURI}, memory); err != nil {
		return err
	}
	Notify(ctx, pool, subtitleHint)
	return nil
}

// StartImageTracks asks for the image tracks inside src's file (PGS, VobSub, DVB)
// to be stored in the asset store, without waiting for them, as a play
// that burns one does: a run that begins mid-film then draws the cue showing at
// its cut from the stored track, not by reading the film from where the cue began.
// One job reads the film once and stores every such track, whoever asks and
// however many tracks the film has. It asks for none that is stored, none the
// film cannot give (left out by an earlier job that ended, or a job that failed
// for the film's own reason; both end with a new file), and none while a job for
// the film is live or has just failed, as for a font.
func StartImageTracks(ctx context.Context, pool *pgxpool.Pool, assets store.Store, itemID string, src media.Source) error {
	missing := slices.Clone(subtitles.ImageTracks(src))
	var err error
	missing = slices.DeleteFunc(missing, func(index int) bool {
		if err != nil {
			return false
		}
		_, statErr := assets.Stat(ctx, subtitles.ImageKey(src, index))
		if statErr != nil && !errors.Is(statErr, store.ErrNotFound) {
			err = statErr
		}
		return statErr == nil
	})
	if err != nil {
		return fromStore(src.AssetStoreURI, err)
	}
	if len(missing) == 0 {
		return nil
	}
	key := subtitles.ImagesKey(src)
	var state string
	var permanent bool
	var skipped []int32
	err = pool.QueryRow(ctx, "SELECT state, permanent, skipped FROM subtitle_jobs WHERE key = $1", key).Scan(&state, &permanent, &skipped)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fromPool(err)
	case state == "failed" && permanent:
		return nil
	case state == "done":
		missing = slices.DeleteFunc(missing, func(index int) bool { return slices.Contains(skipped, int32(index)) })
		if len(missing) == 0 {
			return nil
		}
	}
	if err := enqueueJob(ctx, pool, subtitleJob{Key: key, Kind: "images", Item: itemID, Source: src.ID, Priority: SubtitlePriorityViewer, Location: src.StoreURI}, failureMemory); err != nil {
		return err
	}
	Notify(ctx, pool, subtitleHint)
	return nil
}

type enqueueResult int

const (
	enqueueExisting enqueueResult = iota
	enqueuePromoted
	enqueueFresh
)

// enqueueJob queues job unless one is live. If a live (queued or running) job
// exists with a lower urgency (higher numeric priority), its priority is
// promoted via LEAST without duplicating or interrupting the job. A viewer
// request (priority 0) immediately retries a transient failure from a
// speculative job (priority > 0) instead of waiting failureMemory.
func enqueueJob(ctx context.Context, pool *pgxpool.Pool, job subtitleJob, memory time.Duration) error {
	_, err := enqueueJobResult(ctx, pool, job, memory)
	return err
}

// enqueueJobResult is enqueueJob reporting whether the call created/reset a job
// (enqueueFresh), promoted an active speculative job (enqueuePromoted), or left
// an existing job unchanged (enqueueExisting).
func enqueueJobResult(ctx context.Context, pool *pgxpool.Pool, job subtitleJob, memory time.Duration) (enqueueResult, error) {
	var code int
	err := pool.QueryRow(ctx, `WITH prev AS (SELECT state, priority FROM subtitle_jobs WHERE key = $1)
		INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (key) DO UPDATE SET
			state = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN 'queued' ELSE subtitle_jobs.state END,
			worker = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN NULL ELSE subtitle_jobs.worker END,
			attempts = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN 0 ELSE subtitle_jobs.attempts END,
			error = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN NULL ELSE subtitle_jobs.error END,
			permanent = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN false ELSE subtitle_jobs.permanent END,
			ended_at = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN NULL ELSE subtitle_jobs.ended_at END,
			lease_expires_at = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN NULL ELSE subtitle_jobs.lease_expires_at END,
			created_at = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN now() ELSE subtitle_jobs.created_at END,
			skipped = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN '{}' ELSE subtitle_jobs.skipped END,
			priority = CASE WHEN subtitle_jobs.state IN ('done', 'failed') THEN EXCLUDED.priority ELSE LEAST(subtitle_jobs.priority, EXCLUDED.priority) END,
			location = COALESCE(NULLIF(EXCLUDED.location, ''), subtitle_jobs.location)
		WHERE (subtitle_jobs.state IN ('done', 'failed') AND subtitle_jobs.ended_at < now() - make_interval(secs => $8))
		   OR (subtitle_jobs.state = 'failed' AND NOT subtitle_jobs.permanent AND subtitle_jobs.priority > 0 AND EXCLUDED.priority = 0)
		   OR (subtitle_jobs.state IN ('queued', 'running') AND EXCLUDED.priority < subtitle_jobs.priority)
		RETURNING CASE
			WHEN COALESCE((SELECT state FROM prev) IN ('queued', 'running'), false)
			     AND COALESCE((SELECT priority FROM prev), 0) > $6
				THEN 1
			ELSE 2
		END`,
		job.Key, job.Kind, job.Item, job.Source, job.Index, job.Priority, job.Location, memory.Seconds()).Scan(&code)
	if errors.Is(err, pgx.ErrNoRows) {
		return enqueueExisting, nil
	}
	return enqueueResult(code), fromPool(err)
}

// awaitJob queues job unless one is live and waits for it to be done.
func awaitJob(ctx context.Context, pool *pgxpool.Pool, hub *Hub, job subtitleJob) error {
	return awaitSubtitleJobWithCold(ctx, pool, hub, job, false, "")
}

// awaitSubtitleJob is awaitJob with pendingOK allowing a caller whose own wait
// deadline expired while a live worker is actively running the job (or busy
// extracting another viewer's subtitle job) to receive ErrNotYetRead instead
// of context.DeadlineExceeded.
func awaitSubtitleJob(ctx context.Context, pool *pgxpool.Pool, hub *Hub, job subtitleJob, pendingOK bool) error {
	return awaitSubtitleJobWithCold(ctx, pool, hub, job, pendingOK, "")
}

// awaitSubtitleJobWithCold is awaitSubtitleJob recording a single "cold"
// delivery metric when coldKind is non-empty and enqueueJobFresh starts a new
// extraction (avoiding double counts on repeated 503 polls of an active job).
func awaitSubtitleJobWithCold(ctx context.Context, pool *pgxpool.Pool, hub *Hub, job subtitleJob, pendingOK bool, coldKind string) error {
	waitCtx, cancel := context.WithTimeout(ctx, subtitleWaitLimit)
	defer cancel()
	wake, unsubscribe := hub.Subscribe(subtitleHint)
	defer unsubscribe()
	enqueue := func() error {
		res, err := enqueueJobResult(waitCtx, pool, job, failureMemory)
		if err == nil && coldKind != "" {
			switch res {
			case enqueueFresh:
				CountSubtitleDelivery(coldKind, "cold")
			case enqueuePromoted:
				CountSubtitleDelivery(coldKind, "warming")
			}
		}
		return err
	}
	if err := enqueue(); err != nil {
		return err
	}
	Notify(waitCtx, pool, subtitleHint)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var stuckSince, lastActive time.Time
	for {
		turnFrom(waitCtx) // Each round is a query that may hang; the wait itself is no stall.
		var state, reason string
		var permanent, alive, unclaimed, extracting bool
		// A running job whose lease has lapsed is as good as queued.
		err := pool.QueryRow(waitCtx, `SELECT COALESCE(j.state, ''), COALESCE(j.error, ''), COALESCE(j.permanent, false), `+workerAliveSQL+`,
				COALESCE(j.state = 'queued' OR (j.state = 'running' AND j.lease_expires_at <= now()), false),
				EXISTS (SELECT 1 FROM subtitle_jobs WHERE state = 'running' AND lease_expires_at > now() AND kind NOT IN ('chapters', 'images'))
			FROM (SELECT 1) one LEFT JOIN subtitle_jobs j ON j.key = $2`, liveTiming("counted").Seconds(), job.Key).Scan(&state, &reason, &permanent, &alive, &unclaimed, &extracting)
		if err != nil {
			// A round that raced the end of the caller's hold right after a healthy check
			// still means the job is progressing; a stalled DB query leaves lastActive old.
			if pendingOK && errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) && !lastActive.IsZero() && time.Since(lastActive) < 2*time.Second {
				return ErrNotYetRead
			}
			return fromPool(err)
		}
		switch state {
		case "":
			if err := enqueue(); err != nil { // Swept while we waited.
				return err
			}
		case "done":
			return nil
		case "failed":
			if !permanent {
				return fmt.Errorf("%w: %s", ErrJobFailed, reason)
			}
			return fmt.Errorf("%w: %s", ErrUnreadable, reason)
		}
		active := alive && ((state == "running" && !unclaimed) || (state == "queued" && extracting))
		if active {
			lastActive = time.Now()
		} else {
			lastActive = time.Time{}
		}
		switch {
		case alive && (!unclaimed || extracting):
			stuckSince = time.Time{}
		case stuckSince.IsZero():
			stuckSince = time.Now()
		case time.Since(stuckSince) > queueTimeout:
			return ErrNoSubtitleWorker
		}
		select {
		case <-wake:
		case <-ticker.C:
		case <-waitCtx.Done():
			if pendingOK && active && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return ErrNotYetRead
			}
			return waitCtx.Err()
		}
	}
}

type subtitleJob struct {
	Key, Kind, Item, Source string
	Index                   int
	Priority                int16
	Location                string
	peer                    *subtitleJob
	pace                    *store.Pace // Nil unless a read limit holds the job.
}

func (j subtitleJob) keys() []string {
	if j.peer == nil {
		return []string{j.Key}
	}
	return []string{j.Key, j.peer.Key}
}

func peerSubtitleKey(key string) string {
	switch {
	case strings.HasSuffix(key, "/text"):
		return strings.TrimSuffix(key, "/text") + "/images"
	case strings.HasSuffix(key, "/images"):
		return strings.TrimSuffix(key, "/images") + "/text"
	default:
		return ""
	}
}

// subtitleWatermark describes the durable completion watermark to stamp once a
// subtitle job reaches its final state while still holding its lease.
type subtitleWatermark struct {
	kind      string // "text", "images", or "beside"
	sourceID  string
	etag      string
	sideKey   string
	sideToken string
	sideIndex int
}

// RunSubtitles claims subtitle jobs until ctx ends, up to four at a time,
// separately from the transcode slots, and waits for its extractions to end.
// The film's image tracks are claimed here too, on imageSlots of their own, and
// speculative proactive preparation (priority > 0) runs in a separate
// idle-yielding slot so live viewer work is never starved.
func (w *Worker) RunSubtitles(ctx context.Context) {
	var running sync.WaitGroup
	running.Add(2)
	go func() {
		defer running.Done()
		w.runJobs(ctx, "images", imageSlots)
	}()
	go func() {
		defer running.Done()
		w.runJobs(ctx, "proactive", proactiveSlots)
	}()
	w.runJobs(ctx, "viewer", subtitleSlots)
	running.Wait()
}

// runJobs claims the jobs of one queue: "images", "proactive", or
// "viewer" (the viewer-requested kinds a request waits on).
func (w *Worker) runJobs(ctx context.Context, queue string, n int) {
	w.setID()
	slots := make(chan struct{}, n)
	var running sync.WaitGroup
	defer running.Wait()
	kind := map[string]string{"viewer": "subtitles", "images": "image_tracks", "proactive": "proactive_subtitles"}[queue]
	wake, unsubscribe := w.Hub.Subscribe(subtitleHint)
	defer unsubscribe()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case slots <- struct{}{}:
			jobCtx, session, held := w.subtitleContext(ctx)
			var job subtitleJob
			var ok bool
			var err error
			if held && !w.isDraining() {
				if queue == "proactive" {
					job, ok, err = w.claimProactiveSubtitle(ctx, session)
				} else {
					job, ok, err = w.claimSubtitle(ctx, queue, session)
				}
			}
			if err != nil && ctx.Err() == nil {
				w.Log.Error("claiming a subtitle job failed", "error", err)
			}
			if ok {
				if queue == "viewer" || queue == "images" {
					w.yieldProactive(errProactiveYield)
				}
				running.Add(1)
				label := kind
				if job.Kind == "chapters" {
					label = "chapter_images"
				}
				go func() {
					defer running.Done()
					defer func() { <-slots }()
					extractions.WithLabelValues(label).Inc()
					defer extractions.WithLabelValues(label).Dec()
					w.runSubtitle(ctx, jobCtx, job)
				}()
				continue
			}
			<-slots
		case <-ctx.Done():
			return
		}
		select {
		case <-wake:
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// setID gives the worker the ID Run would, whichever loop starts first.
func (w *Worker) setID() {
	w.idOnce.Do(func() {
		if w.ID == "" {
			w.ID = fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
		}
		w.initCapacity()
	})
}

// subtitleContext is the context a job claimed now runs in, and the session it is
// claimed for: the worker's own while it has one, which ends when another replica
// forgets the worker, so that its extractions end with its jobs; the process's
// when no Present keeps the worker's row. held is false while a worker that has
// a row may not claim, as for a transcode job (jobContext).
func (w *Worker) subtitleContext(ctx context.Context) (jobCtx context.Context, session string, held bool) {
	w.heldMu.Lock()
	present := w.held != nil
	w.heldMu.Unlock()
	if !present {
		return ctx, "", true
	}
	jobCtx, held = w.jobContext()
	if !held {
		return nil, "", false
	}
	return jobCtx, sessionOf(jobCtx), true
}

// claimSubtitle takes a queued job, or one whose worker stopped renewing its
// lease, ordered by priority then FIFO. A job whose lease has been lost
// subtitleAttempts times is failed instead, since whatever it does is killing
// its workers. Image-track jobs and viewer jobs are claimed apart and exclude
// speculative proactive work (priority > 0), so live viewer requests always
// preempt speculative work.
func (w *Worker) claimSubtitle(ctx context.Context, queue string, session string) (subtitleJob, bool, error) {
	if err := w.failLostSubtitleJobs(ctx); err != nil {
		return subtitleJob{}, false, err
	}
	var job subtitleJob
	err := w.Pool.QueryRow(ctx, `UPDATE subtitle_jobs SET state = 'running', worker = $1, attempts = attempts + 1,
			lease_expires_at = now() + make_interval(secs => $2)
		WHERE `+registeredIn("$1", "$4::text")+` AND key = (SELECT key FROM subtitle_jobs WHERE (state = 'queued' OR (state = 'running' AND lease_expires_at <= now()))
				AND priority = 0
				AND (CASE WHEN kind = 'images' THEN kind ELSE 'viewer' END) = $3
			ORDER BY priority, created_at FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING key, kind, item_id, source_id, idx, priority, location`, w.ID, w.lease().Seconds(), queue, session).
		Scan(&job.Key, &job.Kind, &job.Item, &job.Source, &job.Index, &job.Priority, &job.Location)
	if errors.Is(err, pgx.ErrNoRows) {
		return job, false, nil
	}
	return job, err == nil, err
}

func (w *Worker) failLostSubtitleJobs(ctx context.Context) error {
	_, err := w.Pool.Exec(ctx, `UPDATE subtitle_jobs SET state = 'failed', permanent = true, error = 'the worker stopped renewing its lease', ended_at = now()
		WHERE state = 'running' AND lease_expires_at <= now() AND attempts >= $1`, subtitleAttempts)
	return err
}

func (w *Worker) hasLiveTranscode() bool {
	w.liveMu.Lock()
	defer w.liveMu.Unlock()
	for _, job := range w.live {
		if !job.prepare {
			return true
		}
	}
	return false
}

func (w *Worker) isNASLocation(location string) bool {
	return location != "" && w.StorageClasses[location] == "nas"
}

// turnLocations lists the locations where one background read of a whole film
// runs at a time, which are shared storage and storage with a read limit, and of
// those the shared storage, which is left to viewers while they watch.
func (w *Worker) turnLocations() (turns, shared []string) {
	turns, shared = []string{}, []string{}
	for name, class := range w.StorageClasses {
		if class == "nas" {
			turns, shared = append(turns, name), append(shared, name)
		}
	}
	for name, limit := range w.ReadLimits {
		if limit > 0 && w.StorageClasses[name] != "nas" {
			turns = append(turns, name)
		}
	}
	slices.Sort(turns)
	slices.Sort(shared)
	return turns, shared
}

// isFullFileSubtitleKey says whether the job takes a location's one background
// read: it reads over a whole film, as chapter pictures do seeking all through
// it, or it reads a title's picture.
func isFullFileSubtitleKey(kind, key string) bool {
	return kind == "chapters" || kind == "images" || kind == "sup" || kind == "pictures" || strings.HasSuffix(key, "/text") || strings.HasSuffix(key, "/images")
}

func (w *Worker) chapterSettings() library.ChapterSettings {
	return library.ChapterSettings{Locations: w.ChapterLocations, MadeBudget: w.Budget}
}

// queueChapterImages queues the chapter pictures that are to be made or removed.
// Workers that declare different films locations would queue and remove each
// other's, so none is queued while they disagree.
func (w *Worker) queueChapterImages(ctx context.Context) error {
	disagree, err := FilmsDisagree(ctx, w.Pool, w.Locations)
	if err != nil || disagree {
		return err
	}
	settings := w.chapterSettings()
	for _, location := range settings.Locations {
		if w.away(ctx, location) {
			settings.Away = append(settings.Away, location)
		}
	}
	return library.EnqueueChapterImages(ctx, w.Pool, settings)
}

// dropUnwantedSubtitleJobs removes the speculative passes queued for a location
// before its prepareSubtitles setting ruled them out. Left queued they would
// hold backfill back everywhere; allowed again, backfill queues them again.
func (w *Worker) dropUnwantedSubtitleJobs(ctx context.Context) error {
	if len(w.NoEmbeddedPrep)+len(w.NoBesidePrep) == 0 {
		return nil
	}
	dropped, err := w.Pool.Exec(ctx, `DELETE FROM subtitle_jobs
		WHERE priority > 0 AND kind NOT IN ('chapters', 'pictures')
			AND (state = 'queued' OR (state = 'running' AND lease_expires_at <= now()))
			AND location = ANY(CASE WHEN kind IN ('images', 'sup') OR key LIKE '%/text' OR key LIKE '%/images'
				THEN $1::text[] ELSE $2::text[] END)`, w.NoEmbeddedPrep, w.NoBesidePrep)
	if err == nil && dropped.RowsAffected() > 0 {
		w.Log.Info("dropped queued subtitle passes that prepareSubtitles no longer allows", "count", dropped.RowsAffected())
	}
	return err
}

// chaptersWait is when no chapter picture is started, and the one being made is
// stopped: while anyone watches, and while there are subtitles a viewer waits
// for, or will want next, to be made. At shared or limited storage a running
// scan does the same: a picture stopped there costs the one frame in hand, where
// holding its read would run into the frame's own time limit.
var chaptersWait = fmt.Sprintf(`(%s OR EXISTS (SELECT 1 FROM subtitle_jobs sooner
	WHERE sooner.kind <> 'chapters' AND sooner.priority < %d
		AND (sooner.state = 'queued' OR (sooner.state = 'running' AND sooner.lease_expires_at > now()))))`,
	collection.PlayingSQL, library.ChapterPriority)

// claimProactiveSubtitle claims one speculative subtitle preparation job
// (priority > 0) when this worker is idle. Blocked NAS locations (active
// unpaused playback or an already-running full-file read on that location) are
// filtered directly in SQL so ready local and beside-text jobs are never
// starved behind blocked NAS work. A non-blocking pg_try_advisory_xact_lock
// serializes NAS full-file claims per location without risking AB-BA deadlocks.
func (w *Worker) claimProactiveSubtitle(ctx context.Context, session string) (subtitleJob, bool, error) {
	if w.isDraining() || w.hasLiveTranscode() {
		return subtitleJob{}, false, nil
	}
	if err := w.failLostSubtitleJobs(ctx); err != nil {
		return subtitleJob{}, false, err
	}
	if err := w.dropUnwantedSubtitleJobs(ctx); err != nil {
		return subtitleJob{}, false, err
	}
	turns, shared := w.turnLocations()
	limited := slices.DeleteFunc(slices.Clone(turns), func(name string) bool { return w.ReadLimits[name] <= 0 })
	// Do not start speculative prep while live viewer subtitle or transcode work is active on the cluster.
	var viewerBusy, playing, holdChapters, scanning bool
	if err := w.Pool.QueryRow(ctx, `SELECT `+viewerBusySQL+`,
		$1::boolean AND `+collection.PlayingSQL+`, `+chaptersWait+`, `+collection.ScanningSQL,
		len(shared) > 0).Scan(&viewerBusy, &playing, &holdChapters, &scanning); err != nil {
		return subtitleJob{}, false, err
	}
	if viewerBusy {
		return subtitleJob{}, false, nil
	}
	var job subtitleJob
	var copyFirst string         // a location to offer a copy before its backlog pass
	offered := map[string]bool{} // locations offered one in this claim
	claim := func(tx pgx.Tx) error {
		// A count a Play asked for gets the turn before backlog passes do.
		asked := []string{}
		for _, location := range turns {
			waits, err := collection.ScanAsked(ctx, tx, location)
			if err != nil {
				return err
			}
			if waits {
				asked = append(asked, location)
			}
		}
		// Filling in the start times of films read before they were stored goes before
		// passes for new films, backlog passes and chapter pictures. A title's picture
		// does not wait for it: its job reads one small file, not a whole film.
		filling, err := collection.StartTimesFilling(ctx, tx)
		if err != nil {
			return err
		}
		waitFrom := SubtitlePriorityBackfill
		if filling {
			kept, err := collection.StartTimesKept(ctx, tx, slices.Collect(maps.Keys(w.StorageClasses)))
			if err != nil {
				return err
			}
			if !kept {
				waitFrom = SubtitlePriorityProactive
			}
		}
		rows, err := tx.Query(ctx, `SELECT j.key, j.kind, j.item_id, j.source_id, j.idx, j.priority, j.location
			FROM subtitle_jobs j
			WHERE (j.state = 'queued' OR (j.state = 'running' AND j.lease_expires_at <= now()))
				AND j.priority > 0
				AND NOT (j.kind = 'chapters' AND $10::boolean)
				AND NOT (
					COALESCE(j.location = ANY($1::text[]), false)
					AND (j.kind IN ('chapters', 'images', 'sup', 'pictures') OR j.key LIKE '%/text' OR j.key LIKE '%/images')
					AND (
						($2::boolean AND j.location = ANY($3::text[]))
						OR $7::boolean
						OR EXISTS (
							SELECT 1 FROM subtitle_jobs other
							WHERE other.state = 'running' AND other.lease_expires_at > now()
								AND other.location = j.location
								AND (other.kind IN ('chapters', 'images', 'sup', 'pictures') OR other.key LIKE '%/text' OR other.key LIKE '%/images')
						)
						OR EXISTS (
							SELECT 1 FROM peak_scans s JOIN media_sources m ON m.reading_id = s.id
							WHERE m.location = j.location AND s.worker IS NOT NULL AND s.lease_expires_at > clock_timestamp()
						)
						OR (j.priority > $5 AND j.location = ANY($4::text[]))
						OR (j.location = ANY($6::text[]) AND `+collection.CopyReadSQL("j.location")+`)
						OR ($8::boolean AND j.kind <> 'pictures' AND (j.priority >= $9 OR j.kind = 'chapters'))
					)
				)
			ORDER BY j.priority,
				(SELECT m.added_at FROM media_sources m WHERE j.kind = 'chapters' AND m.id::text = j.source_id) DESC,
				j.created_at, j.key
			LIMIT 32`, turns, playing, shared, asked, SubtitlePriorityNextEpisode, limited, scanning,
			filling, waitFrom, holdChapters)
		if err != nil {
			return err
		}
		candidates, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (subtitleJob, error) {
			var c subtitleJob
			err := row.Scan(&c.Key, &c.Kind, &c.Item, &c.Source, &c.Index, &c.Priority, &c.Location)
			return c, err
		})
		if err != nil {
			return err
		}
		taken := map[string]bool{}
		for _, cand := range candidates {
			if cand.Priority == SubtitlePriorityBackfill && isFullFileSubtitleKey(cand.Kind, cand.Key) &&
				!offered[cand.Location] && w.copiesTakeTurns(cand.Location) {
				var last bool
				if err := tx.QueryRow(ctx, "SELECT "+copiesWentLastSQL, cand.Location).Scan(&last); err != nil {
					return err
				}
				// Decided before the turn is locked, so the preparer finds it free.
				if !last {
					copyFirst = cand.Location
					return pgx.ErrNoRows
				}
			}
			if slices.Contains(turns, cand.Location) && isFullFileSubtitleKey(cand.Kind, cand.Key) {
				if taken[cand.Location] {
					continue
				}
				free, err := collection.TakeReadTurn(ctx, tx, cand.Location, slices.Contains(limited, cand.Location))
				if err != nil {
					return err
				}
				if !free {
					taken[cand.Location] = true
					continue
				}
			}
			var claimed subtitleJob
			err := tx.QueryRow(ctx, `UPDATE subtitle_jobs SET state = 'running', worker = $1, attempts = attempts + 1,
					lease_expires_at = now() + make_interval(secs => $2)
				WHERE key = (
					SELECT key FROM subtitle_jobs
					WHERE `+registeredIn("$1", "$3::text")+` AND key = $4
						AND (state = 'queued' OR (state = 'running' AND lease_expires_at <= now()))
						AND priority > 0
					FOR UPDATE SKIP LOCKED
					LIMIT 1
				)
				RETURNING key, kind, item_id, source_id, idx, priority, location`,
				w.ID, w.lease().Seconds(), session, cand.Key).
				Scan(&claimed.Key, &claimed.Kind, &claimed.Item, &claimed.Source, &claimed.Index, &claimed.Priority, &claimed.Location)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			// Coalesce a queued speculative complementary pass (/text + /images)
			// for the same source version so both share a single full-file read
			// while keeping leases, watermarks, and failure outcomes independent.
			// Both updates use FOR UPDATE SKIP LOCKED so concurrent replicas
			// never AB-BA deadlock on complementary pairs.
			if peerKey := peerSubtitleKey(claimed.Key); peerKey != "" {
				var peer subtitleJob
				peerErr := tx.QueryRow(ctx, `UPDATE subtitle_jobs SET state = 'running', worker = $1, attempts = attempts + 1,
						lease_expires_at = now() + make_interval(secs => $2)
					WHERE key = (
						SELECT key FROM subtitle_jobs
						WHERE `+registeredIn("$1", "$3::text")+` AND key = $4 AND source_id = $5
							AND (state = 'queued' OR (state = 'running' AND lease_expires_at <= now()))
							AND priority > 0
						FOR UPDATE SKIP LOCKED
						LIMIT 1
					)
					RETURNING key, kind, item_id, source_id, idx, priority, location`,
					w.ID, w.lease().Seconds(), session, peerKey, claimed.Source).
					Scan(&peer.Key, &peer.Kind, &peer.Item, &peer.Source, &peer.Index, &peer.Priority, &peer.Location)
				if peerErr == nil {
					claimed.peer = &peer
				} else if !errors.Is(peerErr, pgx.ErrNoRows) {
					return peerErr
				}
			}
			job = claimed
			return nil
		}
		return pgx.ErrNoRows
	}
	for {
		copyFirst = ""
		err := pgx.BeginFunc(ctx, w.Pool, claim)
		// The backlog's turn goes to a due copy if one can be queued now; with none
		// due, no room or no idle worker, the pass is claimed at once.
		if location := copyFirst; location != "" {
			offered[location] = true
			if err := w.prepareAt(ctx, location); err != nil && ctx.Err() == nil {
				w.Log.Warn("offering a subtitle pass's turn to a copy failed; the pass takes it", "location", location, "error", err)
			}
			continue
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return subtitleJob{}, false, nil
		}
		return job, err == nil, err
	}
}

func (w *Worker) registerProactiveCancel(key string, cancel context.CancelCauseFunc) {
	w.registerProactiveCancelPeer(key, "", cancel)
}

func (w *Worker) registerProactiveCancelPeer(key, peerKey string, cancel context.CancelCauseFunc) {
	w.proactiveMu.Lock()
	if w.proactiveCancels == nil {
		w.proactiveCancels = map[string]context.CancelCauseFunc{}
	}
	w.proactiveCancels[key] = cancel
	if peerKey != "" {
		if w.proactivePeers == nil {
			w.proactivePeers = map[string]string{}
		}
		w.proactivePeers[key] = peerKey
	}
	w.proactiveMu.Unlock()
	// Re-check after registration so a drain or live transcode that raced
	// between claim and registration never drops the yield signal.
	if w.isDraining() {
		cancel(errDraining)
	} else if w.hasLiveTranscode() {
		w.yieldProactive(errProactiveYield)
	}
}

func (w *Worker) shouldYieldProactiveCluster(ctx context.Context, job subtitleJob) bool {
	if w.Pool == nil {
		return false
	}
	checkNASPlayback := w.isNASLocation(job.Location) && isFullFileSubtitleKey(job.Kind, job.Key)
	chapters := job.Kind == "chapters"
	turns, _ := w.turnLocations()
	checkScan := chapters && slices.Contains(turns, job.Location)
	var yield bool
	err := w.Pool.QueryRow(ctx, `SELECT COALESCE((SELECT bool_and(priority > 0) FROM subtitle_jobs WHERE key = ANY($1::text[]) AND worker = $2 AND state = 'running'), false)
		AND (
			EXISTS (SELECT 1 FROM subtitle_jobs WHERE priority = 0 AND kind <> 'chapters' AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now())))
			OR EXISTS (SELECT 1 FROM transcode_jobs WHERE NOT prepare AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now())))
			OR ($3::boolean AND `+collection.PlayingSQL+`)
			OR ($4::boolean AND `+chaptersWait+`)
			OR ($5::boolean AND `+collection.ScanningSQL+`)
		)`, job.keys(), w.ID, checkNASPlayback, chapters, checkScan).Scan(&yield)
	return err == nil && yield
}

// viewerWaits says whether a viewer has asked for what a running speculative
// job is making, which raises its priority to theirs.
func (w *Worker) viewerWaits(ctx context.Context, job subtitleJob) bool {
	var waits bool
	err := w.Pool.QueryRow(ctx, `SELECT COALESCE(bool_or(priority = 0), false) FROM subtitle_jobs
		WHERE key = ANY($1::text[]) AND worker = $2 AND state = 'running'`, job.keys(), w.ID).Scan(&waits)
	return err == nil && waits
}

func (w *Worker) unregisterProactiveCancel(key string) {
	w.proactiveMu.Lock()
	delete(w.proactiveCancels, key)
	delete(w.proactivePeers, key)
	w.proactiveMu.Unlock()
}

// yieldProactive cancels running speculative subtitle jobs so drain or live
// viewer work gets priority. For non-drain yields, a job (or coalesced pair)
// that a viewer promoted to priority 0 while running is left alone to finish
// for the viewer.
func (w *Worker) yieldProactive(reason error) {
	w.proactiveMu.Lock()
	if len(w.proactiveCancels) == 0 {
		w.proactiveMu.Unlock()
		return
	}
	type entry struct {
		keys   []string
		cancel context.CancelCauseFunc
	}
	entries := make([]entry, 0, len(w.proactiveCancels))
	for k, c := range w.proactiveCancels {
		ks := []string{k}
		if peer := w.proactivePeers[k]; peer != "" {
			ks = append(ks, peer)
		}
		entries = append(entries, entry{keys: ks, cancel: c})
	}
	w.proactiveMu.Unlock()
	for _, e := range entries {
		if !errors.Is(reason, errDraining) && w.Pool != nil {
			checkCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			var stillSpeculative bool
			err := w.Pool.QueryRow(checkCtx, `SELECT COALESCE(bool_and(priority > 0), false) FROM subtitle_jobs WHERE key = ANY($1::text[]) AND worker = $2 AND state = 'running'`, e.keys, w.ID).Scan(&stillSpeculative)
			cancel()
			if err == nil && !stillSpeculative {
				continue
			}
		}
		e.cancel(reason)
	}
}

func proactiveMetricKind(job subtitleJob) string {
	switch {
	case job.Kind == "chapters":
		return "chapters"
	case job.Kind == "pictures":
		return "pictures"
	case job.Kind == "images" || strings.HasSuffix(job.Key, "/images"):
		return "images"
	case strings.HasSuffix(job.Key, "/text"):
		return "text"
	default:
		return "beside"
	}
}

// runSubtitle extracts one track, renewing the lease meanwhile, and records how
// it ended. A job whose lease was taken is left to its new owner. Cut off from
// the database it stops the cutMargin before the lease lapses, so that a file is never
// read by two workers at once. ctx is the process's and jobCtx the job's, which
// ends with the worker's session.
func (w *Worker) runSubtitle(ctx, jobCtx context.Context, job subtitleJob) {
	log := w.Log.With("subtitle", job.Key)
	runCtx := jobCtx
	peerKey := ""
	if job.peer != nil {
		peerKey = job.peer.Key
	}
	if job.Priority > 0 {
		var cancelProactive context.CancelCauseFunc
		runCtx, cancelProactive = context.WithCancelCause(jobCtx)
		if turns, _ := w.turnLocations(); isFullFileSubtitleKey(job.Kind, job.Key) && slices.Contains(turns, job.Location) {
			// Storage with no limit has a pace too: a scan holds the read by it.
			job.pace = store.NewPace(w.ReadLimits[job.Location])
			runCtx = mediatool.WithHold(runCtx, job.pace.Held)
		}
		w.registerProactiveCancelPeer(job.Key, peerKey, cancelProactive)
		defer func() {
			w.unregisterProactiveCancel(job.Key)
			cancelProactive(nil)
		}()
		// Periodically check cluster-wide live playbacks (for NAS full-file reads),
		// live transcodes on peer workers, and queued/running viewer subtitle work,
		// and whether a viewer has come to wait for a limited pass. A scan holds
		// the read where it is instead.
		watchDone := make(chan struct{})
		defer func() {
			cancelProactive(nil)
			<-watchDone
		}()
		go func() {
			defer close(watchDone)
			ticker := time.NewTicker(min(w.heartbeat(), collection.YieldEvery))
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					checkCtx, cancelCheck := context.WithTimeout(runCtx, 2*time.Second)
					if job.pace != nil {
						if w.viewerWaits(checkCtx, job) {
							job.pace.Lift()
						}
						var scanning bool
						// A picture is never held: it stops, below.
						if job.Kind != "chapters" && w.Pool.QueryRow(checkCtx, "SELECT "+collection.ScanningSQL).Scan(&scanning) == nil {
							job.pace.Hold(scanning)
						}
					}
					shouldYield := w.shouldYieldProactiveCluster(checkCtx, job)
					cancelCheck()
					if shouldYield {
						cancelProactive(errProactiveYield)
						return
					}
				}
			}
		}()
	}
	// The lease keeper cancels extractCtx when the lease can no longer be trusted,
	// the cutMargin before it lapses, so that a file is never read by two workers at
	// once, and when it was taken from this worker.
	extractCtx, lease := w.keepSubtitleLease(runCtx, job)
	defer lease.stop()
	var peerLease *leasedJob
	if job.peer != nil {
		extractCtx, peerLease = w.keepSubtitleLease(extractCtx, *job.peer)
		defer peerLease.stop()
	}
	if job.peer != nil {
		wm1, err1, wm2, err2 := w.extractSharedTrack(extractCtx, job, *job.peer, log)
		yielded := errors.Is(context.Cause(runCtx), errProactiveYield) || errors.Is(context.Cause(runCtx), errDraining)
		if (err1 != nil || err2 != nil) && extractCtx.Err() != nil && ctx.Err() == nil && !yielded {
			if errors.Is(context.Cause(extractCtx), errUnrenewed) {
				log.Warn("stopped a shared subtitle extraction: the database is out of reach and the lease is running out")
			} else {
				log.Warn("a shared subtitle job's lease was lost")
			}
			return
		}
		// Before the bound on the records: asking a store that hangs takes longer.
		answerBy := time.Now().Add(subtitleAnswer)
		unread1, unread2 := w.subtitleUnread(ctx, answerBy, job, err1), w.subtitleUnread(ctx, answerBy, *job.peer, err2)
		finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		w.finishSubtitleJob(finish, job, wm1, err1, unread1, yielded, ctx.Err() != nil, log)
		w.finishSubtitleJob(finish, *job.peer, wm2, err2, unread2, yielded, ctx.Err() != nil, w.Log.With("subtitle", job.peer.Key))
		Notify(finish, w.Pool, subtitleHint)
		return
	}
	watermark, err := w.extractTrack(extractCtx, job, log)
	yielded := errors.Is(context.Cause(runCtx), errProactiveYield) || errors.Is(context.Cause(runCtx), errDraining)
	if err != nil && extractCtx.Err() != nil && ctx.Err() == nil && !yielded {
		if errors.Is(context.Cause(extractCtx), errUnrenewed) {
			log.Warn("stopped a subtitle extraction: the database is out of reach and the lease is running out")
		} else {
			log.Warn("the subtitle job's lease was lost")
		}
		return
	}
	unread := w.subtitleUnread(ctx, time.Now().Add(subtitleAnswer), job, err)
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	w.finishSubtitleJob(finish, job, watermark, err, unread, yielded, ctx.Err() != nil, log)
	Notify(finish, w.Pool, subtitleHint)
}

// subtitleAnswer is how long the end of a subtitle job waits for the film's store: a viewer may be waiting for it.
const subtitleAnswer = 2500 * time.Millisecond

// subtitleUnread is filmUnread for a subtitle job, whose key names the version of the film it is for.
// A picture's job reads no film: it names no source, which would be taken for the title's first.
func (w *Worker) subtitleUnread(ctx context.Context, answerBy time.Time, job subtitleJob, err error) bool {
	return err != nil && job.Kind != "pictures" && w.filmUnread(ctx, answerBy, job.Item, job.Source, "", err)
}

// finishSubtitleJob records how a job ended. A job that could not read its film (unread) counts no attempt and is
// never failed for good.
func (w *Worker) finishSubtitleJob(finish context.Context, job subtitleJob, watermark *subtitleWatermark, err error, unread, yielded, shuttingDown bool, log *slog.Logger) {
	if job.Kind == "pictures" {
		w.finishPictureJob(finish, job, err, yielded || shuttingDown, log)
		return
	}
	// A chapter job also counts a start against its film's version, apart from its own attempts.
	var start *library.CountedStart
	if unread && errors.As(err, &start) {
		if err := start.GiveBack(finish, w.Pool); err != nil {
			log.Warn("giving back the start of a chapter job that could not read its film failed", "source", job.Source, "error", err)
		}
	}
	state, reason := "done", ""
	// Only what is the file's doing is for good; see FillFonts for the fonts,
	// whose such failures are recorded as a result, not as a failure.
	// A film whose image tracks could not be read within the time limit is not read
	// again on every play, a whole-film read each time: it is left until the daily
	// sweep of finished jobs, or the file's change, as a bad file is. The limit is
	// not configurable, and the viewer meanwhile has the cue drawn by reading the film.
	permanent := !unread && (errors.Is(err, subtitles.ErrBadFile) || (job.Kind == "images" && errors.Is(err, subtitles.ErrTooSlow)))
	switch {
	case err == nil:
	case yielded || shuttingDown:
		// The worker is yielding or going away, which isn't the track's fault.
		state = "queued"
	case job.Kind == "images" && errors.Is(err, subtitles.ErrTooSlow):
		// The operator's only sight of it: the film's viewers are told nothing.
		retry := time.Now().Add(failedJobMemory)
		log.Error("image track extraction ran out of time: the film is not read again for its tracks before the retry time, and then only by a play of it",
			"item", job.Item, "source", job.Source, "reason", err.Error(), "retry_not_before", retry.Format(time.RFC3339))
		state, reason = "failed", err.Error()
	case errors.Is(err, errImagesPending):
		// Not a fault: the film's image tracks are being stored, and the next ask runs the job again.
		log.Info("a picture subtitle track waits for the film's image tracks", "item", job.Item, "source", job.Source)
		state, reason = "failed", err.Error()
	case job.Kind == "chapters":
		log.Error("chapter image job failed", "item", job.Item, "error", err)
		state, reason = "failed", err.Error()
	default:
		log.Error("subtitle extraction failed", "error", err)
		state, reason = "failed", err.Error()
	}
	// Waiting on the images job is not a failure: its row is made old enough for
	// the next ask to queue it at once (enqueueJob's failureMemory).
	imagesPending := errors.Is(err, errImagesPending)
	tag, updErr := w.Pool.Exec(finish, `UPDATE subtitle_jobs SET state = $2, error = NULLIF(left($3, 500), ''), permanent = $5,
			-- Refresh created_at on graceful requeue so rolling handoff does not appear stale past queueTimeout.
			created_at = CASE WHEN $2 = 'queued' THEN now() ELSE created_at END,
			ended_at = CASE WHEN $2 = 'queued' THEN NULL
				WHEN $6 THEN now() - make_interval(secs => $7)
				ELSE now() END,
			worker = CASE WHEN $2 = 'queued' THEN NULL ELSE worker END,
			attempts = CASE WHEN $2 = 'queued' OR $8 THEN GREATEST(attempts - 1, 0) ELSE attempts END
		WHERE key = $1 AND worker = $4 AND state = 'running'`, job.Key, state, reason, w.ID, state == "failed" && permanent, imagesPending, (failureMemory + time.Second).Seconds(), unread)
	if updErr != nil {
		log.Error("recording the end of a subtitle job failed", "error", updErr)
	} else if tag.RowsAffected() > 0 {
		if watermark != nil && (state == "done" || (state == "failed" && permanent)) {
			w.recordSubtitleWatermark(finish, *watermark, log)
		}
		if job.Priority > 0 {
			result := "completed"
			switch state {
			case "failed":
				result = "failed"
			case "queued":
				result = "yielded"
			}
			proactiveSubtitleJobs.WithLabelValues(proactiveMetricKind(job), result).Inc()
		}
	}
}

func (w *Worker) recordSubtitleWatermark(ctx context.Context, wm subtitleWatermark, log *slog.Logger) {
	var err error
	switch wm.kind {
	case "text":
		_, err = w.Pool.Exec(ctx, `UPDATE media_sources SET subtitles_prepared_etag = $2
			WHERE id = $1::uuid AND object_etag = $2`, wm.sourceID, wm.etag)
	case "images":
		_, err = w.Pool.Exec(ctx, `UPDATE media_sources SET images_prepared_etag = $2
			WHERE id = $1::uuid AND object_etag = $2`, wm.sourceID, wm.etag)
	case "beside":
		_, err = w.Pool.Exec(ctx, `UPDATE side_files s SET prepared_token = s.checked_token, prepared_etag = m.object_etag
			FROM media_sources m
			WHERE m.id = $1::uuid AND m.object_etag = $2
				AND s.media_source_id = m.id AND s.key = $3
				AND s.checked_token = $4 AND $5 = ANY(s.numbers)`,
			wm.sourceID, wm.etag, wm.sideKey, wm.sideToken, int32(wm.sideIndex))
	}
	if err != nil {
		log.Warn("recording subtitle preparation watermark failed", "kind", wm.kind, "source", wm.sourceID, "error", err)
	}
}

// extractTrack makes what the job asks for. A subtitle file that can't be read
// for good is hidden from the film until the file changes (library.MarkUnreadable),
// so that it costs one job and not one for every request and every scan; any
// other failure, a store that didn't answer or a timeout, is only the job's.
// extractSharedTrack runs a coalesced speculative text+images pass (and an
// optional piggybacked Matroska peak scan) over a single read of the film,
// recording watermarks, skipped image tracks, unreadable text tracks, and the
// peak scan independently.
func (w *Worker) extractSharedTrack(ctx context.Context, primary, peer subtitleJob, log *slog.Logger) (wm1 *subtitleWatermark, err1 error, wm2 *subtitleWatermark, err2 error) {
	source, found, err := w.Sources.Source(ctx, primary.Item, primary.Source)
	if err != nil {
		return nil, err, nil, err
	}
	if !found {
		missing := errors.New("the source file is gone")
		return nil, missing, nil, missing
	}
	films, err := w.Media(source.StoreURI)
	if err != nil {
		return nil, err, nil, err
	}
	textJob, imgJob := primary, peer
	if primary.Kind == "images" {
		textJob, imgJob = peer, primary
	}
	if subtitles.PassKey(source) != textJob.Key || subtitles.ImagesKey(source) != imgJob.Key {
		changed := errors.New("the source file has changed or is gone")
		return nil, changed, nil, changed
	}
	textAssets, err := w.leasedAssets(source.AssetStoreURI, textJob.Key)
	if err != nil {
		return nil, err, nil, err
	}
	imgAssets, err := w.leasedAssets(source.AssetStoreURI, imgJob.Key)
	if err != nil {
		return nil, err, nil, err
	}
	res := w.runSharedSubtitles(ctx, source, films, textAssets, imgAssets, true, true, true, primary.pace, log)
	textWM, textErr := w.finalizeTextPass(ctx, source, textAssets, res.TextErr, log)
	imgWM, imgErr := w.finalizeImagesPass(ctx, source, imgJob.Key, res.ImageLeft, res.ImageErr)
	w.fileChanged(ctx, source.ID, source.ETag, errors.Join(textErr, imgErr))
	if primary.Kind == "images" {
		return imgWM, imgErr, textWM, textErr
	}
	return textWM, textErr, imgWM, imgErr
}

// runSharedSubtitles runs FillShared with an optional piggybacked Matroska peak
// scan when allowPeak is true. Only local disk stores (*store.Posix) allow
// eager unasked scans; object storage is only claimed when a Play asked for it.
func (w *Worker) runSharedSubtitles(ctx context.Context, source media.Source, films, textAssets, imgAssets store.Store, wantText, wantImages, allowPeak bool, pace *store.Pace, log *slog.Logger) subtitles.SharedResult {
	opts := subtitles.SharedOptions{
		WantText:    wantText,
		WantImages:  wantImages,
		ImageAssets: imgAssets,
		Timeout:     w.SubtitleTimeout,
		Stall:       w.SubtitleStall,
		Log:         log,
	}
	_, onDisk := films.(*store.Posix)
	if pace != nil {
		// The limit alone can take longer than a pass's own time.
		opts.Timeout = cmp.Or(w.SubtitleTimeout, subtitles.DefaultTimeout) + store.SlowReadAllowance(source.Size, w.ReadLimits[source.StoreURI])
		films = store.Paced(films, pace)
	}
	var peakJob *collection.PeakScanJob
	var peakLeaseCtx context.Context
	var stopPeak context.CancelCauseFunc
	if allowPeak && source.Container == "mkv" && w.Pool != nil {
		claimed, err := collection.ClaimPeakScanForSource(ctx, w.Pool, w.ID, source.ID, source.StoreURI, onDisk)
		if err != nil {
			log.Warn("claiming peak scan for shared read failed", "source", source.ID, "error", err)
		} else if claimed != nil {
			peakJob = claimed
			peakLeaseCtx, stopPeak = peakJob.Keep(ctx)
			defer stopPeak(nil)
			opts.Peak = &subtitles.PeakTarget{
				Run: func(rctx context.Context, r io.Reader, perSecond int64, progress func() int64) (media.Peak, error) {
					scanCtx, cancel := context.WithCancel(rctx)
					defer cancel()
					stopWatch := context.AfterFunc(peakLeaseCtx, cancel)
					defer stopWatch()
					return library.ScanPeakReader(scanCtx, r, peakJob.Picture(), source.Size, perSecond, progress)
				},
			}
		}
	}
	res := subtitles.FillShared(ctx, source, films, textAssets, opts)
	if peakJob != nil && (peakLeaseCtx.Err() == nil || ctx.Err() != nil) {
		if res.PeakRan && ctx.Err() == nil {
			peakJob.Finish(ctx, res.Peak, res.PeakErr)
		} else {
			peakJob.GiveBack(ctx)
		}
	}
	return res
}

func (w *Worker) finalizeTextPass(ctx context.Context, source media.Source, assets store.Store, err error, log *slog.Logger) (*subtitleWatermark, error) {
	wm := &subtitleWatermark{kind: "text", sourceID: source.ID, etag: source.ETag}
	if err != nil {
		// The tracks ffmpeg's decoder refused are marked although the pass
		// failed, so no ask reads the film for them again.
		var refused *subtitles.RefusedError
		if errors.As(err, &refused) {
			marked, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			for _, index := range refused.Tracks {
				log.Warn("track not listed: ffmpeg can't decode it", "track", index)
				if markErr := library.MarkUnreadable(marked, w.Pool, source, index, ""); markErr != nil {
					return wm, markErr
				}
			}
		}
		return wm, err
	}
	// A track the pass left out is hidden until a scan sees the file change,
	// as a subtitle file beside the film is. Done before the job ends, so no
	// one asks again in between.
	marked, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	for _, index := range subtitles.TextTracks(source) {
		missing, err := subtitles.Missing(ctx, assets, subtitles.Key(source, index))
		if err != nil {
			return wm, err
		}
		if !missing {
			continue
		}
		log.Warn("track not listed: ffmpeg can't extract it", "track", index)
		if err := library.MarkUnreadable(marked, w.Pool, source, index, ""); err != nil {
			return wm, err
		}
	}
	return wm, nil
}

func (w *Worker) finalizeImagesPass(ctx context.Context, source media.Source, jobKey string, left []int, err error) (*subtitleWatermark, error) {
	wm := &subtitleWatermark{kind: "images", sourceID: source.ID, etag: source.ETag}
	if err != nil {
		return wm, err
	}
	// What the film can't give is not asked for again until the file changes.
	leftOut := make([]int32, len(left))
	for i, index := range left {
		leftOut[i] = int32(index)
	}
	_, err = w.Pool.Exec(ctx, "UPDATE subtitle_jobs SET skipped = $3 WHERE key = $1 AND worker = $2", jobKey, w.ID, leftOut)
	return wm, fromPool(err)
}

func (w *Worker) extractTrack(ctx context.Context, job subtitleJob, log *slog.Logger) (wm *subtitleWatermark, ended error) {
	if job.Kind == "chapters" {
		// Before the source is looked up: a removed source has no row, and its
		// pictures are still to be deleted.
		open := w.jobAssets
		if job.pace != nil {
			open = func(uri string) (store.Store, error) {
				files, err := w.jobAssets(uri)
				if err != nil {
					return nil, err
				}
				return store.Paced(files, job.pace), nil // Only what is read is paced.
			}
		}
		err := library.SyncChapterImages(ctx, w.Sources, job.Source, w.chapterSettings(), open, log)
		var pinned *library.PinnedReadError
		if errors.As(err, &pinned) {
			w.fileChanged(ctx, pinned.Source, pinned.Version, pinned.Err)
		}
		return nil, err
	}
	if job.Kind == "pictures" {
		return nil, w.keepPicture(ctx, job)
	}
	source, found, err := w.Sources.Source(ctx, job.Item, job.Source)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("the source file is gone")
	}
	defer func() { w.fileChanged(ctx, source.ID, source.ETag, ended) }()
	films, err := w.Media(source.StoreURI)
	if err != nil {
		return nil, err
	}
	assets, err := w.leasedAssets(source.AssetStoreURI, job.Key)
	if err != nil {
		return nil, err
	}
	if job.Kind == "fonts" {
		if subtitles.FontsKey(source.ID, source.ETag) != job.Key {
			return nil, errors.New("the source file has changed or is gone")
		}
		return nil, subtitles.FillFonts(ctx, source, films, assets, w.SubtitleTimeout, log)
	}
	if job.Kind == "images" {
		if subtitles.ImagesKey(source) != job.Key {
			return nil, errors.New("the source file has changed or is gone")
		}
		if job.Priority > 0 {
			res := w.runSharedSubtitles(ctx, source, films, assets, assets, false, true, true, job.pace, log)
			return w.finalizeImagesPass(ctx, source, job.Key, res.ImageLeft, res.ImageErr)
		}
		left, err := subtitles.FillImages(ctx, source, films, assets, w.SubtitleTimeout, log)
		return w.finalizeImagesPass(ctx, source, job.Key, left, err)
	}
	if job.Kind == "sup" {
		if subtitles.SupKey(source, job.Index) != job.Key {
			return nil, errors.New("the source file has changed or is gone")
		}
		return nil, subtitles.FillSup(ctx, source, films, assets, job.Index, w.SubtitleTimeout, log)
	}
	if job.Key == subtitles.DerivedKey(source, job.Index) {
		return nil, w.deriveText(ctx, source, films, assets, job.Index, log)
	}
	if job.Key == subtitles.BitmapManifestKey(source, job.Index) {
		return nil, w.storeBitmapCues(ctx, source, films, assets, job, log)
	}
	if job.Key == subtitles.PassKey(source) {
		var passErr error
		if job.Priority > 0 {
			passErr = w.runSharedSubtitles(ctx, source, films, assets, assets, true, false, true, job.pace, log).TextErr
		} else {
			passErr = subtitles.FillTextStalling(ctx, source, films, assets, w.SubtitleTimeout, w.SubtitleStall, log)
		}
		return w.finalizeTextPass(ctx, source, assets, passErr, log)
	}
	if subtitles.Key(source, job.Index) != job.Key {
		return nil, errors.New("the source file has changed or is gone")
	}
	file, beside := subtitles.External(source, job.Index)
	if beside && file.IsTextSubtitleStream {
		wm = &subtitleWatermark{kind: "beside", sourceID: source.ID, etag: source.ETag, sideKey: file.Path, sideToken: file.FileETag, sideIndex: job.Index}
	}
	err = subtitles.Fill(ctx, source, films, assets, job.Index, w.SubtitleTimeout, log)
	if beside && errors.Is(err, subtitles.ErrBadFile) {
		log.Warn("subtitle file not listed: it can't be read", "file", file.Path, "error", err)
		// Not the job's context, which ends with the job.
		marked, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if markErr := library.MarkUnreadable(marked, w.Pool, source, job.Index, file.Fingerprint); markErr != nil {
			err = errors.Join(err, markErr)
		}
	}
	return wm, err
}

package collection

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
)

// A scan counts every packet of a Matroska film whose peak is only a bound its
// Cues give, which makes the peak exact. It reads the whole film from its store,
// at the lowest priority, so it is not work for the readers that take checks and
// first reads: one reader of its own takes the scans, one at a time, and a film
// that is checked or read never waits behind one.
//
// Play-asked rows in peak_scans (reason IS NULL) are always claimed first,
// preferring disk copies over object storage when a reading has both. Only when
// no Play-asked row is due does the reader eagerly claim a read film with a
// non-exact bound and a wanted disk copy, scanning only that disk copy and never
// object storage. This avoids egress on unwatched S3 films, keeps Play-asked
// counts ahead of eager work, and backfills already-read disk films and
// S3-to-disk moves without requiring a re-read.
const (
	// scanAttempt is as long as one scan may run: a whole film read from a store
	// that may be slow, in the background.
	scanAttempt = 6 * time.Hour
	// scanAttempts is how many times a scan that fails for no reason we know of
	// is tried before it is concluded. A store's fault is not counted.
	scanAttempts = 3
	// eagerScanMarker marks a peak_scans row owned by an unasked eager disk scan
	// (while leased or backing off after a transient failure). It keeps the row
	// out of the Play-asked queue so unasked work never falls over to object
	// storage; QueueScan clears it to promote the row to Play-asked.
	eagerScanMarker = "eager-retry"
)

type scanJob struct {
	readingJob
	attempts int  // The scan's, this one included.
	picture  int  // The index of the film's picture stream, -1 when its reading has none.
	eager    bool // True when claimed as an unasked eager disk scan.
}

// scanFromSQL is every Play-asked scan that may be attempted now, with the copy
// it is made from: one not concluded or leased, not tried too often or too
// lately, of a reading that is read, is not being read again, and has a bound
// for a peak. When a reading has both disk and object-storage copies, disk is
// chosen first.
// $1 is the locations, $2 the attempts a scan has, and $3 the disk locations.
const scanFromSQL = ` FROM peak_scans s JOIN readings r ON r.id = s.id CROSS JOIN LATERAL (
		SELECT m.id, m.location, m.store_key, m.object_etag, m.content_identity, m.size, m.changes
		FROM media_sources m WHERE m.reading_id = r.id AND ` + copyWantedSQL + `
		ORDER BY m.location = ANY($3) DESC, m.added_at, m.id
		LIMIT 1) AS holder
	WHERE s.reason IS NULL AND s.worker IS NULL AND s.attempts < $2
		AND (s.retry_at IS NULL OR s.retry_at <= clock_timestamp())
		AND r.state = 'read' AND r.worker IS NULL AND r.peak_exact = false`

// claimedScanSQL picks the next Play-asked scan: the films waiting for fewest
// attempts first, the newest of them first, as a first read is.
const claimedScanSQL = `SELECT holder.id::text, r.id::text, holder.location, holder.store_key, holder.object_etag,
		holder.content_identity, holder.size, holder.changes, s.attempts,
		COALESCE((r.tracks -> 'picture' ->> 'index')::int, -1)` + scanFromSQL + `
	ORDER BY s.attempts, r.queued_at DESC, r.id
	FOR UPDATE OF s SKIP LOCKED LIMIT 1`

// eagerScanFromSQL is every unasked eager disk scan that may be attempted now:
// a read film with a non-exact bound (peak_bps IS NOT NULL and peak_exact = false),
// a wanted copy on a disk location ($1), and either no peak_scans row yet or an
// eager retry row ready for another attempt.
// $1 is the disk locations, $2 the attempts a scan has, and $3 eagerScanMarker.
const eagerScanFromSQL = ` FROM readings r LEFT JOIN peak_scans s ON s.id = r.id CROSS JOIN LATERAL (
		SELECT m.id, m.location, m.store_key, m.object_etag, m.content_identity, m.size, m.changes
		FROM media_sources m WHERE m.reading_id = r.id AND m.location = ANY($1) AND ` + copyWantedSQL + `
		ORDER BY m.added_at, m.id
		LIMIT 1) AS holder
	WHERE r.state = 'read' AND r.worker IS NULL AND r.peak_exact = false AND r.peak_bps IS NOT NULL
		AND (s.id IS NULL OR (s.reason = $3 AND s.worker IS NULL AND s.attempts < $2
			AND (s.retry_at IS NULL OR s.retry_at <= clock_timestamp())))`

const claimedEagerScanSQL = `SELECT holder.id::text, r.id::text, holder.location, holder.store_key, holder.object_etag,
		holder.content_identity, holder.size, holder.changes, COALESCE(s.attempts, 0),
		COALESCE((r.tracks -> 'picture' ->> 'index')::int, -1)` + eagerScanFromSQL + `
	ORDER BY COALESCE(s.attempts, 0), r.queued_at DESC, r.id
	FOR UPDATE OF r SKIP LOCKED LIMIT 1`

// anyScanDueSQL says whether there is anything for the scans' reader to do: a
// lease that lapsed, a Play-asked scan that can be claimed, or an eager disk
// scan that can be claimed.
// $1 is the locations, $2 scanAttempts, $3 disk locations, $4 eagerScanMarker.
const anyScanDueSQL = `SELECT EXISTS (SELECT 1 FROM peak_scans WHERE worker IS NOT NULL AND lease_expires_at < clock_timestamp())
	OR EXISTS (SELECT 1` + scanFromSQL + `)
	OR EXISTS (SELECT 1 FROM readings r LEFT JOIN peak_scans s ON s.id = r.id CROSS JOIN LATERAL (
		SELECT m.id FROM media_sources m WHERE m.reading_id = r.id AND m.location = ANY($3) AND ` + copyWantedSQL + ` LIMIT 1) AS holder
		WHERE r.state = 'read' AND r.worker IS NULL AND r.peak_exact = false AND r.peak_bps IS NOT NULL
			AND (s.id IS NULL OR (s.reason = $4 AND s.worker IS NULL AND s.attempts < $2
				AND (s.retry_at IS NULL OR s.retry_at <= clock_timestamp()))))`

// scans takes the scans one at a time until ctx ends.
func (reader *Reader) scans(ctx context.Context) {
	ticker := time.NewTicker(readerPoll)
	defer ticker.Stop()
	for ctx.Err() == nil {
		worked, err := reader.nextScan(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("taking a scan of a film from the queue failed", "error", err)
		}
		if worked {
			continue
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

// nextScan takes one scan, if there is one, and does it. With nothing due it
// asks that one question and no more.
func (reader *Reader) nextScan(ctx context.Context) (bool, error) {
	var due bool
	if err := reader.Pool.QueryRow(ctx, anyScanDueSQL, reader.locationNames(), scanAttempts, reader.diskLocationNames(), eagerScanMarker).Scan(&due); err != nil || !due {
		return false, err
	}
	if err := reader.endLapsedScans(ctx); err != nil {
		return false, err
	}
	job, err := reader.claimScan(ctx)
	if err != nil || job == nil {
		return false, err
	}
	reader.scan(ctx, *job)
	return true, nil
}

// claimScan takes a Play-asked scan first, preferring disk copies over object
// storage when both exist. Only when no Play-asked scan is due does it claim an
// eager disk scan (never object storage). As a reading's claim does, it counts
// the attempt and sets the next retry time, so that a file that takes its
// worker down waits rather than being taken again at once.
func (reader *Reader) claimScan(ctx context.Context) (*scanJob, error) {
	var job *scanJob
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		names, unasked, err := reader.scannableNow(ctx, tx)
		if err != nil {
			return err
		}
		disk := slices.DeleteFunc(reader.diskLocationNames(), func(name string) bool { return !slices.Contains(names, name) })
		var next scanJob
		err = tx.QueryRow(ctx, claimedScanSQL, names, scanAttempts, disk).Scan(&next.sourceID, &next.readingID,
			&next.location, &next.key, &next.etag, &next.identity, &next.size, &next.changes, &next.attempts, &next.picture)
		if errors.Is(err, pgx.ErrNoRows) {
			// A count nobody asked for leaves the turn to the start times.
			var filling bool
			if filling, err = StartTimesFilling(ctx, tx); err != nil {
				return err
			}
			eager := slices.DeleteFunc(slices.Clone(disk), func(name string) bool {
				declared, _ := reader.locationByName(name)
				return !slices.Contains(unasked, name) || filling && declared.readsInTurn()
			})
			if len(eager) == 0 {
				return nil
			}
			next.eager = true
			err = tx.QueryRow(ctx, claimedEagerScanSQL, eager, scanAttempts, eagerScanMarker).Scan(&next.sourceID, &next.readingID,
				&next.location, &next.key, &next.etag, &next.identity, &next.size, &next.changes, &next.attempts, &next.picture)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
		}
		if err != nil {
			return err
		}
		disagree, err := reader.Disagree(ctx, tx)
		if err != nil || disagree {
			return err
		}
		next.attempts++
		if next.eager {
			_, err = tx.Exec(ctx, `INSERT INTO peak_scans (id, attempts, worker, lease_expires_at, retry_at, reason)
				VALUES ($1::uuid, $2, $3, clock_timestamp() + make_interval(secs => $4), clock_timestamp() + make_interval(secs => $5), $6)
				ON CONFLICT (id) DO UPDATE SET attempts = $2, worker = $3,
					lease_expires_at = clock_timestamp() + make_interval(secs => $4),
					retry_at = clock_timestamp() + make_interval(secs => $5),
					reason = $6
				WHERE peak_scans.worker IS NULL AND peak_scans.reason = $6`,
				next.readingID, next.attempts, reader.Worker, readerLease.Seconds(), retryDelay(next.attempts).Seconds(), eagerScanMarker)
		} else {
			_, err = tx.Exec(ctx, `UPDATE peak_scans SET attempts = $2, worker = $3,
				lease_expires_at = clock_timestamp() + make_interval(secs => $4),
				retry_at = clock_timestamp() + make_interval(secs => $5)
				WHERE id = $1::uuid`, next.readingID, next.attempts, reader.Worker,
				readerLease.Seconds(), retryDelay(next.attempts).Seconds())
		}
		if err != nil {
			return err
		}
		job = &next
		return nil
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

// endLapsedScans ends each scan whose worker stopped renewing its lease without
// a result. It is tried again at the retry time its claim set, until it has
// been tried scanAttempts times. An eager scan keeps eagerScanMarker so a
// crashed unasked scan never promotes itself into the Play-asked queue.
func (reader *Reader) endLapsedScans(ctx context.Context) error {
	rows, err := reader.Pool.Query(ctx, `WITH lapsed AS (
			SELECT id FROM peak_scans WHERE worker IS NOT NULL AND lease_expires_at < clock_timestamp()
			FOR UPDATE SKIP LOCKED)
		UPDATE peak_scans s SET worker = NULL, lease_expires_at = NULL,
			reason = CASE
				WHEN s.attempts >= $1 THEN CASE WHEN s.reason = $2 THEN 'eager:read-failed' ELSE 'read-failed' END
				WHEN s.reason = $2 THEN $2
			END
		FROM lapsed WHERE s.id = lapsed.id RETURNING s.id::text, s.reason IS NOT NULL AND s.reason <> $2`,
		scanAttempts, eagerScanMarker)
	if err != nil {
		return err
	}
	var readingID string
	var concluded bool
	_, err = pgx.ForEachRow(rows, []any{&readingID, &concluded}, func() error {
		if concluded {
			slog.Warn("a film's packets could not be counted: its scan ended without a result", "reading", readingID, "reason", "read-failed")
		}
		return nil
	})
	return err
}

// scan makes one attempt at a claimed scan, and records how it ended.
func (reader *Reader) scan(ctx context.Context, job scanJob) {
	declared, _ := reader.locationByName(job.location)
	// Storage with no limit has a pace too: a scan holds the read by it.
	var pace *store.Pace
	shared := declared.StorageClass() == StorageNAS
	holdable := ctx
	if shared || declared.ReadLimit > 0 {
		pace = store.NewPace(declared.ReadLimit)
		if job.eager {
			holdable = mediatool.WithHold(ctx, pace.Held)
		}
	}
	// Time held is none of the attempt's own.
	attempt, cancel := mediatool.WithTimeout(holdable, scanAttempt+store.SlowReadAllowance(job.size, declared.ReadLimit))
	defer cancel()
	working, lost := context.WithCancelCause(attempt)
	defer lost(nil)
	go reader.keep(working, lost, "peak_scans", job.readingID)
	if pace != nil && job.eager {
		go reader.makeWay(working, lost, job.readingID, shared, pace)
	}

	peak, err := reader.scanFilm(working, job, pace)
	record := context.WithoutCancel(ctx)
	switch {
	case ctx.Err() != nil:
		reader.giveBackScan(record, job, 0)
	case err != nil && errors.Is(context.Cause(working), errViewerPlays):
		// Nobody asked for it, so giving it back leaves no attempt counted.
		reader.giveBackScan(record, job, 0)
	case errors.Is(context.Cause(working), errLeaseLost):
		// The scan may be another worker's now.
	case errors.Is(context.Cause(attempt), context.DeadlineExceeded):
		// Another attempt would take as long: our limit, not the file's.
		reader.endScan(record, job, "over-limit")
	case storeReason(err) != "":
		reader.finishScanStoreFault(record, job, storeReason(err))
		reader.uncheckChanged(record, job.copyJob, job.etag, err)
	case errors.Is(err, library.ErrNoPeak):
		reader.endScan(record, job, "no-peak")
	case err != nil:
		reason, limit := readingFailure(err)
		if retriedOnItsOwn(reason, limit) && job.attempts < scanAttempts {
			reason = ""
		}
		reader.endScan(record, job, reason)
	default:
		reader.finishScanned(record, job, peak)
	}
}

// scanFilm counts the claimed copy's packets. A crash in our own parsing of
// what the tool lists fails the attempt, not the worker.
func (reader *Reader) scanFilm(ctx context.Context, job scanJob, pace *store.Pace) (peak media.Peak, err error) {
	defer func() {
		if crashed := recover(); crashed != nil {
			slog.Error("scanning a film crashed", "location", job.location, "reading", job.readingID,
				"crash", crashed, "stack", string(debug.Stack()))
			err = errCrashed
		}
	}()
	object := store.Object{Key: job.key, Size: job.size, ETag: job.etag}
	films := reader.films(job.location)
	if pace != nil {
		films = store.Paced(films, pace)
	}
	peak, err = library.ScanPeak(ctx, films, object, job.picture)
	if err == nil && !peak.Measured() {
		err = library.ErrNoPeak
	}
	return peak, err
}

// commitScan records the end of a scan in one transaction, if the scan may still
// commit: it holds its lease, and the copy is the one it started from, with
// nothing seen of it since. An overtaken scan only gives up its lease. A commit
// the database refuses ends the scan as a fault of our own, recorded against
// nothing.
func (reader *Reader) commitScan(ctx context.Context, job scanJob, record func(context.Context, pgx.Tx, heldReading) error) {
	giveBack := ctx
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		// The order a reading's commit locks in: the copies, the reading, then
		// its scan.
		if _, err := tx.Exec(ctx, "SELECT id FROM media_sources WHERE reading_id = $1::uuid ORDER BY id FOR UPDATE", job.readingID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT id FROM readings WHERE id = $1::uuid FOR UPDATE", job.readingID); err != nil {
			return err
		}
		var leased bool
		err := tx.QueryRow(ctx, `SELECT COALESCE(worker = $2 AND lease_expires_at > clock_timestamp(), false)
			FROM peak_scans WHERE id = $1::uuid FOR UPDATE`, job.readingID, reader.Worker).Scan(&leased)
		// A reading read again without a peak has no scan left to end.
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !leased {
			return nil
		}
		if err != nil {
			return err
		}
		var held heldReading
		err = tx.QueryRow(ctx, `SELECT COALESCE(reason, ''), attempts FROM media_sources
			WHERE id = $1::uuid AND reading_id = $2::uuid AND object_etag = $3 AND content_identity = $4 AND changes = $5`,
			job.sourceID, job.readingID, job.etag, job.identity, job.changes).Scan(&held.copyReason, &held.copyAttempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return dropOvertakenScan(ctx, tx, job)
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, held)
	})
	if err != nil {
		slog.Warn("recording the end of a film's scan failed", "location", job.location, "reading", job.readingID, "error", err)
		reader.giveBackScan(giveBack, job, readerRetry)
	}
}

// dropOvertakenScan gives up the lease of a scan that must not commit, as it
// read a file that has changed. An eager scan row that no Play upgraded is
// deleted so it stays eligible only on disk; a Play-asked row is kept and due
// as soon as a copy of the reading can be read.
func dropOvertakenScan(ctx context.Context, tx pgx.Tx, job scanJob) error {
	tag, err := tx.Exec(ctx, `DELETE FROM peak_scans WHERE id = $1::uuid AND reason = $2`, job.readingID, eagerScanMarker)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE peak_scans SET attempts = attempts - 1, retry_at = clock_timestamp(),
		worker = NULL, lease_expires_at = NULL WHERE id = $1::uuid`, job.readingID)
	return err
}

// finishScanned makes the reading's peak the one counted from its packets.
func (reader *Reader) finishScanned(ctx context.Context, job scanJob, peak media.Peak) {
	reader.commitScan(ctx, job, func(ctx context.Context, tx pgx.Tx, _ heldReading) error {
		if err := makeExact(ctx, tx, job, peak); err != nil {
			return err
		}
		if err := dropScan(ctx, tx, job.readingID); err != nil {
			return err
		}
		return clearCopyFault(ctx, tx, job.readingJob)
	})
}

// makeExact replaces the bound a reading holds with the peak counted from its
// packets, which keeps the init bytes the bound came with. A reading with no
// bound has nothing to replace.
func makeExact(ctx context.Context, tx pgx.Tx, job scanJob, peak media.Peak) error {
	var bound, boundVideo int64
	err := tx.QueryRow(ctx, "SELECT peak_bps, video_peak_bps FROM readings WHERE id = $1::uuid AND peak_exact = false",
		job.readingID).Scan(&bound, &boundVideo)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// The Cues' bound is never under the packets' peak. One that is means a
	// viewer may already have been given a film heavier than their cap.
	if peak.Bps > bound || peak.VideoBps > boundVideo {
		slog.Warn("a film's peak counted from its packets is above the bound its Cues gave", "location", job.location,
			"reading", job.readingID, "bound", bound, "counted", peak.Bps, "videoBound", boundVideo, "videoCounted", peak.VideoBps)
	}
	_, err = tx.Exec(ctx, `UPDATE readings SET peak_bps = $2, video_peak_bps = $3, peak_exact = true
		WHERE id = $1::uuid`, job.readingID, peak.Bps, peak.VideoBps)
	if err == nil {
		slog.Info("a film's peak was counted from its packets", "location", job.location, "reading", job.readingID,
			"bound", bound, "counted", peak.Bps)
	}
	return err
}

// endScan ends a scan that counted nothing. With a reason, it is concluded, and
// is not tried again until the film is read again; without one, it is tried
// again at the retry time its claim set (preserving eagerScanMarker when no Play
// upgraded it, so retries stay on disk).
func (reader *Reader) endScan(ctx context.Context, job scanJob, reason string) {
	reader.commitScan(ctx, job, func(ctx context.Context, tx pgx.Tx, _ heldReading) error {
		_, err := tx.Exec(ctx, `UPDATE peak_scans SET
				reason = CASE
					WHEN $2 <> '' THEN CASE WHEN reason = $3 THEN 'eager:' || $2 ELSE $2 END
					WHEN reason = $3 THEN $3
				END,
				worker = NULL, lease_expires_at = NULL
			WHERE id = $1::uuid`, job.readingID, reason, eagerScanMarker)
		if err != nil {
			return err
		}
		if reason != "" {
			slog.Warn("a film's packets could not be counted", "location", job.location, "reading", job.readingID, "reason", reason)
		}
		return clearCopyFault(ctx, tx, job.readingJob)
	})
}

// finishScanStoreFault records a store's fault on the copy it would not give,
// never on the film or its scan. An eager row that no Play upgraded is deleted
// so the next attempt stays strictly on disk (never falling over to object
// storage); a Play-asked row is due at once for other copies while this copy
// waits for its own retry time.
func (reader *Reader) finishScanStoreFault(ctx context.Context, job scanJob, reason string) {
	reader.commitScan(ctx, job, func(ctx context.Context, tx pgx.Tx, held heldReading) error {
		tag, err := tx.Exec(ctx, `DELETE FROM peak_scans WHERE id = $1::uuid AND reason = $2`, job.readingID, eagerScanMarker)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			if _, err := tx.Exec(ctx, `UPDATE peak_scans SET attempts = attempts - 1, retry_at = clock_timestamp(),
				worker = NULL, lease_expires_at = NULL WHERE id = $1::uuid`, job.readingID); err != nil {
				return err
			}
		}
		return faultCopy(ctx, tx, job.readingJob, held, reason)
	})
}

// giveBackScan gives up a scan's lease without counting the attempt, for one a
// stopping worker cut short or a fault of our own ended. An unupgraded eager
// row is deleted so the next worker retries only on disk; a Play-asked row is
// due after wait.
func (reader *Reader) giveBackScan(ctx context.Context, job scanJob, wait time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	tag, err := reader.Pool.Exec(ctx, `DELETE FROM peak_scans WHERE id = $1::uuid AND worker = $2 AND reason = $3`,
		job.readingID, reader.Worker, eagerScanMarker)
	if err != nil {
		slog.Warn("giving back a film's scan failed", "location", job.location, "reading", job.readingID, "error", err)
		return
	}
	if tag.RowsAffected() > 0 {
		return
	}
	_, err = reader.Pool.Exec(ctx, `UPDATE peak_scans SET attempts = attempts - 1,
		retry_at = clock_timestamp() + make_interval(secs => $3), worker = NULL, lease_expires_at = NULL
		WHERE id = $1::uuid AND worker = $2`, job.readingID, reader.Worker, wait.Seconds())
	if err != nil {
		slog.Warn("giving back a film's scan failed", "location", job.location, "reading", job.readingID, "error", err)
	}
}

// PeakScanJob is a leased peak scan claimed alongside another full-file worker
// operation (such as subtitle extraction) so both share a single sequential
// read of the film while keeping failure and commit outcomes independent.
type PeakScanJob struct {
	job    scanJob
	pool   *pgxpool.Pool
	worker string
}

// Picture returns the index of the reading's picture stream.
func (p *PeakScanJob) Picture() int { return p.job.picture }

// errScanContended marks a peak_scans NOWAIT contention inside BeginFunc so
// Postgres rolls back cleanly instead of committing an aborted transaction.
var errScanContended = errors.New("peak scan row contended")

// ClaimPeakScanForSource atomically claims a Play-asked peak scan for sourceID,
// or (when allowEager is true for a local disk location) an unasked eager disk
// scan. Object storage is never claimed eagerly. Returns nil, nil when the
// reading does not need a scan or another worker already holds its lease.
func ClaimPeakScanForSource(ctx context.Context, pool *pgxpool.Pool, worker, sourceID, location string, allowEager bool) (*PeakScanJob, error) {
	if pool == nil || sourceID == "" || location == "" {
		return nil, nil
	}
	var claimed *PeakScanJob
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var readingID string
		var next scanJob
		var peakExact, peakKnown, scanExists, scanPlayAsked, scanEagerReady bool
		var attempts int
		err := tx.QueryRow(ctx, `SELECT m.id::text, r.id::text, m.location, m.store_key, m.object_etag,
				m.content_identity, m.size, m.changes,
				COALESCE((r.tracks -> 'picture' ->> 'index')::int, -1),
				COALESCE(r.peak_exact, false), r.peak_bps IS NOT NULL
			FROM media_sources m
			JOIN readings r ON r.id = m.reading_id
			WHERE m.id = $2::uuid AND `+copyWantedSQL+`
				AND r.state = 'read' AND r.worker IS NULL AND r.peak_exact = false
				AND (r.tracks -> 'picture' ->> 'index') IS NOT NULL
			FOR UPDATE OF r SKIP LOCKED`,
			[]string{location}, sourceID).Scan(
			&next.sourceID, &readingID, &next.location, &next.key, &next.etag,
			&next.identity, &next.size, &next.changes, &next.picture,
			&peakExact, &peakKnown,
		)
		if errors.Is(err, pgx.ErrNoRows) || err != nil {
			return err
		}
		if peakExact || next.picture < 0 {
			return nil
		}
		next.readingID = readingID
		// Use NOWAIT rather than SKIP LOCKED so a peak_scans row currently locked
		// by Reader.claimScan or endLapsedScans is never misread as !scanExists.
		err = tx.QueryRow(ctx, `SELECT attempts,
				(reason IS NULL AND worker IS NULL AND attempts < $2
					AND (retry_at IS NULL OR retry_at <= clock_timestamp())),
				COALESCE(reason = $3 AND worker IS NULL AND attempts < $2
					AND (retry_at IS NULL OR retry_at <= clock_timestamp()), false)
			FROM peak_scans WHERE id = $1::uuid FOR UPDATE NOWAIT`,
			readingID, scanAttempts, eagerScanMarker).Scan(&attempts, &scanPlayAsked, &scanEagerReady)
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			scanExists = false
		case errors.As(err, &pgErr) && pgErr.Code == "55P03":
			// Contended with another scan claim or lease reaper: roll back cleanly.
			return errScanContended
		case err != nil:
			return err
		default:
			scanExists = true
		}
		switch {
		case scanExists && scanPlayAsked:
			next.attempts = attempts + 1
			next.eager = false
		case allowEager && peakKnown && (!scanExists || scanEagerReady):
			next.attempts = attempts + 1
			next.eager = true
		default:
			// Already leased, concluded, backing off, or object-storage unasked.
			return nil
		}
		var tag pgconn.CommandTag
		if next.eager {
			tag, err = tx.Exec(ctx, `INSERT INTO peak_scans (id, attempts, worker, lease_expires_at, retry_at, reason)
				VALUES ($1::uuid, $2, $3, clock_timestamp() + make_interval(secs => $4), clock_timestamp() + make_interval(secs => $5), $6)
				ON CONFLICT (id) DO UPDATE SET attempts = $2, worker = $3,
					lease_expires_at = clock_timestamp() + make_interval(secs => $4),
					retry_at = clock_timestamp() + make_interval(secs => $5),
					reason = $6
				WHERE peak_scans.worker IS NULL AND peak_scans.reason = $6`,
				next.readingID, next.attempts, worker, readerLease.Seconds(), retryDelay(next.attempts).Seconds(), eagerScanMarker)
		} else {
			tag, err = tx.Exec(ctx, `UPDATE peak_scans SET attempts = $2, worker = $3,
				lease_expires_at = clock_timestamp() + make_interval(secs => $4),
				retry_at = clock_timestamp() + make_interval(secs => $5)
				WHERE id = $1::uuid AND worker IS NULL AND reason IS NULL`, next.readingID, next.attempts, worker,
				readerLease.Seconds(), retryDelay(next.attempts).Seconds())
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return nil
		}
		claimed = &PeakScanJob{job: next, pool: pool, worker: worker}
		return nil
	})
	if errors.Is(err, errScanContended) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// Keep renews the peak scan lease until the returned cancel function is called
// or the lease is lost.
func (p *PeakScanJob) Keep(ctx context.Context) (context.Context, context.CancelCauseFunc) {
	working, lost := context.WithCancelCause(ctx)
	reader := &Reader{Pool: p.pool, Worker: p.worker}
	go reader.keep(working, lost, "peak_scans", p.job.readingID)
	return working, lost
}

// Finish records the outcome of the piggybacked peak scan using the exact same
// commit, store-fault, and retry semantics as Reader.scan.
func (p *PeakScanJob) Finish(ctx context.Context, peak media.Peak, err error) {
	reader := &Reader{Pool: p.pool, Worker: p.worker}
	record := context.WithoutCancel(ctx)
	switch {
	case ctx.Err() != nil:
		reader.giveBackScan(record, p.job, 0)
	case err == nil && peak.Measured():
		reader.finishScanned(record, p.job, peak)
	case err == nil:
		reader.endScan(record, p.job, "no-peak")
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		reader.giveBackScan(record, p.job, 0)
	case storeReason(err) != "":
		reader.finishScanStoreFault(record, p.job, storeReason(err))
		reader.uncheckChanged(record, p.job.copyJob, p.job.etag, err)
	case errors.Is(err, library.ErrNoPeak):
		reader.endScan(record, p.job, "no-peak")
	default:
		reason, limit := readingFailure(err)
		if retriedOnItsOwn(reason, limit) && p.job.attempts < scanAttempts {
			reason = ""
		}
		reader.endScan(record, p.job, reason)
	}
}

// GiveBack releases the peak scan lease without counting the attempt.
func (p *PeakScanJob) GiveBack(ctx context.Context) {
	reader := &Reader{Pool: p.pool, Worker: p.worker}
	reader.giveBackScan(context.WithoutCancel(ctx), p.job, 0)
}

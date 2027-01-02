package collection

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/store"
)

// sharedReadLimit is what background work reads shared storage at unless the
// operator says otherwise, in bytes a second: room beside it for a 4K film.
const sharedReadLimit = 20_000_000

// YieldEvery is how often a running background read looks for a viewer: the
// first ones after an idle time share the storage with it until it does.
const YieldEvery = time.Second

// QueueTimeout is a transcode job's default wait in the queue: no worker claims
// an older one. It is here so a copy nobody will take gives up its turn.
const QueueTimeout = 6 * time.Second

var errViewerPlays = errors.New("a viewer is playing from the server")

// ReadLimitFor is the ReadLimit the backgroundReadLimit setting gives the
// location: a number of MB/s, "off", or empty for the default.
func (loc Location) ReadLimitFor(setting string) int64 {
	switch setting {
	case "off":
		return 0
	case "":
		if loc.StorageClass() == StorageNAS {
			return sharedReadLimit
		}
		return 0
	}
	// The configuration is checked when it is read.
	megabytes, _ := strconv.ParseInt(setting, 10, 64)
	return megabytes * 1_000_000
}

// PlayingSQL is true while a viewer plays from the server, from the moment Play
// is answered, and for a few minutes after a playback ends or goes silent: a Play
// that failed is pressed again, and should not meet the read it just met.
const PlayingSQL = `EXISTS (SELECT 1 FROM playbacks
	WHERE (ended_at IS NULL AND NOT paused AND reported_at > now() - interval '5 minutes')
		OR ended_at > now() - interval '5 minutes')`

// ScanningSQL is true while a full scan reads the library, so that its listing
// never waits behind whole films. A scan whose worker died lets go with its
// lease, and one that gets no answer after half an hour, far longer than a scan
// of a private collection should take.
const ScanningSQL = `EXISTS (SELECT 1 FROM scans WHERE state = 'running' AND lease_expires_at > now()
	AND started_at > now() - interval '30 minutes')`

// viewerNeedsStorage says whether a running count of shared storage that nobody
// asked for has to make way. A Play that asks for it meanwhile keeps it running.
func (reader *Reader) viewerNeedsStorage(ctx context.Context, readingID string) (bool, error) {
	var needs bool
	err := reader.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM peak_scans WHERE id = $1::uuid AND reason = $2)
		AND `+PlayingSQL, readingID, eagerScanMarker).Scan(&needs)
	return needs, err
}

// makeWay keeps a running count nobody asked for out of others' way until ctx
// ends: it stops for a viewer of shared storage, and holds its reading where it
// is while a scan reads. A Play that asks for it meanwhile keeps it running.
func (reader *Reader) makeWay(ctx context.Context, stop context.CancelCauseFunc, readingID string, shared bool, pace *store.Pace) {
	ticker := time.NewTicker(YieldEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if shared {
			if needs, err := reader.viewerNeedsStorage(ctx, readingID); err == nil && needs {
				stop(errViewerPlays)
				return
			}
		}
		var scanning bool
		if reader.Pool.QueryRow(ctx, `SELECT `+ScanningSQL+` AND EXISTS (SELECT 1 FROM peak_scans
			WHERE id = $1::uuid AND reason = $2)`, readingID, eagerScanMarker).Scan(&scanning) == nil {
			pace.Hold(scanning)
		}
	}
}

// readsInTurn says whether background reads of whole films take turns there.
func (loc Location) readsInTurn() bool { return loc.StorageClass() == StorageNAS || loc.ReadLimit > 0 }

// CopyReadSQL is SQL true while a copy made ahead of time reads a film of the
// location the expression names. A queued one counts while a worker can still
// claim it: it was given the turn.
func CopyReadSQL(location string) string {
	return `EXISTS (SELECT 1 FROM transcode_jobs t JOIN media_sources m ON m.id = NULLIF(t.spec->>'Source', '')::uuid
		WHERE t.prepare AND ((t.state = 'queued' AND t.created_at > now() - make_interval(secs => ` + strconv.Itoa(int(QueueTimeout/time.Second)) + `))
			OR (t.state = 'running' AND t.lease_expires_at > now()))
			AND m.location = ` + location + `)`
}

// The key is the one earlier releases lock, so a rolling upgrade keeps one turn.
const turnKeySQL = `hashtextextended('proactive-subtitle:nas:' || $1, 0)`

// ErrReadTurnHeld is SettleReadTurn's answer when the turn stayed locked. Its
// transaction can only be rolled back.
var ErrReadTurnHeld = errors.New("the location's read turn stayed locked")

// SettleReadTurn waits out any claim of the location's turn being made now and
// keeps others from claiming it until tx ends, so that TakeReadTurn's answer is
// about the reads running there and not about a claim that takes none. It waits
// at most wait: the start-times fill keeps the turn locked while it reads a film.
func SettleReadTurn(ctx context.Context, tx pgx.Tx, location string, wait time.Duration) error {
	if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", strconv.FormatInt(wait.Milliseconds(), 10)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock("+turnKeySQL+")", location)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" { // lock_not_available
		return ErrReadTurnHeld
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "SET LOCAL lock_timeout TO DEFAULT")
	return err
}

// TakeReadTurn takes, until tx ends, the one turn a location on shared or
// limited storage has for a background read of a whole film, which is what
// keeps the reads of all workers together at its limit. It is false while such
// a read runs there or another claim is being made. Copies are reads like any
// other where a limit is set (limited), and beside the turns where none is.
func TakeReadTurn(ctx context.Context, tx pgx.Tx, location string, limited bool) (bool, error) {
	var locked bool
	err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock("+turnKeySQL+")", location).Scan(&locked)
	if err != nil || !locked {
		return false, err
	}
	// A peak scan names its film, not the copy it reads, so it takes the turn of
	// every location that holds one.
	var busy bool
	err = tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM subtitle_jobs
			WHERE state = 'running' AND lease_expires_at > now() AND location = $1
				AND (kind IN ('chapters', 'images', 'sup', 'pictures') OR key LIKE '%/text' OR key LIKE '%/images'))
		OR EXISTS (SELECT 1 FROM peak_scans s JOIN media_sources m ON m.reading_id = s.id
			WHERE m.location = $1 AND s.worker IS NOT NULL AND s.lease_expires_at > clock_timestamp())
		OR ($2 AND `+CopyReadSQL("$1")+`)`, location, limited).Scan(&busy)
	return !busy, err
}

// ScanAsked says whether a count a Play asked for could be claimed on the
// location now. Speculative work leaves it the turn: behind a library's worth
// of passes it would wait for days.
func ScanAsked(ctx context.Context, tx pgx.Tx, location string) (bool, error) {
	var asked bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+scanFromSQL+`)`,
		[]string{location}, scanAttempts, []string{}).Scan(&asked)
	return asked, err
}

// scannableNow lists the locations a peak scan may read from now, and of them
// those where a count nobody asked for may: not shared storage while a viewer
// plays, nor shared or limited storage while a scan reads.
func (reader *Reader) scannableNow(ctx context.Context, tx pgx.Tx) (names, unasked []string, err error) {
	var playing, scanning bool
	if err := tx.QueryRow(ctx, `SELECT `+PlayingSQL+`, `+ScanningSQL).Scan(&playing, &scanning); err != nil {
		return nil, nil, err
	}
	for _, loc := range reader.Locations {
		shared := loc.StorageClass() == StorageNAS
		// With no limit to spare viewers, shared storage is left to them.
		if shared && loc.ReadLimit == 0 && playing {
			continue
		}
		if shared || loc.ReadLimit > 0 {
			free, err := TakeReadTurn(ctx, tx, loc.Name, loc.ReadLimit > 0)
			if err != nil {
				return nil, nil, err
			}
			if !free {
				continue
			}
		}
		names = append(names, loc.Name)
		if !(shared && playing) && !((shared || loc.ReadLimit > 0) && scanning) {
			unasked = append(unasked, loc.Name)
		}
	}
	slices.Sort(names)
	return names, unasked, nil
}

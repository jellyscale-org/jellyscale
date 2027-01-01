package collection

import (
	"context"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// sharedReadLimit is what background work reads shared storage at unless the
// operator says otherwise, in bytes a second: room beside it for a 4K film.
const sharedReadLimit = 20_000_000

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

// TakeReadTurn takes, until tx ends, the one turn a location on shared or
// limited storage has for a background read of a whole film, which is what
// keeps the reads of all workers together at its limit. It is false while such
// a read runs there or another claim is being made.
func TakeReadTurn(ctx context.Context, tx pgx.Tx, location string) (bool, error) {
	var locked bool
	// The key is the one earlier releases lock, so a rolling upgrade keeps one turn.
	err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('proactive-subtitle:nas:' || $1, 0))`, location).Scan(&locked)
	if err != nil || !locked {
		return false, err
	}
	// A peak scan names its film, not the copy it reads, so it takes the turn of
	// every location that holds one.
	var busy bool
	err = tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM subtitle_jobs
			WHERE state = 'running' AND lease_expires_at > now() AND location = $1
				AND (kind IN ('images', 'sup') OR key LIKE '%/text' OR key LIKE '%/images'))
		OR EXISTS (SELECT 1 FROM peak_scans s JOIN media_sources m ON m.reading_id = s.id
			WHERE m.location = $1 AND s.worker IS NOT NULL AND s.lease_expires_at > clock_timestamp())`, location).Scan(&busy)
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

// scannableNow lists the locations a peak scan may read from now.
func (reader *Reader) scannableNow(ctx context.Context, tx pgx.Tx) ([]string, error) {
	var playing bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM playbacks
		WHERE ended_at IS NULL AND NOT paused AND reported_at > now() - interval '2 minutes')`).Scan(&playing); err != nil {
		return nil, err
	}
	var names []string
	for _, loc := range reader.Locations {
		shared := loc.StorageClass() == StorageNAS
		if !shared && loc.ReadLimit == 0 {
			names = append(names, loc.Name)
			continue
		}
		// With no limit to spare viewers, shared storage is left to them.
		if loc.ReadLimit == 0 && playing {
			continue
		}
		free, err := TakeReadTurn(ctx, tx, loc.Name)
		if err != nil {
			return nil, err
		}
		if free {
			names = append(names, loc.Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

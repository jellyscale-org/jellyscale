package collection

import (
	"context"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/media"
)

// storePeak records the peak a read measured on its reading. A peak that is only
// a bound is queued for the packet count that makes it exact; an exact one, and
// none at all, leave nothing to count. A film read again keeps an exact peak it
// has: the packets are those of the same content. A release that counts an
// exact peak otherwise must clear the ones stored.
func storePeak(ctx context.Context, tx pgx.Tx, readingID string, peak media.Peak) error {
	var counted bool
	if err := tx.QueryRow(ctx, "SELECT COALESCE(peak_exact, false) FROM readings WHERE id = $1::uuid", readingID).Scan(&counted); err != nil {
		return err
	}
	exact := peak.Measured() && peak.Exact
	if counted && !exact {
		return nil
	}
	// Left nil, the four are NULL: the film's peak is not known.
	var bps, video, initBytes *int64
	var isExact *bool
	if peak.Measured() {
		bps, video, initBytes, isExact = &peak.Bps, &peak.VideoBps, &peak.InitBytes, &peak.Exact
	}
	if _, err := tx.Exec(ctx, `UPDATE readings SET peak_bps = $2, video_peak_bps = $3, init_bytes = $4, peak_exact = $5
		WHERE id = $1::uuid`, readingID, bps, video, initBytes, isExact); err != nil {
		return err
	}
	if peak.Measured() && !exact {
		return queueScan(ctx, tx, readingID)
	}
	return dropScan(ctx, tx, readingID)
}

// queueScan puts a reading in line for the count of its packets. A scan
// concluded before is open again, as the film is read again: a later release may
// count what an earlier could not. A scan that is under way is left to end.
func queueScan(ctx context.Context, tx pgx.Tx, readingID string) error {
	_, err := tx.Exec(ctx, `INSERT INTO peak_scans (id) VALUES ($1::uuid)
		ON CONFLICT (id) DO UPDATE SET attempts = 0, retry_at = NULL, reason = NULL WHERE peak_scans.worker IS NULL`, readingID)
	return err
}

// dropScan takes a reading out of line: its peak is counted, or there is
// nothing to count.
func dropScan(ctx context.Context, tx pgx.Tx, readingID string) error {
	_, err := tx.Exec(ctx, "DELETE FROM peak_scans WHERE id = $1::uuid", readingID)
	return err
}

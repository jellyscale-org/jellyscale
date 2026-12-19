package collection

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/media"
)

// storePeak records the peak a read measured on its reading. A read queues no
// count of the film's packets, which reads the whole film: only a Play that needs
// the count asks for one (QueueScan). A film read again keeps an exact peak it
// has: the packets are those of the same content. A release that counts an exact
// peak otherwise must clear the ones stored.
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
		return reopenScan(ctx, tx, readingID)
	}
	return dropScan(ctx, tx, readingID)
}

// QueueScan asks for the packets of a film to be counted in the background, so
// that the bound its Cues gave is replaced by the exact peak. A Play asks when the
// bound does not settle whether the original fits a viewer's cap, and never waits
// for the count: it reads the whole film, and takes as long as that does. versionID
// is the Copy's. A film whose peak is exact or not known is not queued, and a
// count already queued, under way or concluded is left as it is, so that a Play
// never restarts a count that failed: it is open again when the film is read again.
// The reading is locked as it is looked at, so that a count that commits as a Play
// asks is waited for, and the film then seen as counted: a row queued for it
// would stay for good.
func QueueScan(ctx context.Context, pool *pgxpool.Pool, versionID string) error {
	_, err := pool.Exec(ctx, `INSERT INTO peak_scans (id) SELECT id FROM readings WHERE id = $1::uuid AND peak_exact = false
		FOR SHARE ON CONFLICT (id) DO NOTHING`, versionID)
	return err
}

// reopenScan opens again a count that concluded without a result, as the film is
// read again: a later release may count what an earlier could not. A count under
// way is left to end, and a film nobody asked a count of is not queued.
func reopenScan(ctx context.Context, tx pgx.Tx, readingID string) error {
	_, err := tx.Exec(ctx, `UPDATE peak_scans SET attempts = 0, retry_at = NULL, reason = NULL
		WHERE id = $1::uuid AND worker IS NULL`, readingID)
	return err
}

// dropScan takes a reading out of line: its peak is counted, or there is
// nothing to count.
func dropScan(ctx context.Context, tx pgx.Tx, readingID string) error {
	_, err := tx.Exec(ctx, "DELETE FROM peak_scans WHERE id = $1::uuid", readingID)
	return err
}

package collection

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// A check that finds what only a scan can settle, a replaced film or a file
// beside one that is gone, queues one. It saves what it saw with the file in
// the same transaction, so that one sighting never queues twice.

// afterCheck is the scan a check queues.
const afterCheck = "check"

// afterCheckWords are why such a scan runs.
const afterCheckWords = "after a check found a changed file"

// queueCheckScan queues a scan that confirms nothing gone. One that waits
// stands for it and is left as it is, confirmations and all; a running one may
// have listed before the change, so it does not.
func queueCheckScan(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "INSERT INTO scans (trigger) VALUES ($1) ON CONFLICT (state) WHERE state = 'waiting' DO NOTHING", afterCheck)
	return err
}

// queueForReplaced queues a scan for a copy whose file now holds other content,
// seen with token, unless one was queued for that version already.
func queueForReplaced(ctx context.Context, tx pgx.Tx, mediaSourceID, token string) (queued bool, err error) {
	tag, err := tx.Exec(ctx, "UPDATE media_sources SET scan_token = $2 WHERE id = $1::uuid AND scan_token IS DISTINCT FROM $2",
		mediaSourceID, token)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	return true, queueCheckScan(ctx, tx)
}

// queueForMissing queues a scan for a file beside a film that is no longer
// there, once for the version it was last seen with.
func queueForMissing(ctx context.Context, tx pgx.Tx, mediaSourceID, key string) (queued bool, err error) {
	tag, err := tx.Exec(ctx, `UPDATE side_files SET scan_token = seen_token
		WHERE media_source_id = $1::uuid AND key = $2 AND scan_token IS DISTINCT FROM seen_token`, mediaSourceID, key)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	return true, queueCheckScan(ctx, tx)
}

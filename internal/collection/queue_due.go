package collection

import "context"

// What the readers ask for work. A reader polls all the time and there is
// nearly always nothing to do, so each query starts from the few rows that can
// be due, one range of one index for each way of being due. They are gathered
// into an array so that the planner can't choose to start from the library.

// dueCopiesSQL are the unchecked copies that copyDueSQL can pick. $2 is the
// reader's version. The statement's time is used, as the clock's can't bound an
// index; what is picked is then held to the clock's.
const dueCopiesSQL = `ARRAY(
	SELECT id FROM media_sources WHERE unchecked AND state = 'present' AND retry_at IS NULL
	UNION ALL SELECT id FROM media_sources WHERE unchecked AND state = 'present' AND retry_at <= statement_timestamp()
	UNION ALL SELECT id FROM media_sources WHERE unchecked AND state = 'present' AND claimed_reader BETWEEN 1 AND $2 - 1)`

// attachedSQL leaves out the readings no copy can have: those a first read
// leases, which have a content identity and no fingerprint.
const attachedSQL = `(content_identity = '' OR fingerprint <> '')`

// dueReadingsSQL are the readings that can be wanted and due: one that waits
// with no retry time, one whose retry time has come or that a newer reader than
// tried it may take before then, one concluded by an older reader, and one that
// hit a limit before the latest raise. $2 is the reader's version and $4 the
// latest raise.
const dueReadingsSQL = `ARRAY(
	SELECT id FROM readings WHERE state = 'waiting' AND retry_at IS NULL AND ` + attachedSQL + `
	UNION ALL SELECT id FROM readings WHERE retry_at <= statement_timestamp() AND ` + attachedSQL + `
	UNION ALL SELECT id FROM readings WHERE retry_at IS NOT NULL AND claimed_reader < $2 AND ` + attachedSQL + `
	UNION ALL SELECT id FROM readings WHERE state IN ('read', 'failed') AND retry_at IS NULL AND reader < $2
	UNION ALL SELECT id FROM readings WHERE (limits_hit <> '{}' OR failed_limit IS NOT NULL) AND limits_revision < $4)`

// olderReaderSQL are the readings an older reader concluded, which are read
// again in the order the reread indexes keep: the oldest reader first, then as
// waiting work is. $2 is the reader's version.
const olderReaderSQL = `r.state IN ('read', 'failed') AND r.reader < $2`

const rereadOrderSQL = `
	ORDER BY r.reader, r.attempts, r.queued_at DESC, r.id
	FOR UPDATE OF r SKIP LOCKED LIMIT 1`

// dueAgainSQL are the readings this reader concluded that may be read again:
// those a store's fault interrupted, and those that hit a limit before the latest
// raise. $4 is the latest raise.
const dueAgainSQL = `ARRAY(
	SELECT id FROM readings WHERE state = 'read' AND retry_at <= statement_timestamp()
	UNION ALL SELECT id FROM readings WHERE (limits_hit <> '{}' OR failed_limit IS NOT NULL) AND limits_revision < $4)`

// anyDueSQL says whether there is anything for a reader to do: a lease that
// lapsed, or anything one of the claims could pick. It is made of the claims'
// own conditions, and its parameters are queueArguments.
const anyDueSQL = `SELECT EXISTS (SELECT 1 FROM readings WHERE worker IS NOT NULL AND lease_expires_at < clock_timestamp())
	OR EXISTS (SELECT 1 FROM media_sources WHERE worker IS NOT NULL AND lease_expires_at < clock_timestamp())
	OR EXISTS (SELECT 1 FROM side_files WHERE worker IS NOT NULL AND lease_expires_at < clock_timestamp())
	OR EXISTS (SELECT 1` + uncheckedFromSQL + `)
	OR EXISTS (SELECT 1` + uncheckedBesideFromSQL + `)
	OR EXISTS (SELECT 1` + claimableFromSQL + `)
	OR EXISTS (SELECT 1` + claimableBesideFromSQL + `)
	OR EXISTS (SELECT 1` + recheckFromSQL + `)`

// queueArguments are $1 to $4 of the queries over readings.
func (reader *Reader) queueArguments() []any {
	return []any{reader.locationNames(), readerVersion, raisedLimits, limitsRevision()}
}

func (reader *Reader) anyDue(ctx context.Context) (due bool, err error) {
	err = reader.Pool.QueryRow(ctx, anyDueSQL, reader.queueArguments()...).Scan(&due)
	return due, err
}

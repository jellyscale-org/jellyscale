package collection

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A copy is unchecked when its file has been seen with a version it was not
// checked at. Nothing read earlier is used for it until a check succeeds.
// Unchecking raises the copy's count of changes, which stops whatever is
// reading it from committing.

// Uncheck is what a read pinned to a version does when it fails because the
// file changed. A read that fails after the copy was checked at another version
// is late, and changes nothing. A copy that was checked until now starts the
// check's retries afresh: any wait on it was for a job's read.
func Uncheck(ctx context.Context, pool *pgxpool.Pool, mediaSourceID, pinnedToken string) error {
	_, err := pool.Exec(ctx, `UPDATE media_sources SET checked_token = NULL, changes = changes + 1,
		attempts = CASE WHEN checked_token IS NULL THEN attempts ELSE 0 END,
		retry_at = CASE WHEN checked_token IS NULL THEN retry_at END
		WHERE id = $1::uuid AND (checked_token IS NULL OR checked_token = $2)`, mediaSourceID, pinnedToken)
	return err
}

// HoldCopy keeps library jobs off a checked copy whose store did not give it: a minute, and longer each time it fails
// again within a day of being tried, up to a day. What is known about the file stays.
func HoldCopy(ctx context.Context, pool *pgxpool.Pool, mediaSourceID string) error {
	_, err := pool.Exec(ctx, `UPDATE media_sources m SET attempts = next.attempts,
		retry_at = clock_timestamp() + LEAST(make_interval(mins => 1) * power(2, LEAST(next.attempts - 1, 11)), interval '1 day')
		FROM (SELECT CASE WHEN retry_at > clock_timestamp() - interval '1 day' THEN attempts + 1 ELSE 1 END AS attempts
			FROM media_sources WHERE id = $1::uuid) AS next
		WHERE m.id = $1::uuid AND m.checked_token IS NOT NULL AND (m.retry_at IS NULL OR m.retry_at <= clock_timestamp())`, mediaSourceID)
	return err
}

// UncheckBeside is Uncheck for a file beside a copy, named by either file of a
// pair. A read pinned to a version the file was not checked at is late.
func UncheckBeside(ctx context.Context, pool *pgxpool.Pool, mediaSourceID, key, pinnedToken string) error {
	_, err := pool.Exec(ctx, `UPDATE side_files SET checked_token = NULL, changes = changes + 1
		WHERE media_source_id = $1::uuid AND (key = $2 OR partner_key = $2)
			AND (checked_token IS NULL OR $3 = ANY(string_to_array(checked_token, E'\n')))`, mediaSourceID, key, pinnedToken)
	return err
}

// seenSetSQL unchecks the copies a scan saw with another version than the one
// they were checked at, or last seen with. Retries start afresh for it.
const seenSetSQL = `UPDATE media_sources m SET checked_token = NULL, changes = m.changes + 1, seen_token = listed.token,
	reason = CASE WHEN m.seen_token IS DISTINCT FROM listed.token THEN NULL ELSE m.reason END,
	attempts = CASE WHEN m.seen_token IS DISTINCT FROM listed.token THEN 0 ELSE m.attempts END,
	retry_at = CASE WHEN m.seen_token IS DISTINCT FROM listed.token THEN NULL ELSE m.retry_at END
	FROM unnest($1::text[], $2::text[], $3::text[]) AS listed(match, location, token)
	WHERE (m.checked_token <> listed.token OR m.checked_token IS NULL AND m.seen_token IS DISTINCT FROM listed.token)
		AND `

// uncheckListed unchecks each copy listed at its place with another version.
// A disc's reading is given with its row.
func uncheckListed(ctx context.Context, tx pgx.Tx, files []*foundFile) (bool, error) {
	var keys, locations, tokens []string
	for _, file := range files {
		if !file.unreadableKind() {
			keys, locations, tokens = append(keys, file.Key), append(locations, file.Location), append(tokens, file.Token)
		}
	}
	tag, err := tx.Exec(ctx, seenSetSQL+"m.store_key = listed.match AND m.location = listed.location", keys, locations, tokens)
	if err != nil {
		return false, err
	}
	// A file recorded as gone that is listed again is checked now, not after its
	// wait; it stays gone until the check finds it.
	back, err := tx.Exec(ctx, `UPDATE media_sources m SET retry_at = NULL FROM unnest($1::text[], $2::text[]) AS listed(match, location)
		WHERE m.store_key = listed.match AND m.location = listed.location AND m.missing AND m.retry_at IS NOT NULL`, keys, locations)
	return tag.RowsAffected()+back.RowsAffected() > 0, err
}

func uncheckMoved(ctx context.Context, tx pgx.Tx, mediaSourceID, token string) error {
	_, err := tx.Exec(ctx, seenSetSQL+"m.id = listed.match::uuid", []string{mediaSourceID}, []string{""}, []string{token})
	return err
}

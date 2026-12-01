package collection

import (
	"cmp"
	"context"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
)

// printReplaced names the films a check found replaced, and the files beside a
// film it found gone, until a scan has settled them.
func printReplaced(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	return printKeys(ctx, tx, out, `SELECT store_key, location,
			'was replaced: it waits for a scan to be checked. A scan is queued; it confirms nothing gone.'
		FROM media_sources WHERE state = 'present' AND checked_token IS NULL AND scan_token <> object_etag AND NOT missing
		UNION ALL
		SELECT store_key, location, 'is no longer there: a scan is queued. It confirms nothing gone.'
		FROM media_sources WHERE state = 'present' AND checked_token IS NULL AND missing
		UNION ALL
		SELECT CASE s.reason WHEN '`+besidePartnerMissing+`' THEN s.partner_key ELSE s.key END, m.location,
			NULL
		FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
		WHERE m.state = 'present' AND s.checked_token IS NULL AND s.scan_token = s.seen_token
			AND s.reason IN ('`+besideMissing+`', '`+besidePartnerMissing+`')
		ORDER BY 2, 1`)
}

func printKeys(ctx context.Context, tx pgx.Tx, out io.Writer, query string) error {
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return err
	}
	var key, location string
	var replaced *string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &replaced}, func() error {
		if replaced == nil {
			_, err := fmt.Fprintf(out, "%s in location %s, a file beside a film, is no longer there: a scan is queued. It confirms nothing gone.\n",
				key, location)
			return err
		}
		_, err := fmt.Fprintf(out, "%s in location %s %s\n", key, location, *replaced)
		return err
	})
	return err
}

// printBesideFailures names each file beside a film whose last attempt came to
// nothing: the store's fault with it, if it had one, else its reading's.
func printBesideFailures(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT s.key, m.location, COALESCE(s.reason, ''), COALESCE(r.reason, ''),
			COALESCE(r.failed_limit, '')
		FROM side_files s JOIN media_sources m ON m.id = s.media_source_id LEFT JOIN readings r ON r.id = s.reading_id
		WHERE m.state = 'present' AND COALESCE(s.reason, '') NOT IN ('`+besideMissing+`', '`+besidePartnerMissing+`')
			AND (s.reason IS NOT NULL OR s.checked_token IS NOT NULL AND r.reason IS NOT NULL)
		ORDER BY m.location, s.key`)
	if err != nil {
		return err
	}
	var key, location, storeFault, reason, limit string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &storeFault, &reason, &limit}, func() error {
		words, next := failureWords(cmp.Or(storeFault, reason), cmp.Or(faultLimit(storeFault), limit))
		if cmp.Or(storeFault, reason) == "not-a-video" {
			words = "it is not a file of its kind that can be read"
		}
		_, err := fmt.Fprintf(out, "Could not read what %s in location %s holds: %s.\n%s\n", key, location, words, next)
		return err
	})
	return err
}

// printBesideLimits names each file beside a film that was read, but not all of
// it kept.
func printBesideLimits(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT s.key, m.location, hit
		FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
		JOIN readings r ON r.id = s.reading_id, unnest(r.limits_hit) AS hit
		WHERE m.state = 'present' AND s.checked_token IS NOT NULL AND r.state = 'read' ORDER BY m.location, s.key, hit`)
	if err != nil {
		return err
	}
	var key, location, limit string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &limit}, func() error {
		_, err := fmt.Fprintln(out, limitLine(key, location, limit, limit))
		return err
	})
	return err
}

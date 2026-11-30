package collection

import (
	"cmp"
	"context"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
)

// printReadings prints what is true now of the reading of the films.
func printReadings(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	for _, section := range []func(context.Context, pgx.Tx, io.Writer) error{
		printReadingTotals, printReadingLimits, printDiscs, printReadingFailures,
	} {
		if err := section(ctx, tx, out); err != nil {
			return err
		}
	}
	return nil
}

func printReadingTotals(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	var read, failed, unsupported, waiting int
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE r.state = 'read'),
			count(*) FILTER (WHERE r.state = 'failed' OR m.reason IS NOT NULL),
			count(*) FILTER (WHERE r.state = 'unsupported'),
			count(*) FILTER (WHERE r.state = 'waiting' AND m.reason IS NULL)
		FROM media_sources m JOIN readings r ON r.id = m.reading_id WHERE m.state = 'present'`).
		Scan(&read, &failed, &unsupported, &waiting)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Reading: %d files read, %d could not be read, %d of a kind that can't be read yet.\n", read, failed, unsupported)
	if err != nil || waiting == 0 {
		return err
	}
	_, err = fmt.Fprintf(out, "%d files are waiting to be read.\n", waiting)
	return err
}

// printReadingLimits names each film that was read, but not all of it kept.
func printReadingLimits(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT m.store_key, m.location, hit FROM media_sources m
		JOIN readings r ON r.id = m.reading_id, unnest(r.limits_hit) AS hit
		WHERE m.state = 'present' AND r.state = 'read' ORDER BY m.location, m.store_key, hit`)
	if err != nil {
		return err
	}
	var key, location, limit string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &limit}, func() error {
		_, err := fmt.Fprintln(out, limitLine(key, location, limit))
		return err
	})
	return err
}

func limitLine(key, location, limit string) string {
	const index = "Read %s in location %s, but its %s jellyscale's limit on %s; this does not mean the file is damaged. %s"
	switch limit {
	case "keyframes":
		return fmt.Sprintf(index, key, location, "keyframe index passes", limit,
			"Devices that can't play the original may get a re-encoded picture.")
	case "image cue points":
		return fmt.Sprintf(index, key, location, "subtitle positions pass", limit,
			"After a seek, an image subtitle drawn into the picture may be missing until the next one.")
	}
	return fmt.Sprintf("Read %s in location %s: %s passes jellyscale's limit, so it was cut.", key, location, limit)
}

func printDiscs(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT m.store_key, m.location FROM media_sources m
		JOIN readings r ON r.id = m.reading_id
		WHERE m.state = 'present' AND r.state = 'unsupported' ORDER BY m.location, m.store_key`)
	if err != nil {
		return err
	}
	var key, location string
	_, err = pgx.ForEachRow(rows, []any{&key, &location}, func() error {
		_, err := fmt.Fprintf(out, "%s in location %s is a disc: this kind can't be read yet.\n", key, location)
		return err
	})
	return err
}

// printReadingFailures names each file whose last attempt came to nothing: the
// store's fault with the copy, if it had one, else the reading's.
func printReadingFailures(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT m.store_key, m.location, COALESCE(m.reason, ''), COALESCE(r.reason, ''), COALESCE(r.failed_limit, '')
		FROM media_sources m JOIN readings r ON r.id = m.reading_id
		WHERE m.state = 'present' AND (r.reason IS NOT NULL OR m.reason IS NOT NULL) ORDER BY m.location, m.store_key`)
	if err != nil {
		return err
	}
	var key, location, storeFault, reason, limit string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &storeFault, &reason, &limit}, func() error {
		words, next := failureWords(cmp.Or(storeFault, reason), limit)
		_, err := fmt.Fprintf(out, "Could not read what %s in location %s holds: %s.\n%s\n", key, location, words, next)
		return err
	})
	return err
}

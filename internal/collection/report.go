package collection

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type reported struct {
	id      int64
	trigger string
	state   string
	since   time.Time
	cause   string
	counts  counts
}

const reportedColumns = "SELECT id, trigger, state, requested_at, COALESCE(cause, ''), counts FROM scans "

// Report prints the waiting or running scan, the last finished one and any
// stopped one after it, each with its lines. disagree says that running workers
// declare different films locations, which keeps a scan waiting.
func Report(ctx context.Context, pool *pgxpool.Pool, disagree bool, out io.Writer) error {
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, reportedColumns+`WHERE state IN ('waiting', 'running')
				OR id = (SELECT max(id) FROM scans WHERE state = 'finished')
				OR state = 'stopped' AND id > (SELECT COALESCE(max(id), 0) FROM scans WHERE state = 'finished')
			ORDER BY CASE WHEN state IN ('running', 'waiting') THEN 0 WHEN state = 'finished' THEN 1 ELSE 2 END, id`)
		if err != nil {
			return err
		}
		var scan reported
		var totals *counts
		var scans []reported
		if _, err := pgx.ForEachRow(rows, []any{&scan.id, &scan.trigger, &scan.state, &scan.since, &scan.cause, &totals}, func() error {
			if totals != nil {
				scan.counts = *totals
			}
			scans = append(scans, scan)
			return nil
		}); err != nil {
			return err
		}
		if len(scans) == 0 {
			_, err := fmt.Fprintln(out, "No scan has been asked for.")
			return err
		}
		for _, each := range scans {
			if err := each.print(ctx, tx, disagree, out); err != nil {
				return err
			}
		}
		return nil
	})
}

func (scan reported) headline(disagree bool) (string, error) {
	switch scan.state {
	case "waiting":
		if disagree {
			return waitingLine(scan.id, scan.since) + "\n" + disagreementLine(scan.id), nil
		}
		return waitingLine(scan.id, scan.since), nil
	case "running":
		return startedLine(claimed{id: scan.id, trigger: scan.trigger}), nil
	case "finished":
		return finishedLine(scan.id, scan.counts), nil
	case "stopped":
		return stoppedLine(scan.id, scan.cause), nil
	}
	return "", errors.New("a scan is in no known state")
}

func (scan reported) print(ctx context.Context, tx pgx.Tx, disagree bool, out io.Writer) error {
	headline, err := scan.headline(disagree)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, headline); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, "SELECT line FROM scan_notes WHERE scan_id = $1 ORDER BY id", scan.id)
	if err != nil {
		return err
	}
	var line string
	_, err = pgx.ForEachRow(rows, []any{&line}, func() error {
		_, err := fmt.Fprintln(out, line)
		return err
	})
	if err != nil {
		return err
	}
	return printReadings(ctx, tx, out)
}

func printReadings(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	var read, failed, unsupported int
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE r.state = 'read'),
			count(*) FILTER (WHERE r.state = 'failed' OR m.reason <> ''),
			count(*) FILTER (WHERE r.state = 'unsupported')
		FROM media_sources m JOIN readings r ON r.id = m.reading_id WHERE m.state = 'present'`).Scan(&read, &failed, &unsupported)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "Reading: %d files read, %d could not be read, %d of a kind that can't be read yet.\n", read, failed, unsupported); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT m.store_key, m.location, hit FROM media_sources m
		JOIN readings r ON r.id = m.reading_id, unnest(r.limits_hit) AS hit
		WHERE m.state = 'present' AND r.state = 'read' ORDER BY m.location, m.store_key`)
	if err != nil {
		return err
	}
	var key, location, limit string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &limit}, func() error {
		_, err := fmt.Fprintf(out, "Read %s in location %s: %s passes jellyscale's limit, so it was cut.\n", key, location, limit)
		return err
	})
	if err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT m.store_key, m.location FROM media_sources m
		JOIN readings r ON r.id = m.reading_id
		WHERE m.state = 'present' AND r.state = 'unsupported' ORDER BY m.location, m.store_key`)
	if err != nil {
		return err
	}
	_, err = pgx.ForEachRow(rows, []any{&key, &location}, func() error {
		_, err := fmt.Fprintf(out, "%s in location %s is a disc: this kind can't be read yet.\n", key, location)
		return err
	})
	if err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT m.store_key, m.location, COALESCE(r.reason, ''), COALESCE(r.limits_hit[1], ''), COALESCE(m.reason, '')
		FROM media_sources m JOIN readings r ON r.id = m.reading_id
		WHERE m.state = 'present' AND (r.state = 'failed' OR m.reason <> '') ORDER BY m.location, m.store_key`)
	if err != nil {
		return err
	}
	var reason, failedLimit, storeReason string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &reason, &failedLimit, &storeReason}, func() error {
		fault := cmp.Or(reason, storeReason)
		words, again := readingFailureWords(fault, failedLimit)
		if _, err := fmt.Fprintf(out, "Could not read what %s in location %s holds: %s.\n", key, location, words); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, again)
		return err
	})
	return err
}

func readingFailureWords(reason, limit string) (string, string) {
	switch reason {
	case "not-a-video":
		return "it is not a video that can be read", "It is not read again until the file changes."
	case "no-picture":
		return "it has no picture", "It is not read again until the file changes."
	case "over-limit":
		words := "reading it passes jellyscale's limit"
		if limit != "" {
			words += " on " + limit
		}
		words += "; this does not mean the file is damaged"
		if limit == "time" || limit == "memory" {
			return words, "It is tried again."
		}
		return words, "It is read again when the limit is raised."
	case "store-refused", "store-timeout", "cut-short", "changed", "store-failed":
		return storeWords(reason), "It is tried again."
	}
	return "reading it failed", "It is tried again."
}

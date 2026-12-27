package collection

import (
	"bytes"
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
	// Written to out only after the transaction: a reader of out that is slow, as a pager is, would end it.
	var report bytes.Buffer
	if err := readReport(ctx, pool, disagree, &report); err != nil {
		return err
	}
	_, err := report.WriteTo(out)
	return err
}

func readReport(ctx context.Context, pool *pgxpool.Pool, disagree bool, out io.Writer) error {
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, reportedColumns+`WHERE state IN ('waiting', 'running')
				OR id = (SELECT max(id) FROM scans WHERE state = 'finished' AND changed)
				OR (NOT EXISTS (SELECT 1 FROM scans WHERE state = 'finished' AND changed)
					AND id = (SELECT max(id) FROM scans WHERE state = 'finished'))
				OR (state = 'stopped' AND id > COALESCE((SELECT max(id) FROM scans WHERE state = 'finished' AND changed), 0))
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
		if err := printQuietScheduled(ctx, tx, out); err != nil {
			return err
		}
		// What was read of the films is as it is now, whichever scan listed them.
		return printReadings(ctx, tx, out)
	})
}

func printQuietScheduled(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	var id int64
	var ended *time.Time
	var totals *counts
	err := tx.QueryRow(ctx, `SELECT id, ended_at, counts FROM scans
		WHERE state = 'finished' AND NOT changed
		  AND id > COALESCE((SELECT max(id) FROM scans WHERE state = 'finished' AND changed), 0)
		ORDER BY id DESC LIMIT 1`).Scan(&id, &ended, &totals)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	when := "unknown time"
	if ended != nil {
		when = ended.UTC().Format(time.RFC3339)
	}
	if totals != nil && totals.Held > 0 {
		_, err = fmt.Fprintf(out, "Latest scheduled scan %d finished at %s with no changes (%d held).\n", id, when, totals.Held)
		return err
	}
	_, err = fmt.Fprintf(out, "Latest scheduled scan %d finished at %s with no changes.\n", id, when)
	return err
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
	// A scan the server queued by itself is said to be one, and why. A running
	// one's headline says so.
	if checkScanWords[scan.trigger] != "" && scan.state != "running" {
		if _, err := fmt.Fprintf(out, "Scan %d was queued by the server %s.\n", scan.id, checkScanWords[scan.trigger]); err != nil {
			return err
		}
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
	return err
}

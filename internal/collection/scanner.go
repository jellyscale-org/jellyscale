package collection

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	pollEvery = 500 * time.Millisecond
	// blockedEvery bounds how often a worker says that it waits for agreement.
	blockedEvery = time.Minute
	stopBound    = 5 * time.Second
)

// Scanner runs the scans a worker takes from the queue.
type Scanner struct {
	Pool      *pgxpool.Pool
	Locations []Location // The films locations the worker declares.
	Worker    string
	// Disagree says whether the running workers declare different films
	// locations.
	Disagree func(context.Context, pgx.Tx) (bool, error)
	Out      io.Writer // Gets a line for each state of a scan.
}

func (scanner *Scanner) say(line string) { fmt.Fprintln(scanner.Out, line) }

// Run takes scans until ctx ends.
func (scanner *Scanner) Run(ctx context.Context) {
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	var saidBlocked time.Time
	for ctx.Err() == nil {
		next, err := scanner.claim(ctx)
		var blocked errBlocked
		switch {
		case errors.As(err, &blocked):
			if time.Since(saidBlocked) >= blockedEvery {
				saidBlocked = time.Now()
				scanner.say(blocked.Error())
			}
		case err != nil && ctx.Err() == nil:
			slog.Warn("taking a scan from the queue failed: " + stopCause(err))
		case next != nil:
			scanner.run(ctx, *next)
			continue
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

// run runs a claimed scan, and says how it ended.
func (scanner *Scanner) run(ctx context.Context, next claimed) {
	scanner.say(startedLine(next))
	held := lease{scanner.Pool, next.id, scanner.Worker}
	working, lost := context.WithCancelCause(ctx)
	defer lost(nil)
	go held.keep(working, lost)
	totals, unanswered, err := scanner.scan(working, held, next.gone)
	if err == nil {
		for _, line := range unanswered {
			scanner.say(line)
		}
		scanner.say(finishedLine(next.id, totals))
		return
	}
	cause := stopCause(err)
	switch {
	case errors.Is(err, errLeaseLost) || errors.Is(context.Cause(working), errLeaseLost):
		// The scan may be another worker's now: nothing of it is written.
		scanner.say(stoppedLine(next.id, errLeaseLost.Error()))
		return
	case ctx.Err() != nil:
		cause = "the worker is stopping"
	}
	if err := scanner.stop(context.WithoutCancel(ctx), held, cause); err != nil {
		// The lease lapses, and a worker takes the scan over.
		slog.Warn("marking a scan stopped failed: " + stopCause(err))
	}
	scanner.say(stoppedLine(next.id, cause))
}

// stop ends a scan that can't go on. What it wrote stays; it hides and holds
// nothing, and keeps no confirmation.
func (scanner *Scanner) stop(ctx context.Context, held lease, cause string) error {
	ctx, cancel := context.WithTimeout(ctx, stopBound)
	defer cancel()
	_, err := scanner.Pool.Exec(ctx, `UPDATE scans SET state = 'stopped', ended_at = now(), cause = $3
		WHERE id = $1 AND worker = $2 AND state = 'running'`, held.scan, held.worker, cause)
	return err
}

// stopCause is why a scan stopped, in fixed words: a database's own may quote
// a file's key.
func stopCause(err error) string {
	var refused *pgconn.PgError
	switch {
	case errors.Is(err, errDisagreement), errors.Is(err, errLeaseLost):
		return err.Error()
	case errors.As(err, &refused):
		return "the database refused a statement (SQLSTATE " + refused.Code + ")"
	}
	return "the database could not be reached"
}

// scan lists the locations, follows the files, writes what changed in batches
// and finishes.
func (scanner *Scanner) scan(ctx context.Context, held lease, confirmed []string) (counts, []string, error) {
	known, err := loadCatalogue(ctx, scanner.Pool)
	if err != nil {
		return counts{}, nil, err
	}
	found, err := listLocations(ctx, scanner.Locations, known.readKeysAt)
	if err != nil {
		return counts{}, nil, err
	}
	known.found = found
	// Another version of a file unchecks its copy before anything is read of
	// it, so that nothing read earlier is used even if this scan stops here.
	err = held.transaction(ctx, func(tx pgx.Tx) error {
		if err := uncheckListed(ctx, tx, found.files); err != nil {
			return err
		}
		return uncheckListedBeside(ctx, tx, found.files)
	})
	if err != nil {
		return counts{}, nil, err
	}
	if err := identify(ctx, found, scanner.Locations, known); err != nil {
		return counts{}, nil, err
	}
	decided := known.follow(confirmed)
	known.revealFound()
	if err := known.writeBatches(ctx, held); err != nil {
		return counts{}, nil, err
	}
	if err := known.writeBeside(ctx, held); err != nil {
		return counts{}, nil, err
	}
	totals, lines := known.settle(decided)
	// After settle, which decides the titles and files a picture can be chosen for.
	wide, err := known.chooseWidePictures(ctx, scanner.Locations)
	if err != nil {
		return counts{}, nil, err
	}
	return totals, found.unanswered, scanner.finish(ctx, held, known, totals, append(lines, wide...))
}

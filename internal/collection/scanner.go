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
	// Interval is how often scheduled scans run across the cluster. Zero
	// disables scheduled scans.
	Interval time.Duration
	// Grace is how long a scheduled scan waits before applying a rename, split,
	// join, or identifier adoption on a title. Zero uses DefaultScheduledGrace.
	Grace time.Duration
	// Now returns the current time for grace checks. Nil uses Postgres's
	// clock_timestamp().
	Now func() time.Time
	// Hub delivers jellyscale_collection LISTEN/NOTIFY wakeups. Nil falls back
	// to polling on pollEvery.
	Hub *Hub
	// MinStabilityInterval is the minimum elapsed time required between two
	// observations of a create-only file before it can be treated as stable.
	// Zero uses DefaultMinStabilityInterval (2s).
	MinStabilityInterval time.Duration
	// StabilityBackoffs controls retry delays for create-only hints whose files
	// are still changing or failing transiently. Empty uses
	// defaultStabilityBackoffs (5s, 10s, 30s).
	StabilityBackoffs []time.Duration
	// ExternalRetryBackoffs controls bounded backoff retries when an external
	// (remote watcher) hint inspects a folder that is not yet visible or has no
	// visible changes yet due to SMB/NFS directory or attribute caching. Empty
	// uses defaultExternalRetryBackoffs (2s, 5s, 10s, 20s).
	ExternalRetryBackoffs []time.Duration
	// MaxTargetedBatch caps how many dirty folders are drained in one pass and
	// sets the threshold above which scheduled scans promote to a catch-up scan.
	// Zero uses defaultMaxTargetedBatch (100).
	MaxTargetedBatch int

	saidHintsBlocked time.Time
}

func (scanner *Scanner) say(line string) { fmt.Fprintln(scanner.Out, line) }

// Run takes scans until ctx ends.
func (scanner *Scanner) Run(ctx context.Context) {
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	hintCh, stopHints := scanner.Hub.Subscribe(HintNotify)
	defer stopHints()
	scanCh, stopScans := scanner.Hub.Subscribe(ScanNotify)
	defer stopScans()
	var saidBlocked time.Time
	var nextScheduleCheck time.Time
	for ctx.Err() == nil {
		next, err := scanner.claim(ctx)
		var blocked errBlocked
		var continueNow bool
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
			nextScheduleCheck = time.Time{}
			continue
		default:
			didWork, queuedScan, hintErr := scanner.runHints(ctx)
			if hintErr != nil && ctx.Err() == nil {
				slog.Warn("processing scan hints failed: " + stopCause(hintErr))
			} else if queuedScan || didWork {
				continueNow = true
			}
		}
		if scanner.Interval > 0 && time.Now().After(nextScheduleCheck) {
			queued, nextCheck, err := queueScheduled(ctx, scanner.Pool, scanner.Interval)
			if err != nil && ctx.Err() == nil {
				slog.Warn("queueing a scheduled scan failed: " + stopCause(err))
				nextScheduleCheck = time.Now().Add(min(scanner.Interval, time.Minute))
			} else {
				nextScheduleCheck = nextCheck
				if queued {
					continue
				}
			}
		}
		if continueNow {
			continue
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-hintCh:
		case <-scanCh:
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
	totals, unanswered, err := scanner.scan(working, held, next.trigger, next.gone)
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
	_, err := scanner.Pool.Exec(ctx, `UPDATE scans SET state = 'stopped', ended_at = now(), cause = $3, changed = false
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
func (scanner *Scanner) scan(ctx context.Context, held lease, trigger string, confirmed []string) (counts, []string, error) {
	known, err := loadCatalogue(ctx, scanner.Pool)
	if err != nil {
		return counts{}, nil, err
	}
	if scanner.Now != nil {
		known.started = scanner.Now()
	}
	known.trigger = trigger
	known.scheduled = trigger == onSchedule
	known.requested = trigger == onRequest
	if known.scheduled {
		if scanner.Grace > 0 {
			known.grace = scanner.Grace
		} else {
			known.grace = DefaultScheduledGrace
		}
	}
	if err := known.loadPending(ctx, scanner.Pool); err != nil {
		return counts{}, nil, err
	}
	found, err := listLocations(ctx, scanner.Locations, known.readKeysAt)
	if err != nil {
		return counts{}, nil, err
	}
	known.found = found
	// Another version of a file unchecks its copy before anything is read of
	// it, so that nothing read earlier is used even if this scan stops here.
	var unchecked bool
	err = held.transaction(ctx, func(tx pgx.Tx) error {
		u1, err := uncheckListed(ctx, tx, found.files)
		if err != nil {
			return err
		}
		u2, err := uncheckListedBeside(ctx, tx, found.files)
		if err != nil {
			return err
		}
		unchecked = u1 || u2
		return nil
	})
	if err != nil {
		return counts{}, nil, err
	}
	if err := identify(ctx, found, scanner.Locations, known); err != nil {
		return counts{}, nil, err
	}
	decided := known.follow(confirmed)
	known.revealFound()
	wrote, batchNotes, err := known.writeBatches(ctx, held)
	if err != nil {
		return counts{}, nil, err
	}
	besideChanged, err := known.writeBeside(ctx, held, storagePolicies(scanner.Locations))
	if err != nil {
		return counts{}, nil, err
	}
	totals, lines := known.settle(decided)
	// After settle, which decides the titles and files a picture can be chosen for.
	wide, err := known.chooseWidePictures(ctx, scanner.Locations)
	if err != nil {
		return counts{}, nil, err
	}
	nfos, err := known.readNFOs(ctx, scanner.Pool, scanner.Locations)
	if err != nil {
		return counts{}, nil, err
	}
	lines = append(append(lines, wide...), nfos...)
	return totals, found.unanswered, scanner.finish(ctx, held, known, totals, batchNotes, lines, unchecked || wrote || besideChanged)
}

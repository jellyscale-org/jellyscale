package playback

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// failureQueueSize bounds the records waiting for the failure writer. Full
// means drop (and count), never wait: a refused Play or an ending report must
// not be slowed by tracing.
const failureQueueSize = 64

// failWriteWait bounds one background write of a failure record.
const failWriteWait = 15 * time.Second

// failureRecord is a failure handed to the writer, with the event's own
// moment: captured here, so a delayed write still carries the time the thing
// happened, and two replicas' events keep their order.
type failureRecord struct {
	kind, titleID, versionID string
	reason                   Refusal
	why                      cause
	at                       time.Time
}

// Failure is one refused Play or failed end, as the operator's trace command
// shows it: the film and version, the viewer's reason, the cause and the
// change that fixes it, and the moment. It names no viewer, device or link.
type Failure struct {
	Title     string
	Year      *int
	VersionID string // "" when the refused version is not known.
	Kind      string // refused or ended.
	At        time.Time
	Reason    string
	Cause     string
	Fix       string
}

// recordFailure hands one traceable record of a refused Play or a failed
// end to the failure writer, beside the operator's log line for it and from
// the same facts. It never blocks and never fails the answer the viewer was
// given: with the writer's queue full the record is dropped and counted, and
// a database that does not answer loses it in the writer, silently. Only a
// server-resolved version id is kept; anything else is stored as none.
func (service *Service) recordFailure(kind, titleID, versionID string, reason Refusal, why cause) {
	if service.Pool == nil || !idShape.MatchString(titleID) {
		return
	}
	record := failureRecord{kind: kind, titleID: titleID, reason: reason, why: why, at: time.Now()}
	if idShape.MatchString(versionID) {
		record.versionID = versionID
	}
	service.startFailureWriter()
	service.enqueueFailure(record)
}

// enqueueFailure queues record for the writer without waiting, dropping and
// counting it when the queue is full. False when dropped.
func (service *Service) enqueueFailure(record failureRecord) bool {
	select {
	case service.failCh <- record:
		return true
	default:
		service.failDropped.Add(1)
		return false
	}
}

// startFailureWriter starts this process's one failure writer on first use.
func (service *Service) startFailureWriter() {
	service.failOnce.Do(func() {
		service.failCh = make(chan failureRecord, failureQueueSize)
		go service.drainFailures()
	})
}

// drainFailures writes queued failure records in the order they were handed
// over, each with its event's moment. A write the database does not answer
// within failWriteWait is lost; the queue moves on either way.
func (service *Service) drainFailures() {
	for record := range service.failCh {
		var version any
		if record.versionID != "" {
			version = record.versionID
		}
		ctx, cancel := context.WithTimeout(context.Background(), failWriteWait)
		_, _ = service.Pool.Exec(ctx, `INSERT INTO playback_failures (kind, title_id, version_id, reason, cause, fix, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, record.kind, record.titleID, version, string(record.reason), record.why.why, record.why.fix, record.at)
		cancel()
	}
}

// Trace finds the failures of the films named title (case-insensitive, all
// titles of that name together) nearest to at, up to five, among those still
// retained: Keep after the failure, as playback records are kept. retainedFrom
// is that window's start on the database's clock. A moment before it finds
// nothing: the failure is unavailable, never guessed at from the nearest
// retained record however far away that is. Titles are the collection's, read
// here only to name the film the recorded failure was of.
func Trace(ctx context.Context, pool *pgxpool.Pool, title string, at time.Time) (found []Failure, retainedFrom time.Time, err error) {
	var now time.Time
	if err := pool.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return nil, time.Time{}, err
	}
	retainedFrom = now.Add(-Keep)
	if at.Before(retainedFrom) {
		return nil, retainedFrom, nil
	}
	rows, err := pool.Query(ctx, `SELECT i.name, i.year, COALESCE(f.version_id::text, ''), f.kind, f.at, f.reason, f.cause, f.fix
		FROM playback_failures f JOIN items i ON i.id = f.title_id
		WHERE lower(i.name) = lower($1) AND f.at >= $2
		ORDER BY abs(extract(epoch FROM (f.at - $3))), f.at DESC, f.id DESC
		LIMIT 5`, title, retainedFrom, at)
	if err != nil {
		return nil, retainedFrom, err
	}
	found, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Failure])
	return found, retainedFrom, err
}

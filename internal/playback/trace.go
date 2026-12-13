package playback

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// failureQueueSize bounds the records waiting for the failure writer. Full
// means drop (and count), never wait: a refused Play or an ending report must
// not be slowed by tracing.
const failureQueueSize = 64

// failWriteWait bounds one background write of a failure record.
const failWriteWait = 15 * time.Second

// failureBackoff is how long the failure writer waits after a failed write
// before it probes again: an outage says so in two lines, not one per record.
const failureBackoff = 5 * time.Second

const (
	traceAwayLine      = "playback failure records cannot be written while the database is away; tracing is unavailable"
	traceRecoveredLine = "playback failure tracing recovered after the database came back"
)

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
// change that fixes it, and the moment. Repeated identical failures (same
// title, version, kind, reason and cause) are one Failure with their count
// and first and last moments, so repeats cannot crowd out the nearest five.
// At is the occurrence nearest the moment asked for. A Failure names no
// viewer, device or link.
type Failure struct {
	Title     string
	Year      *int
	VersionID string // "" when the refused version is not known.
	Kind      string // refused or ended.
	FirstAt   time.Time
	LastAt    time.Time
	At        time.Time
	Count     int64
	Reason    string
	Cause     string
	Fix       string
}

// recordFailure hands one traceable record of a refused Play or a failed
// end to the failure writer, beside the operator's log line for it and from
// the same facts. It never blocks and never fails the answer the viewer was
// given: with the writer's queue full the record is dropped and counted, and
// a database that does not answer loses it in the writer, which says so in
// fixed words. Only a server-resolved version id is kept; anything else is
// stored as none.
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

// dropped counts one record lost while the queue was full or a write failed.
// The outage counter is incremented here, at the moment of the drop, so a
// recovery line cannot miss records that overflowed before the writer noticed
// the failure.
func (service *Service) dropped() {
	service.failDropped.Add(1)
	service.failOutageDropped.Add(1)
}

// enqueueFailure queues record for the writer without waiting, dropping and
// counting it when the queue is full. False when dropped.
func (service *Service) enqueueFailure(record failureRecord) bool {
	select {
	case service.failCh <- record:
		return true
	default:
		service.dropped()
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
// over, each with its event's moment, on a connection of its own — never one
// of the request pool's. That connection has no outage tracer: a failure here
// must not reset a request connection that can still reach Postgres. After a
// failed write it backs off and probes before trying again, so a recovery line
// is sent even when nothing is queued. An outage says so once when it starts
// and once when it recovers, with records dropped counted when they are dropped
// and replies lost after a write counted apart, since those rows may be stored.
func (service *Service) drainFailures() {
	writeWait := service.FailureWriteWait
	if writeWait <= 0 {
		writeWait = failWriteWait
	}
	var conn *pgx.Conn
	defer func() {
		if conn != nil {
			_ = conn.Close(context.Background())
		}
	}()
	connect := func() error {
		config := service.Pool.Config().ConnConfig.Copy()
		// The request pool's tracer would mark it away and reset its
		// connections when this connection fails. Tracing is not a request.
		config.Tracer = nil
		ctx, cancel := context.WithTimeout(context.Background(), writeWait)
		defer cancel()
		var err error
		conn, err = pgx.ConnectConfig(ctx, config)
		return err
	}
	// lostReply says the insert may have been stored: only a deadline or a
	// cancellation after it was sent leaves that doubt. A connection that never
	// opened wrote nothing and is always a drop.
	write := func(record failureRecord) (err error, lostReply bool) {
		if conn == nil {
			if err := connect(); err != nil {
				return err, false
			}
		}
		var version any
		if record.versionID != "" {
			version = record.versionID
		}
		ctx, cancel := context.WithTimeout(context.Background(), writeWait)
		_, err = conn.Exec(ctx, `INSERT INTO playback_failures (kind, title_id, version_id, reason, cause, fix, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, record.kind, record.titleID, version, string(record.reason), record.why.why, record.why.fix, record.at)
		cancel()
		lostReply = errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
		if err != nil {
			_ = conn.Close(context.Background())
			conn = nil
		}
		return err, lostReply
	}
	recovered := func() {
		service.log().Info(traceRecoveredLine,
			"dropped", service.failOutageDropped.Swap(0),
			"unconfirmed", service.failUnconfirmed.Swap(0))
	}
	down, waiting := false, false
	for {
		if waiting {
			retry := service.FailureRetry
			var timer *time.Timer
			if retry == nil {
				timer = time.NewTimer(failureBackoff)
				retry = timer.C
			}
			<-retry
			if timer != nil {
				timer.Stop()
			}
			waiting = false
			if down {
				// The queue may have drained; probing is how recovery is
				// still reported when no record is left to write.
				if err := connect(); err != nil {
					waiting = true
					continue
				}
				recovered()
				down = false
			}
		}
		select {
		case record, ok := <-service.failCh:
			if !ok {
				return
			}
			err, lostReply := write(record)
			if err == nil {
				if down {
					recovered()
					down = false
				}
				continue
			}
			if !down {
				down = true
				service.log().Warn(traceAwayLine)
			}
			if lostReply {
				service.failUnconfirmed.Add(1)
			} else {
				service.dropped()
			}
			waiting = true
		}
	}
}

// Trace finds the failures of the titles named title nearest to at, up to
// five distinct failures, among those still retained: Keep after the failure,
// as playback records are kept. retainedFrom is that window's start on the
// database's clock. A moment before it finds nothing: the failure is
// unavailable, never guessed at from the nearest retained record however far
// away that is. Titles are matched as the catalogue matches them — folded,
// without accents, capitals or punctuation — all titles of that name
// together. Titles are the collection's, read here only to name the film the
// recorded failure was of.
func Trace(ctx context.Context, pool *pgxpool.Pool, title string, at time.Time) (found []Failure, retainedFrom time.Time, err error) {
	var now time.Time
	if err := pool.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return nil, time.Time{}, err
	}
	retainedFrom = now.Add(-Keep)
	if at.Before(retainedFrom) {
		return nil, retainedFrom, nil
	}
	ids, err := titlesNamed(ctx, pool, title)
	if err != nil || len(ids) == 0 {
		return nil, retainedFrom, err
	}
	rows, err := pool.Query(ctx, `SELECT name, year, version_id, kind, first_at, last_at, at, count, reason, cause, fix FROM (
		SELECT i.name, i.year, COALESCE(f.version_id::text, '') AS version_id, f.kind,
			min(f.at) AS first_at, max(f.at) AS last_at,
			(array_agg(f.at ORDER BY abs(extract(epoch FROM (f.at - $3)))))[1] AS at,
			count(*) AS count, f.reason, f.cause, f.fix,
			min(abs(extract(epoch FROM (f.at - $3)))) AS nearest
		FROM playback_failures f JOIN items i ON i.id = f.title_id
		WHERE f.title_id = ANY($1::uuid[]) AND f.at >= $2
		GROUP BY i.name, i.year, f.version_id, f.kind, f.reason, f.cause, f.fix
	) grouped
	ORDER BY nearest, last_at DESC
	LIMIT 5`, ids, retainedFrom, at)
	if err != nil {
		return nil, retainedFrom, err
	}
	found, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Failure])
	return found, retainedFrom, err
}

// titlesNamed are the ids of the titles the catalogue matches by the folded
// title: a film, show or season by its name key, an episode by its own name
// folded the same way (its key names its show, not it).
func titlesNamed(ctx context.Context, pool *pgxpool.Pool, title string) ([]string, error) {
	folded := collection.Fold(title)
	// The catalogue's name key is kind|folded name|year|label.
	rows, err := pool.Query(ctx, `SELECT id::text FROM items
		WHERE kind <> 'episode' AND split_part(name_key, '|', 2) = $1`, folded)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	rows, err = pool.Query(ctx, `SELECT id::text, name FROM items WHERE kind = 'episode'`)
	if err != nil {
		return nil, err
	}
	episodes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		ID, Name string
	}])
	if err != nil {
		return nil, err
	}
	for _, episode := range episodes {
		if collection.Fold(episode.Name) == folded {
			ids = append(ids, episode.ID)
		}
	}
	return ids, nil
}

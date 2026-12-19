package playback

import (
	"context"
	"fmt"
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
// before it tries the next record: an outage says so in a few lines, not one
// per record.
const failureBackoff = 5 * time.Second

// failurePeriodicAfter is how many backoff waits pass before the one periodic
// line sent while recording stays unavailable.
const failurePeriodicAfter = 3

const (
	traceUnavailableLine = "trace recording is unavailable; records may not be saved"
	traceStillPrefix     = "trace recording is still unavailable;"
	traceRecoveredPrefix = "trace recording recovered;"
)

// failureRecord is a failure handed to the writer, with the event's own
// moment: captured here, so a delayed write still carries the time the thing
// happened, and two replicas' events keep their order.
type failureRecord struct {
	kind, titleID, versionID string
	reason                   Refusal
	why                      cause
	inputs                   *admissionInputs // nil but for a machines-too-slow refusal.
	at                       time.Time
}

// Failure is one refused Play or failed end, as the operator's trace command
// shows it: the film and version, the viewer's reason, the cause and the
// change that fixes it, and the moment. Repeated identical failures (same
// title, version, kind, reason and cause) are one Failure with their count
// and first and last moments, so repeats cannot crowd out the nearest five.
// At is the occurrence nearest the moment asked for, the later of two as near,
// and Inputs are its own. A Failure names no viewer, device or link.
//
// Inputs is what was counted at that occurrence of a machines-too-slow refusal,
// as JSON (see admissionInputs): "" of any other failure, and of one recorded
// before they were kept. Its figures differ between repeats, so they are no
// part of what makes failures one.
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
	Inputs    string
}

// recordFailure hands one traceable record of a refused Play or a failed
// end to the failure writer, beside the operator's log line for it and from
// the same facts. It never blocks and never fails the answer the viewer was
// given: with the writer's queue full the record is dropped and counted, and
// a database that does not answer loses it in the writer, which says so in
// fixed words. Only a server-resolved version id is kept; anything else is
// stored as none.
func (service *Service) recordFailure(kind, titleID, versionID string, reason Refusal, why cause, inputs *admissionInputs) {
	if service.Pool == nil || !idShape.MatchString(titleID) {
		return
	}
	record := failureRecord{kind: kind, titleID: titleID, reason: reason, why: why, inputs: inputs, at: time.Now()}
	if idShape.MatchString(versionID) {
		record.versionID = versionID
	}
	service.startFailureWriter()
	service.enqueueFailure(record)
}

// enqueueFailure queues record for the writer without waiting, counting it as
// possibly unsaved when the queue is full. False when not queued.
func (service *Service) enqueueFailure(record failureRecord) bool {
	select {
	case service.failCh <- record:
		return true
	default:
		service.failUnsaved.Add(1)
		traceRecords.WithLabelValues("dropped").Inc()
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
// failed write it backs off before the next record. It says once when recording
// goes unavailable, sends at most one periodic line while it stays that way,
// and says it recovered only when an insert actually succeeds. Every summary
// counts records that may not have been saved since the last summary, whatever
// the reason: a full queue, a failed insert or a commit whose outcome is unknown.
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
	write := func(record failureRecord) error {
		if conn == nil {
			if err := connect(); err != nil {
				return err
			}
		}
		var version any
		if record.versionID != "" {
			version = record.versionID
		}
		ctx, cancel := context.WithTimeout(context.Background(), writeWait)
		_, err := conn.Exec(ctx, `INSERT INTO playback_failures (kind, title_id, version_id, reason, cause, fix, inputs, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, record.kind, record.titleID, version, string(record.reason), record.why.why, record.why.fix, record.inputs, record.at)
		cancel()
		if err != nil {
			_ = conn.Close(context.Background())
			conn = nil
		}
		return err
	}
	since := time.Now()
	summary := func(recovered bool) {
		state := "is still unavailable"
		if recovered {
			state = "recovered"
		}
		message := fmt.Sprintf("trace recording %s; %d trace records may not have been saved since %s",
			state, service.failUnsaved.Swap(0), since.UTC().Format(time.RFC3339Nano))
		if recovered {
			service.log().Info(message)
		} else {
			service.log().Warn(message)
		}
		since = time.Now()
	}
	down, waiting, waits, periodic := false, false, 0, false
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
				waits++
				if waits == failurePeriodicAfter && !periodic {
					periodic = true
					summary(false)
				}
			}
		}
		select {
		case record, ok := <-service.failCh:
			if !ok {
				return
			}
			if err := write(record); err == nil {
				traceRecords.WithLabelValues("saved").Inc()
				if down {
					traceRecoveries.Inc()
					summary(true)
					down, waits, periodic = false, 0, false
				}
				continue
			}
			traceRecords.WithLabelValues("failed").Inc()
			if !down {
				down, since = true, time.Now()
				service.log().Warn(traceUnavailableLine)
			}
			service.failUnsaved.Add(1)
			waiting = true
		}
	}
}

// Trace finds the failures of the titles named title nearest to at, up to
// five distinct failures, among those still retained: Keep after the failure,
// as playback records are kept. retainedFrom is that window's start on the
// database's clock. A moment before it has no record of its own: the failures
// kept after the window's start are listed, not guessed at as the failure at
// the moment asked for. Titles are matched as the catalogue matches them — folded,
// without accents, capitals or punctuation — all titles of that name
// together. Titles are the collection's, read here only to name the film the
// recorded failure was of.
func Trace(ctx context.Context, pool *pgxpool.Pool, title string, at time.Time) (found []Failure, retainedFrom time.Time, err error) {
	var now time.Time
	if err := pool.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return nil, time.Time{}, err
	}
	retainedFrom = now.Add(-Keep)
	// A moment before retention has no record of its own, but the failures
	// kept after it are still the film's: list those, so the operator can see
	// what is available instead of only being told the asked moment is gone.
	if at.Before(retainedFrom) {
		at = retainedFrom
	}
	ids, err := titlesNamed(ctx, pool, title)
	if err != nil || len(ids) == 0 {
		return nil, retainedFrom, err
	}
	rows, err := pool.Query(ctx, `SELECT name, year, version_id, kind, first_at, last_at, at, count, reason, cause, fix, COALESCE(inputs, '') FROM (
		SELECT i.name, i.year, COALESCE(f.version_id::text, '') AS version_id, f.kind,
			min(f.at) AS first_at, max(f.at) AS last_at,
			(array_agg(f.at ORDER BY abs(extract(epoch FROM (f.at - $3))), f.at DESC, f.id DESC))[1] AS at,
			count(*) AS count, f.reason, f.cause, f.fix,
			(array_agg(f.inputs::text ORDER BY abs(extract(epoch FROM (f.at - $3))), f.at DESC, f.id DESC))[1] AS inputs,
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

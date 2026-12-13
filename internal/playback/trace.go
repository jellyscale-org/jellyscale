package playback

import (
	"context"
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
// before it tries again: an outage loses one record per wait, and says so in
// two lines rather than one per record.
const failureBackoff = 5 * time.Second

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
// over, each with its event's moment, on a connection of its own — never one
// of the request pool's, so a stalled write holds nothing a request needs. A
// write the database does not answer within failWriteWait is lost, the
// connection is remade, and the queue moves on after a backoff. An outage
// says so once when it starts and once when it recovers, with the count of
// records lost meanwhile; it never logs one line per record.
func (service *Service) drainFailures() {
	var conn *pgx.Conn
	defer func() {
		if conn != nil {
			_ = conn.Close(context.Background())
		}
	}()
	write := func(record failureRecord) error {
		if conn == nil {
			ctx, cancel := context.WithTimeout(context.Background(), failWriteWait)
			var err error
			conn, err = pgx.ConnectConfig(ctx, service.Pool.Config().ConnConfig.Copy())
			cancel()
			if err != nil {
				return err
			}
		}
		var version any
		if record.versionID != "" {
			version = record.versionID
		}
		ctx, cancel := context.WithTimeout(context.Background(), failWriteWait)
		_, err := conn.Exec(ctx, `INSERT INTO playback_failures (kind, title_id, version_id, reason, cause, fix, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, record.kind, record.titleID, version, string(record.reason), record.why.why, record.why.fix, record.at)
		cancel()
		if err != nil {
			_ = conn.Close(context.Background())
			conn = nil
		}
		return err
	}
	wait := func() {
		if service.FailureRetry != nil {
			<-service.FailureRetry
			return
		}
		timer := time.NewTimer(failureBackoff)
		defer timer.Stop()
		<-timer.C
	}
	down, droppedAtStart := false, uint64(0)
	for record := range service.failCh {
		if err := write(record); err == nil {
			if down {
				service.log().Info("playback failure tracing recovered after the database came back",
					"dropped", service.failDropped.Load()-droppedAtStart)
				down = false
			}
			continue
		}
		if !down {
			down, droppedAtStart = true, service.failDropped.Load()
			service.log().Warn("playback failure records cannot be written while the database is away; tracing is unavailable")
		}
		service.failDropped.Add(1)
		wait()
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

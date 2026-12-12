package playback

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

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

// recordFailure keeps one traceable record of a refused Play or a failed
// end, beside the operator's log line for it and from the same facts. It is
// best effort: a database that does not answer within the moment is skipped
// silently, so recording never fails, slows beyond that moment, or changes
// the answer the viewer was given. The failure is then simply not traceable.
func (service *Service) recordFailure(kind, titleID, versionID string, reason Refusal, why cause) {
	if service.Pool == nil || !idShape.MatchString(titleID) {
		return
	}
	var version any
	if idShape.MatchString(versionID) {
		version = versionID
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = service.Pool.Exec(ctx, `INSERT INTO playback_failures (kind, title_id, version_id, reason, cause, fix)
		VALUES ($1, $2, $3, $4, $5, $6)`, kind, titleID, version, string(reason), why.why, why.fix)
}

// Trace finds the failures of the films named title (case-insensitive, all
// titles of that name together) nearest to at, up to five, among those still
// retained: Keep after the failure, as playback records are kept. retainedFrom
// is that window's start on the database's clock; a failure before it is
// unavailable, never guessed at. Titles are the collection's, read here only
// to name the film the recorded failure was of.
func Trace(ctx context.Context, pool *pgxpool.Pool, title string, at time.Time) (found []Failure, retainedFrom time.Time, err error) {
	var now time.Time
	if err := pool.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return nil, time.Time{}, err
	}
	retainedFrom = now.Add(-Keep)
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

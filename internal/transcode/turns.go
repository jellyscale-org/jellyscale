package transcode

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// Where a location has a read limit, a copy made ahead and the backlog of
// subtitle passes read it in turn, one rendition or one film each. Whose turn it
// is comes from the rows both leave behind, so it holds across workers and
// restarts. Playback, scans and every sooner pass stay ahead of both.

// turnWait is how long queueing a copy waits for a claim of the turn being made.
const turnWait = time.Second

// wholeFilmPassSQL is true of a subtitle job that reads its film from end to end.
const wholeFilmPassSQL = `(kind IN ('images', 'sup') OR key LIKE '%/text' OR key LIKE '%/images')`

// viewerBusySQL is true while a viewer waits for subtitles or a conversion, when
// no speculative pass is claimed.
const viewerBusySQL = `(EXISTS (SELECT 1 FROM subtitle_jobs
		WHERE priority = 0 AND kind <> 'chapters' AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now())))
	OR EXISTS (SELECT 1 FROM transcode_jobs
		WHERE NOT prepare AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now()))))`

// viewerPassSQL is SQL true while a viewer waits for a pass over a whole film of
// the location the expression names.
func viewerPassSQL(location string) string {
	return `EXISTS (SELECT 1 FROM subtitle_jobs WHERE priority = 0 AND location = ` + location + ` AND ` + wholeFilmPassSQL + `
		AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now())))`
}

// copiesWentLastSQL is true when a copy was given location $1's turn since a
// backlog pass last ended there. A copy that finished, failed, was stopped or was
// never claimed has had its turn; a pass that was stopped has not ended.
var copiesWentLastSQL = `COALESCE((SELECT max(t.created_at) FROM transcode_jobs t
			JOIN media_sources m ON m.id = NULLIF(t.spec->>'Source', '')::uuid
			WHERE t.prepare AND m.location = $1)
		> COALESCE((SELECT max(ended_at) FROM subtitle_jobs
			WHERE location = $1 AND priority = ` + strconv.Itoa(int(SubtitlePriorityBackfill)) + ` AND state IN ('done', 'failed')
				AND ` + wholeFilmPassSQL + `), '-infinity'), false)`

// passesGoFirst says whether a copy is to leave location's free turn to
// subtitles: a viewer's, or a pass some worker could claim now that is sooner
// than the backlog, or is the backlog's and a copy has had its turn. A queued
// pass that no worker can take keeps no copy away.
func passesGoFirst(ctx context.Context, tx pgx.Tx, location string) (bool, error) {
	var first bool
	err := tx.QueryRow(ctx, `SELECT `+viewerPassSQL("$1")+` OR (
		EXISTS (SELECT 1 FROM subtitle_jobs WHERE location = $1 AND `+wholeFilmPassSQL+`
			AND (state = 'queued' OR (state = 'running' AND lease_expires_at <= now()))
			AND priority > 0 AND (priority < $2 OR `+copiesWentLastSQL+`))
		AND NOT `+viewerBusySQL+`
		AND EXISTS (SELECT 1 FROM transcode_nodes n
			WHERE n.roles ~ '(^|,)worker(,|$)' AND NOT n.draining AND n.seen_at > now() - make_interval(secs => $3)
				AND NOT EXISTS (SELECT 1 FROM subtitle_jobs s
					WHERE s.worker = n.id AND s.priority > 0 AND s.state = 'running' AND s.lease_expires_at > now())))`,
		location, SubtitlePriorityBackfill, liveTiming("counted").Seconds()).Scan(&first)
	return first, err
}

// copiesTakeTurns says whether this worker makes copies of location's films that
// take its read turn.
func (w *Worker) copiesTakeTurns(location string) bool {
	return w.ReadLimits[location] > 0 && slices.Contains(prepareLocations(w.Prepare, w.PrepareHDR), location)
}

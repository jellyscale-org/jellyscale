package collection

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

const (
	// removedAfterDays is how long a title is hidden before what the server made
	// from it may be cleared. The title and its history are never deleted.
	removedAfterDays = 30
	reportsKept      = 10
)

var errDisagreement = errors.New("running workers declare different films locations")

// counts are what a finished scan reports.
type counts struct {
	Films, Episodes, Hidden, Held, Moved, Extras, Unsure, Unread int
}

func (known *catalogue) counts(decided losses) counts {
	totals := counts{Hidden: decided.hidden, Extras: known.found.extras, Unsure: known.unsure, Unread: len(known.found.unreadFiles)}
	for _, held := range known.heldCount() {
		totals.Held += held
	}
	for _, candidate := range known.rows {
		loaded := candidate.foundAt
		if loaded.location != "" && (loaded.location != candidate.Location || loaded.key != candidate.Key) {
			totals.Moved++
		}
	}
	for _, owner := range known.live(kindFilm, kindEpisode) {
		switch {
		case owner.Hidden:
		case owner.Kind == kindFilm:
			totals.Films++
		default:
			totals.Episodes++
		}
	}
	return totals
}

// settle decides, once the files are written, what is held or hidden and what
// each title shows. It returns the counts and the report's other lines.
func (known *catalogue) settle(decided losses) (counts, []string) {
	missing := known.decideMissing(&decided)
	known.settleHidden()
	known.linkCuts()
	lines := append([]string{}, known.found.unanswered...)
	lines = append(lines, known.found.notes...)
	lines = append(lines, missing...)
	lines = append(lines, known.waitingLines()...)
	lines = append(lines, known.duplicates()...)
	lines = append(lines, known.lookAlikeFilms()...)
	lines = append(lines, known.conflictingIdentifiers()...)
	lines = append(lines, known.notJoined()...)
	lines = append(lines, known.choosePictures()...)
	if again := known.listedAgain(); again > 0 {
		lines = append(lines, fmt.Sprintf("%d hidden titles are listed again.", again))
	}
	return known.counts(decided), lines
}

// finish holds and hides in one transaction, and only while the lease is held and
// the running workers still agree on the locations.
func (scanner *Scanner) finish(ctx context.Context, held lease, known *catalogue, totals counts, batchNotes, lines []string, wrote bool) error {
	err := held.transaction(ctx, func(tx pgx.Tx) error {
		disagree, err := scanner.Disagree(ctx, tx)
		if err != nil {
			return err
		}
		if disagree {
			return errDisagreement
		}
		pending := known.changes()
		wrote = wrote || len(pending.titles) > 0 || len(pending.rows) > 0
		if err := pending.write(ctx, tx, held.scan); err != nil {
			return err
		}
		if err := known.savePending(ctx, tx); err != nil {
			return err
		}
		// After the titles they are recorded against.
		if err := known.writeNFOs(ctx, tx); err != nil {
			return err
		}
		// Which episodes are listed was decided above, for any show.
		var shows []string
		for _, show := range known.live(kindShow) {
			shows = append(shows, show.ID)
		}
		if err := orderShows(ctx, tx, shows); err != nil {
			return err
		}
		// What this finished scan leaves is what the next decides from. Promote
		// targeted additions in answered locations into the finished baseline
		// alongside rows changed by this scan.
		var answered []string
		for location, ok := range known.found.answered {
			if ok {
				answered = append(answered, location)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE media_sources SET finished_state = state, finished_location = location
			WHERE (changed_scan > (SELECT COALESCE(max(id), 0) FROM scans WHERE state = 'finished')
					OR (finished_state = $1 AND location = ANY($2::text[])))
				AND (finished_state, finished_location) IS DISTINCT FROM (state, location)`,
			stateTargeted, answered); err != nil {
			return err
		}
		if known.requested && len(answered) > 0 {
			if _, err := tx.Exec(ctx, `UPDATE media_sources SET lost_since_request = false, lost_location = NULL
				WHERE lost_since_request AND lost_location = ANY($1::text[])`, answered); err != nil {
				return err
			}
		}
		notice, err := removedNotice(ctx, tx)
		if err != nil {
			return err
		}
		allLines := append(lines, notice...)
		if err := writeNotes(ctx, tx, held.scan, allLines); err != nil {
			return err
		}
		emitted := make([]string, 0, len(batchNotes)+len(pending.notes)+len(allLines))
		emitted = append(emitted, batchNotes...)
		for _, n := range pending.notes {
			emitted = append(emitted, n.line)
		}
		emitted = append(emitted, allLines...)
		changed, err := scanChanged(ctx, tx, known, totals, emitted, wrote)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE scans SET state = 'finished', ended_at = now(), counts = $2, changed = $3 WHERE id = $1", held.scan, totals, changed); err != nil {
			return err
		}
		if err := clearHandledHints(ctx, tx, held.scan, known.found); err != nil {
			return err
		}
		if err := recordLocationReconciledTx(ctx, tx, held.scan, answered); err != nil {
			return err
		}
		// Keep the last reportsKept finished/stopped scans overall, the last
		// reportsKept changed ones (so quiet scheduled scans never prune prior
		// meaningful reports), and scan rows referenced by held or awaited files
		// (and hidden rows of those same titles) so later confirmed replacements
		// know when the loss began.
		_, err = tx.Exec(ctx, `DELETE FROM scans s WHERE s.state IN ('finished', 'stopped')
			AND s.id NOT IN (SELECT id FROM scans WHERE state IN ('finished', 'stopped') ORDER BY id DESC LIMIT $1)
			AND s.id NOT IN (SELECT id FROM scans WHERE state IN ('finished', 'stopped') AND changed ORDER BY id DESC LIMIT $1)
			AND NOT EXISTS (
				SELECT 1 FROM media_sources m
				WHERE m.changed_scan = s.id
					AND (m.state = 'held' OR m.awaited OR (
						m.state = 'hidden' AND EXISTS (
							SELECT 1 FROM media_sources h
							WHERE h.item_id = m.item_id AND (h.state = 'held' OR h.awaited)
						)
					))
			)`, reportsKept)
		return err
	})
	if err == nil && wrote {
		Notify(ctx, scanner.Pool, ReadNotify)
	}
	return err
}

func removedNotice(ctx context.Context, tx pgx.Tx) ([]string, error) {
	var removed int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM items WHERE kind IN ('film', 'episode') AND merged_into IS NULL
		AND hidden_since <= now() - make_interval(days => $1)`, removedAfterDays).Scan(&removed)
	if err != nil || removed == 0 {
		return nil, err
	}
	return []string{fmt.Sprintf("%d titles have been hidden for %d days; what the server made from them may be cleared. Their history is kept.", removed, removedAfterDays)}, nil
}

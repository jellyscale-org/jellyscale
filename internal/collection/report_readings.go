package collection

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5"
)

// printReadings prints what is true now of the reading of the films.
func printReadings(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	for _, section := range []func(context.Context, pgx.Tx, io.Writer) error{
		printReadingTotals, printUnchecked, printReplaced, printReadingLimits, printBesideLimits, printDiscs,
		printReadingFailures, printBesideFailures, printVersionsApart, printUnfingerprinted, printIDNotices,
		printNFOProblems, printNFONotices,
	} {
		if err := section(ctx, tx, out); err != nil {
			return err
		}
	}
	return nil
}

func printReadingTotals(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	var read, failed, unsupported, waiting int
	// A copy with no checked reading is waiting if it never had one; one that
	// had is counted as waiting to be checked.
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE c.reading_state = 'read'),
			count(*) FILTER (WHERE c.reading_state = 'failed' OR m.reason IS NOT NULL),
			count(*) FILTER (WHERE c.reading_state = 'unsupported'),
			count(*) FILTER (WHERE m.reason IS NULL AND (m.reading_id IS NULL OR c.reading_state = 'waiting'))
		FROM media_sources m LEFT JOIN checked_sources c ON c.id = m.id WHERE m.state = 'present'`).
		Scan(&read, &failed, &unsupported, &waiting)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Reading: %d files read, %d could not be read, %d of a kind that can't be read yet.\n", read, failed, unsupported)
	if err != nil || waiting == 0 {
		return err
	}
	_, err = fmt.Fprintf(out, "%d files are waiting to be read.\n", waiting)
	return err
}

func printUnchecked(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	var unchecked int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM media_sources m
		WHERE m.state = 'present' AND m.reading_id IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM checked_sources c WHERE c.id = m.id)`).Scan(&unchecked)
	if err != nil || unchecked == 0 {
		return err
	}
	_, err = fmt.Fprintf(out, "%d copies are waiting to be checked. Nothing read earlier is used for them until then.\n", unchecked)
	return err
}

// printVersionsApart names the files of one content that read as two versions.
func printVersionsApart(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT first.store_key, first.location, second.store_key, second.location
		FROM checked_sources first
		JOIN readings of_first ON of_first.id = first.reading_id AND of_first.content_identity <> ''
		JOIN checked_sources second ON second.content_identity = first.content_identity
			AND (second.location, second.store_key) > (first.location, first.store_key)
		JOIN readings of_second ON of_second.id = second.reading_id AND of_second.content_identity <> ''
			AND of_second.id <> of_first.id
		WHERE first.state = 'present' AND second.state = 'present'
		ORDER BY first.location, first.store_key, second.location, second.store_key`)
	if err != nil {
		return err
	}
	var key, location, otherKey, otherLocation string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &otherKey, &otherLocation}, func() error {
		_, err := fmt.Fprintf(out, "%s in location %s and %s in location %s have the same content but different descriptions: they are separate versions of one title.\n",
			key, location, otherKey, otherLocation)
		return err
	})
	return err
}

// printUnfingerprinted names the files that are read in full for each version.
func printUnfingerprinted(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT c.store_key, c.location, COALESCE(r.unfingerprinted_limit, '')
		FROM checked_sources c JOIN readings r ON r.id = c.reading_id
		WHERE c.state = 'present' AND r.content_identity = '' AND r.state <> 'unsupported'
		ORDER BY c.location, c.store_key`)
	if err != nil {
		return err
	}
	var key, location, limit string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &limit}, func() error {
		why := ""
		if limit != "" {
			why = " Its description passes jellyscale's limit on " + limit + "; this does not mean the file is damaged."
		}
		_, err := fmt.Fprintf(out, "%s in location %s can't be checked cheaply: it is read again in full whenever its version changes.%s\n",
			key, location, why)
		return err
	})
	return err
}

// printReadingLimits names each film that was read, but not all of it kept.
func printReadingLimits(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT m.store_key, m.location, hit,
			COALESCE(CASE hit WHEN 'keyframes' THEN r.keyframe_limit WHEN 'image cue points' THEN r.cue_limit END, hit)
		FROM checked_sources m JOIN readings r ON r.id = m.reading_id, unnest(r.limits_hit) AS hit
		WHERE m.state = 'present' AND r.state = 'read' ORDER BY m.location, m.store_key, hit`)
	if err != nil {
		return err
	}
	var key, location, hit, passed string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &hit, &passed}, func() error {
		_, err := fmt.Fprintln(out, limitLine(key, location, hit, passed))
		return err
	})
	return err
}

// limitLine says what of a read file was left out or cut: hit names that, and
// passed the limit it passed, which for an index may be what a reading takes.
func limitLine(key, location, hit, passed string) string {
	const index = "Read %s in location %s, but its %s jellyscale's limit on %s; this does not mean the file is damaged. %s"
	switch hit {
	case "keyframes":
		return fmt.Sprintf(index, key, location, "keyframe index passes", passed,
			"Devices that can't play the original may get a re-encoded picture.")
	case "image cue points":
		return fmt.Sprintf(index, key, location, "subtitle positions pass", passed,
			"After a seek, an image subtitle drawn into the picture may be missing until the next one.")
	}
	return fmt.Sprintf("Read %s in location %s: %s passes jellyscale's limit, so it was cut.", key, location, hit)
}

func printDiscs(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT m.store_key, m.location FROM media_sources m
		JOIN readings r ON r.id = m.reading_id
		WHERE m.state = 'present' AND r.state = 'unsupported' ORDER BY m.location, m.store_key`)
	if err != nil {
		return err
	}
	var key, location string
	_, err = pgx.ForEachRow(rows, []any{&key, &location}, func() error {
		_, err := fmt.Fprintf(out, "%s in location %s is a disc: this kind can't be read yet. Convert it to an MKV file without re-encoding; jellyscale does not decrypt protected discs.\n", key, location)
		return err
	})
	return err
}

// printReadingFailures names each file whose last attempt came to nothing: the
// store's fault with the copy, if it had one, else the reading's.
func printReadingFailures(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT m.store_key, m.location, COALESCE(m.reason, ''), COALESCE(c.reading_reason, ''),
			COALESCE(r.failed_limit, '')
		FROM media_sources m LEFT JOIN checked_sources c ON c.id = m.id LEFT JOIN readings r ON r.id = c.reading_id
		WHERE m.state = 'present' AND (c.reading_reason IS NOT NULL OR m.reason IS NOT NULL) ORDER BY m.location, m.store_key`)
	if err != nil {
		return err
	}
	var key, location, storeFault, reason, limit string
	_, err = pgx.ForEachRow(rows, []any{&key, &location, &storeFault, &reason, &limit}, func() error {
		limit = cmp.Or(faultLimit(storeFault), limit)
		words, next := failureWords(cmp.Or(storeFault, reason), limit)
		_, err := fmt.Fprintf(out, "Could not read what %s in location %s holds: %s.\n%s\n", key, location, words, next)
		return err
	})
	return err
}

func printIDNotices(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT i.id::text, i.name, COALESCE(i.tmdb_id, ''), COALESCE(i.imdb_id, ''), e.last_failure
		FROM title_enrichment e
		JOIN items i ON i.id = e.item_id
		WHERE i.kind IN ('film', 'show') AND i.hidden_since IS NULL AND i.merged_into IS NULL
			AND (i.tmdb_id IS NOT NULL OR i.imdb_id IS NOT NULL)
			AND (e.last_failure = $1 OR e.last_failure LIKE $1 || ':%' OR e.last_failure = $2)
		ORDER BY i.kind, i.name, i.id`, failureUnknownID, failureConflictingIDs)
	if err != nil {
		return err
	}
	var id, name, tmdbID, imdbID, reason string
	_, err = pgx.ForEachRow(rows, []any{&id, &name, &tmdbID, &imdbID, &reason}, func() error {
		var line string
		if reason == failureConflictingIDs {
			ids := formatIDs([]string{tmdbID}, []string{imdbID})
			line = fmt.Sprintf("Title %s (%s): identifiers %s point to different TMDB records; keeping the current match. Fix or remove one identifier in the name.", id, name, ids)
		} else {
			ids := unknownIDsFromReason(reason, tmdbID, imdbID)
			line = fmt.Sprintf("Title %s (%s): TMDB does not know %s; the title stays playable. Check or remove the identifier in its name.", id, name, ids)
		}
		_, err := fmt.Fprintln(out, line)
		return err
	})
	return err
}

func printNFOProblems(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT n.location, n.key, n.problem,
			n.tmdb_id <> '' OR n.imdb_id <> '' OR n.conflicting
		FROM title_nfos n JOIN items i ON i.id = n.item_id
		WHERE n.problem <> '' AND i.hidden_since IS NULL AND i.merged_into IS NULL
		ORDER BY n.location, n.key`)
	if err != nil {
		return err
	}
	var location, key, problem string
	var kept bool
	_, err = pgx.ForEachRow(rows, []any{&location, &key, &problem, &kept}, func() error {
		line := "NFO %s in location %s is not used: %s.\n"
		if kept {
			line = "NFO %s in location %s is broken: %s. The identifiers it gave before still count.\n"
		}
		_, err := fmt.Fprintf(out, line, key, location, problem)
		return err
	})
	return err
}

// printNFONotices says why a title's NFO identifiers are not the ones used. A
// title an administrator matched has none to say: NFOs don't count for it.
func printNFONotices(ctx context.Context, tx pgx.Tx, out io.Writer) error {
	rows, err := tx.Query(ctx, `SELECT i.id::text, i.name, COALESCE(i.tmdb_id, ''), COALESCE(i.imdb_id, ''),
			n.tmdb_id, n.imdb_id, n.conflict, CASE WHEN e.nfo_state = n.state THEN e.nfo_reason ELSE '' END
		FROM title_nfo_ids n
		JOIN items i ON i.id = n.item_id
		LEFT JOIN title_enrichment e ON e.item_id = i.id
		WHERE i.hidden_since IS NULL AND i.merged_into IS NULL AND n.state <> '' AND NOT COALESCE(e.chosen_by_hand, false)
		ORDER BY i.kind, i.name, i.id`)
	if err != nil {
		return err
	}
	var id, name, tmdbID, imdbID, nfoTMDB, nfoIMDb, reason string
	var conflict bool
	_, err = pgx.ForEachRow(rows, []any{&id, &name, &tmdbID, &imdbID, &nfoTMDB, &nfoIMDb, &conflict, &reason}, func() error {
		ids := formatIDs([]string{nfoTMDB}, []string{nfoIMDb})
		named := tmdbID != "" || imdbID != ""
		differs := tmdbID != "" && nfoTMDB != "" && tmdbID != nfoTMDB ||
			imdbID != "" && nfoIMDb != "" && !strings.EqualFold(imdbID, nfoIMDb)
		var line string
		switch {
		case conflict:
			line = "its NFO files give different identifiers, so none of them is used. Make them agree."
		case differs || reason == nfoClash:
			line = "the identifier in its name is used, not " + ids + " from its NFO, which is another record."
		case named:
			return nil
		case reason == nfoUnknown:
			line = "TMDB does not know an identifier from its NFO (" + ids + "). Correct the NFO."
		case reason == nfoConflicting:
			line = "the identifiers in its NFO, " + ids + ", point to different TMDB records. Correct the NFO."
		default:
			return nil
		}
		_, err := fmt.Fprintf(out, "Title %s (%s): %s\n", id, name, line)
		return err
	})
	return err
}

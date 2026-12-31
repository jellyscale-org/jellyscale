package collection

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
)

// nfoIDs are what a title's NFO files say together. See the title_nfo_ids view.
type nfoIDs struct {
	tmdb, imdb string
	// conflict says they give different identifiers.
	conflict bool
	// state is "" when they give none, and otherwise changes when they do.
	state string
}

// Why an NFO's identifiers were not used, kept for the report.
const (
	nfoUnknown     = "unknown"     // TMDB does not know one.
	nfoConflicting = "conflicting" // They name different records.
	nfoClash       = "clash"       // They name another record than the name's does.
)

func readNFOIDs(ctx context.Context, db matchQuerier, titleID string) (nfoIDs, error) {
	var ids nfoIDs
	err := db.QueryRow(ctx, `SELECT tmdb_id, imdb_id, conflict, state FROM title_nfo_ids WHERE item_id = $1::uuid`, titleID).
		Scan(&ids.tmdb, &ids.imdb, &ids.conflict, &ids.state)
	if errors.Is(err, pgx.ErrNoRows) {
		return nfoIDs{}, nil
	}
	return ids, err
}

// lookFor finds a film's or show's record: by the identifiers in its name, else
// those in its NFOs, else its name. When the NFOs' can't be used, a title that
// has a record (kept) keeps it. reason is why they were not used.
func (client *tmdbClient) lookFor(ctx context.Context, isShow bool, name string, year int, tmdbID, imdbID string,
	nfo nfoIDs, kept int64) (result providerResult, reason string, err error) {
	find, byID := client.movieFor, client.movieByID
	if isShow {
		find, byID = client.showFor, client.showByID
	}
	named := tmdbID != "" || imdbID != ""
	if named || nfo.state == "" {
		result, err = find(ctx, name, year, tmdbID, imdbID)
		// Identifiers of the same kind are compared by the report. Others have
		// to be looked up to see whether they agree.
		comparable := tmdbID != "" && nfo.tmdb != "" || imdbID != "" && nfo.imdb != ""
		if err != nil || comparable || nfo.tmdb == "" && nfo.imdb == "" || result.ProviderID == nil {
			return result, "", err
		}
		// The comparison is only for the report: its failure keeps the name's record.
		other, failed := client.resolveByIDs(ctx, nfo.tmdb, nfo.imdb, byID, isShow)
		if failed != nil {
			slog.Warn("an NFO's identifier could not be compared with the one in the name",
				"tmdb", nfo.tmdb, "imdb", nfo.imdb, "error", failed)
		} else if other.ProviderID != nil && *other.ProviderID != *result.ProviderID {
			reason = nfoClash
		}
		return result, reason, nil
	}
	if !nfo.conflict {
		result, err = client.resolveByIDs(ctx, nfo.tmdb, nfo.imdb, byID, isShow)
		if err != nil || !result.Conflict && !result.NoMatch {
			return result, "", err
		}
		reason = nfoUnknown
		if result.Reason == failureConflictingIDs {
			reason = nfoConflicting
		}
	}
	if kept > 0 {
		result, err = byID(ctx, kept)
		result.Reason = ""
	} else {
		result, err = find(ctx, name, year, "", "")
	}
	return result, reason, err
}

// recordNFO records which NFO identifiers a title was last looked up with.
func (enricher *Enricher) recordNFO(ctx context.Context, itemID, state, reason string) error {
	_, err := enricher.Pool.Exec(ctx, `UPDATE title_enrichment SET nfo_state = $2, nfo_reason = $3
		WHERE item_id = $1::uuid AND (nfo_state, nfo_reason) IS DISTINCT FROM ($2, $3)`, itemID, state, reason)
	return err
}

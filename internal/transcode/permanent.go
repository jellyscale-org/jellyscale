package transcode

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
)

// A permanent copy is a 1080p rendition of a 4K file in a location that asks
// for one. Finished, it leaves the store only when the preparer releases it.

// playingShare keeps one part in ten of made.budget out of the permanent
// copies' reach. Everything a viewer is watching or being converted stays in the
// store whole, so copies that filled it would leave live output nowhere to go.
const playingShare = 10

// permanentLimit is the most of budget that permanent copies may take.
func permanentLimit(budget int64) int64 { return budget - budget/playingShare }

// releaseCopies gives up the copies whose 4K file changed, or a finished scan no
// longer finds, or whose location no longer asks for them; the sweep then removes
// them. A file that can't be reached is held or awaited, never released.
func (w *Worker) releaseCopies(ctx context.Context) error {
	tag, err := w.Pool.Exec(ctx, `UPDATE prepared_renditions p SET permanent = false, kept_at = '-infinity', evicted_at = NULL
		WHERE p.permanent AND NOT EXISTS (SELECT 1 FROM media_sources m
			WHERE replace(m.id::text, '-', '') = p.source_id AND m.location = ANY($1) AND (m.state <> 'hidden' OR m.awaited)
				AND (p.etag IS NULL OR m.object_etag = p.etag))`, w.Prepare)
	if err != nil {
		return err
	}
	if n := tag.RowsAffected(); n > 0 {
		w.Log.Info("1080p copies are no longer kept: their 4K file changed or left the library, or their location no longer asks for them", "renditions", n)
	}
	if len(w.Prepare) > 0 {
		return nil
	}
	_, err = w.Pool.Exec(ctx, "DELETE FROM sweeps WHERE name = 'copies'")
	return err
}

// markPermanent marks the rows of hashes permanent, notes the file they are made
// from, and lifts the tombstone of those of wanted, which are made unasked, so
// that one removed for age or room before it was permanent is made again. A
// changed file leaves the preparer's list until it is read again, which a broken
// one never is, so releaseCopies goes by the noted etag.
func (w *Worker) markPermanent(ctx context.Context, hashes, wanted []string) error {
	_, err := w.Pool.Exec(ctx, `UPDATE prepared_renditions SET permanent = true, kept_at = now(),
			etag = (SELECT object_etag FROM media_sources m WHERE replace(m.id::text, '-', '') = source_id),
			evicted_at = CASE WHEN spec_hash = ANY($2) THEN NULL ELSE evicted_at END
		WHERE spec_hash = ANY($1) AND (NOT permanent OR etag IS NULL OR (evicted_at IS NOT NULL AND spec_hash = ANY($2)))`, hashes, wanted)
	return err
}

// wantedCopy is one rendition that a 4K file's copy is made of.
type wantedCopy struct {
	source, hash string
	ceiling      int64
}

// reportCopies records, for the operator, how many 4K files have their copy,
// how many do not, and about what made.budget would hold them all. What is left
// to make is sized at its bitrate ceiling, scaled down by how far under theirs
// the finished copies came out.
func (w *Worker) reportCopies(ctx context.Context, wanted []wantedCopy) error {
	hashes := make([]string, len(wanted))
	for i, each := range wanted {
		hashes[i] = each.hash
	}
	rows, err := w.Pool.Query(ctx, `SELECT p.spec_hash, p.ready_at IS NOT NULL, p.made, p.segments FROM prepared_renditions p
		WHERE p.spec_hash = ANY($1) AND p.evicted_at IS NULL AND p.generation = `+currentGeneration("p.spec_hash"), hashes)
	if err != nil {
		return err
	}
	type progress struct {
		ready          bool
		made, segments int64
	}
	done := map[string]progress{}
	var hash string
	var at progress
	if _, err := pgx.ForEachRow(rows, []any{&hash, &at.ready, &at.made, &at.segments}, func() error {
		done[hash] = at
		return nil
	}); err != nil {
		return err
	}
	var held int64
	if err := w.Pool.QueryRow(ctx, `SELECT COALESCE((SELECT store_bytes FROM sweeps WHERE name = 'permanent'), 0)`).Scan(&held); err != nil {
		return err
	}
	files := map[string]bool{} // whether every rendition of the file's copy is ready
	var finished, left int64
	for _, each := range wanted {
		at := done[each.hash]
		if _, seen := files[each.source]; !seen {
			files[each.source] = true
		}
		files[each.source] = files[each.source] && at.ready
		switch {
		case at.ready:
			finished += each.ceiling
		case at.segments > 0:
			left += each.ceiling * max(at.segments-at.made, 0) / at.segments
		default:
			left += each.ceiling
		}
	}
	var ready, remaining int
	for _, whole := range files {
		if whole {
			ready++
		} else {
			remaining++
		}
	}
	if finished > 0 && held > 0 && held < finished {
		left = int64(float64(left) * float64(held) / float64(finished))
	}
	need := held + left
	w.copiesNeed = need + need/(playingShare-1)
	_, err = w.Pool.Exec(ctx, `INSERT INTO sweeps (name, ready, remaining, needed_bytes) VALUES ('copies', $1, $2, $3)
		ON CONFLICT (name) DO UPDATE SET ready = $1, remaining = $2, needed_bytes = $3`, ready, remaining, w.copiesNeed)
	return err
}

// recordPermanentBytes records what the permanent copies hold of the store,
// which is all the preparer counts against them.
func (w *Worker) recordPermanentBytes(ctx context.Context, specs map[string]*specUse) error {
	rows, err := w.Pool.Query(ctx, "SELECT spec_hash FROM prepared_renditions WHERE permanent")
	if err != nil {
		return err
	}
	hashes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var held int64
	for hash, spec := range specs {
		if slices.Contains(hashes, hash) {
			held += spec.size
		}
	}
	_, err = w.Pool.Exec(ctx, `INSERT INTO sweeps (name, store_bytes) VALUES ('permanent', $1)
		ON CONFLICT (name) DO UPDATE SET store_bytes = $1`, held)
	return err
}

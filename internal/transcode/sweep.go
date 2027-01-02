package transcode

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/db"
	"jellyscale/internal/store"
)

// watchedWindow is how long after its last request an unstopped viewer still
// counts as watching: a film paused for up to this long is still served
// (invariant 37), so the budget leaves its segments alone.
const watchedWindow = 10 * time.Minute

// assetSweepEvery is how many sweep periods lie between two sweeps of the asset
// stores: they list a whole store and read every fonts manifest, and the
// objects they remove are those of files that changed or went, which is not
// urgent.
const assetSweepEvery = 10

// sweepLoop removes work nobody needs, once a sweep period (a minute). Every
// worker runs it, but the stores are listed by one worker a period: the others
// find the turn taken in Postgres (claimSweep) and only do the cheap part.
func (w *Worker) sweepLoop(ctx context.Context) {
	every := orDefault(w.SweepEvery, time.Minute)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		segments := w.claimSweep(ctx, "segments", every)
		assets := w.claimSweep(ctx, "assets", assetSweepEvery*every)
		if err := w.sweep(ctx, segments, assets); err != nil && ctx.Err() == nil {
			w.Log.Error("transcode sweep failed", "error", err)
		}
		if w.claimSweep(ctx, "chapters", every) {
			if err := w.queueChapterImages(ctx); err != nil && ctx.Err() == nil {
				w.Log.Warn("queueing chapter pictures failed; the next pass tries again", "error", err)
			}
		}
		if w.Media != nil && w.Sources != nil && w.Sources.Made != "" && w.claimSweep(ctx, "pictures", every) {
			if err := w.queuePictures(ctx); err != nil && ctx.Err() == nil {
				w.Log.Error("queueing pictures failed; the next pass tries again", "error", err)
			}
		}
		if w.claimSweep(ctx, "prepare", every) {
			if err := w.prepare(ctx); err != nil && ctx.Err() == nil {
				w.Log.Error("preparing renditions failed; the next pass tries again", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// claimSweep takes the turn for a kind of sweep unless another worker took it
// within the last 90% of its period (a little under, so that a worker whose
// ticker runs a touch early is not turned away every time). One statement, so
// of workers that ask at once exactly one wins.
func (w *Worker) claimSweep(ctx context.Context, name string, every time.Duration) bool {
	var claimed bool
	err := w.Pool.QueryRow(ctx, `INSERT INTO sweeps (name) VALUES ($1)
		ON CONFLICT (name) DO UPDATE SET at = now() WHERE sweeps.at < now() - make_interval(secs => $2)
		RETURNING true`, name, every.Seconds()*0.9).Scan(&claimed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
		w.Log.Warn("taking the turn to sweep failed", "sweep", name, "error", err)
	}
	return claimed
}

// Sweep cancels jobs whose worker vanished, which viewers restart, forgets old job rows, deletes
// the segments of specs nobody has asked for in Retention and, over Budget,
// those least recently asked for, and removes the assets of file versions that
// no longer exist. Every step is idempotent and the segment sweep takes a lock,
// so workers sweeping at once is harmless.
func (w *Worker) Sweep(ctx context.Context) error { return w.sweep(ctx, true, true) }

// sweep is Sweep, with the sweeps of the stores (which list them) only when it
// is this worker's turn.
func (w *Worker) sweep(ctx context.Context, segments, assets bool) error {
	w.clearScratch()
	if err := expireQueued(ctx, w.Pool, orDefault(w.QueueTimeout, queueTimeout), orDefault(w.ReserveTimeout, reserveTimeout)); err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM transcode_nodes WHERE seen_at < now() - interval '1 hour'`,
		`UPDATE transcode_jobs SET state = 'cancelled', error = 'the worker stopped renewing its lease', ended_at = now()
			WHERE state = 'running' AND lease_expires_at <= now()`,
		// A day after a job ended; a row cancelled before cancelling said when goes by when it was made.
		`DELETE FROM transcode_jobs WHERE state IN ('done', 'failed', 'cancelled') AND COALESCE(ended_at, created_at) < now() - interval '1 day'`,
		// A finished images job that left a track out keeps its row, which is the record that
		// the film can't give it: the film is not read whole again for it. The row
		// goes with the file version it is for, the key being subtitles.ImagesKey's.
		`DELETE FROM subtitle_jobs WHERE state IN ('done', 'failed') AND ended_at < now() - interval '1 day'
			AND kind <> 'pictures' -- Its row is the record of what is kept; queuePictures drops it.
			AND NOT (kind = 'images' AND state = 'done' AND skipped <> '{}'
				AND EXISTS (SELECT 1 FROM media_sources m WHERE m.id::text = source_id
					AND key = 'subtitles/' || m.id || '/' || left(encode(sha256(convert_to(m.object_etag, 'UTF8')), 'hex'), 16) || '/images'))`,
	} {
		if _, err := w.Pool.Exec(ctx, statement); err != nil {
			return err
		}
	}
	if segments && w.Segments != nil {
		w.sweepSegments(ctx)
	}
	if assets && !w.NoAssetSweep && w.Media != nil && w.Sources != nil && w.Sources.Made != "" {
		w.sweepAssets(ctx)
	}
	return nil
}

// pieceOf is the spec and generation of a key in the transcode store (pieceKey), and false for any other key.
func pieceOf(key string) (hash string, generation int, ok bool) {
	parts := strings.Split(key, "/")
	switch len(parts) {
	case 3:
		return parts[1], 0, true
	case 4:
		generation, err := strconv.Atoi(parts[2])
		return parts[1], generation, err == nil && generation > 0
	}
	return "", 0, false
}

// storedPiece is one object of a spec in the store, and the generation it is of.
type storedPiece struct {
	store.Object
	generation int
}

// specUse is what the sweep knows of one spec in the store.
type specUse struct {
	hash    string
	objects []storedPiece
	size    int64
	idle    float64 // Seconds since a viewer last asked for it; infinite if none ever did.
	watched bool    // A viewer asked for it in watchedWindow, or a job of it is live.
	// generation is the one its requests read and its jobs write; its objects of those before are being removed.
	generation int
	// unreadable says some of the spec's folder could not be listed: what is in
	// it is not known, so nothing of the spec is removed or forgotten.
	unreadable bool
	// incomplete says the listing skipped some entry under the spec's folder
	// (unreadable, link, or bad-key), so a missing object check must skip it.
	incomplete bool
	// permanent and whole say the rendition is a permanent copy, and finished: never removed for room.
	permanent, whole bool
	// prepared says the spec is a prepared rendition's, which the budget removes first.
	prepared bool
}

// sweepSegments removes from the transcode store the specs nobody asked for in
// Retention, and then, while the store is over its Budget, the least recently
// asked for of those nobody is watching, whole. One worker at a time: a second
// finds the first's lock and leaves it the work, so that it never plans from a
// listing the first has made out of date. A listing that fails removes
// nothing, is logged, and leaves the size metric as it was.
func (w *Worker) sweepSegments(ctx context.Context) {
	lock, held, err := db.TryLock(ctx, w.Pool, "sweep:segments")
	if err != nil {
		w.logSweepFailure(ctx, "segments", err)
		return
	}
	if !held {
		return
	}
	defer lock.Release()

	var listBegan time.Time
	if err := w.Pool.QueryRow(ctx, "SELECT now()").Scan(&listBegan); err != nil {
		w.logSweepFailure(ctx, "segments", err)
		return
	}
	objects, skipped, err := w.Segments.List(ctx, "segments")
	if err != nil {
		w.logSweepFailure(ctx, "segments", fmt.Errorf("listing the transcode store: %w", err))
		return
	}
	specs := map[string]*specUse{}
	specOf := func(hash string) *specUse {
		if specs[hash] == nil {
			specs[hash] = &specUse{hash: hash, idle: math.Inf(1)}
		}
		return specs[hash]
	}
	incompleteRoot := false
	for _, entry := range skipped {
		if entry.Kind == "folder-marker" {
			continue
		}
		parts := strings.Split(entry.Key, "/")
		if len(parts) < 2 {
			if entry.Kind == "unreadable" {
				w.logSweepFailure(ctx, "segments", errors.New("the segments folder of the transcode store can't be read"))
				return
			}
			incompleteRoot = true
			continue
		}
		spec := specOf(parts[1])
		if entry.Kind == "unreadable" {
			spec.unreadable = true
		}
		spec.incomplete = true
	}
	var total int64
	for _, object := range objects {
		total += object.Size
		hash, generation, ok := pieceOf(object.Key)
		if !ok {
			continue
		}
		spec := specOf(hash)
		spec.objects = append(spec.objects, storedPiece{Object: object, generation: generation})
		spec.size += object.Size
	}
	// Chapter pictures count toward the limit too.
	pictures, _, err := w.Segments.List(ctx, "chapters")
	if err != nil {
		w.logSweepFailure(ctx, "segments", fmt.Errorf("listing the chapter pictures: %w", err))
		return
	}
	for _, picture := range pictures {
		total += picture.Size
	}
	if err := w.sweepSpecs(ctx, specs, pictures, &total, incompleteRoot, listBegan); err != nil {
		w.logSweepFailure(ctx, "segments", err)
	}
	if err := w.recordPermanentBytes(ctx, specs); err != nil {
		w.logSweepFailure(ctx, "segments", err)
	}
	// What is held now, whatever stopped the sweep: the listing less what it removed.
	if _, err := w.Pool.Exec(ctx, `INSERT INTO sweeps (name, store_bytes) VALUES ('segments', $1)
		ON CONFLICT (name) DO UPDATE SET store_bytes = $1`, total); err != nil {
		w.logSweepFailure(ctx, "segments", err)
	}
	// Room for every picture removed for room: they are made again.
	if _, err := w.Pool.Exec(ctx, "DELETE FROM sweeps WHERE name = 'removed_pictures' AND store_bytes + $1 < $2", total, w.Budget); err != nil {
		w.logSweepFailure(ctx, "segments", err)
	}
}

func (w *Worker) logSweepFailure(ctx context.Context, what string, err error) {
	if ctx.Err() == nil {
		w.Log.Error("a sweep of the "+what+" removed nothing more", "error", err)
	}
}

// sweepSpecs removes the specs unused for Retention, then enough of the least
// recently used ones to bring total to Budget, and takes what it removed off
// total.
func (w *Worker) sweepSpecs(ctx context.Context, specs map[string]*specUse, pictures []store.Object, total *int64, incompleteRoot bool, listBegan time.Time) error {
	rows, err := w.Pool.Query(ctx, `SELECT spec_hash, bool_or(watched), min(idle) FROM (
			SELECT spec_hash, NOT stopped AND last_seen_at >= now() - make_interval(secs => $1) AS watched,
				extract(epoch FROM now() - last_seen_at)::float8 AS idle FROM transcode_viewers
			UNION ALL
			SELECT spec_hash, true, 0::float8 FROM transcode_jobs WHERE state IN ('queued', 'running')) u
		GROUP BY spec_hash`, watchedWindow.Seconds())
	if err != nil {
		return err
	}
	for rows.Next() {
		var hash string
		var watched bool
		var idle *float64
		if err := rows.Scan(&hash, &watched, &idle); err != nil {
			rows.Close()
			return err
		}
		if spec := specs[hash]; spec != nil {
			spec.watched = watched
			if idle != nil {
				spec.idle = *idle
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := w.removeOldGenerations(ctx, specs, total); err != nil {
		return err
	}

	// By age: the specs of viewers none of whom has asked for Retention, which
	// may have no objects any more (their rows go too), but a prepared rendition
	// only once its own keep has passed, whether a viewer ever asked for it or not.
	// And the specs stored that nothing names: no viewer, no kept rendition and no
	// job in any state, whose row stays a day after it ended, the grace a playback
	// that left the spec has to come back.
	retention := orDefault(w.Retention, 24*time.Hour).Seconds()
	keep := orDefault(w.PreparedKeep, preparedKeep).Seconds()
	rows, err = w.Pool.Query(ctx, `SELECT spec_hash FROM transcode_viewers v GROUP BY spec_hash
		HAVING max(last_seen_at) < now() - make_interval(secs => $1)
			AND NOT EXISTS (SELECT 1 FROM prepared_renditions p WHERE p.spec_hash = v.spec_hash AND p.evicted_at IS NULL)
		UNION
		SELECT spec_hash FROM prepared_renditions WHERE evicted_at IS NULL AND kept_at < now() - make_interval(secs => $2)
			AND NOT (permanent AND ready_at IS NOT NULL)
		UNION
		SELECT h FROM unnest($3::text[]) AS stored(h)
			WHERE NOT EXISTS (SELECT 1 FROM transcode_viewers WHERE spec_hash = h)
				AND NOT EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = h)
				AND NOT EXISTS (SELECT 1 FROM prepared_renditions WHERE spec_hash = h AND evicted_at IS NULL)`,
		retention, keep, slices.Collect(maps.Keys(specs)))
	if err != nil {
		return err
	}
	expired, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, hash := range expired {
		spec := specs[hash]
		if spec == nil {
			spec = &specUse{hash: hash}
		}
		objects := len(spec.objects)
		freed, done, err := w.evict(ctx, spec, retention, keep, true)
		*total -= freed
		if err != nil {
			return err
		}
		if done {
			w.Log.Info("deleted the segments of an unused spec", "spec", hash, "segments", objects)
			delete(specs, hash)
		}
	}

	// Reconcile ready prepared renditions whose stored objects are missing from
	// this complete listing, so they stop reading as ready and the preparer
	// makes them again without manual database edits.
	if !incompleteRoot {
		if err := w.sweepLostPrepared(ctx, specs, total, listBegan); err != nil {
			return err
		}
	}

	// By budget.
	if w.Budget <= 0 || *total <= w.Budget {
		return nil
	}
	rows, err = w.Pool.Query(ctx, `SELECT spec_hash, permanent, ready_at IS NOT NULL FROM prepared_renditions WHERE evicted_at IS NULL`)
	if err != nil {
		return err
	}
	var hash string
	var permanent, ready bool
	if _, err := pgx.ForEachRow(rows, []any{&hash, &permanent, &ready}, func() error {
		if spec := specs[hash]; spec != nil {
			spec.prepared, spec.permanent, spec.whole = true, permanent, ready
		}
		return nil
	}); err != nil {
		return err
	}
	order := slices.Collect(maps.Values(specs))
	// Unfinished permanent copies go last. Otherwise versions made ahead go first (Making's rule 5), then the least
	// recently asked for.
	slices.SortFunc(order, func(a, b *specUse) int {
		switch {
		case !a.permanent && b.permanent:
			return -1
		case a.permanent && !b.permanent:
			return 1
		case a.prepared && !b.prepared:
			return -1
		case !a.prepared && b.prepared:
			return 1
		case a.idle > b.idle:
			return -1
		case a.idle < b.idle:
			return 1
		}
		return strings.Compare(a.hash, b.hash)
	})
	// Chapter pictures go after every spec but the unfinished permanent ones.
	copies := slices.IndexFunc(order, func(spec *specUse) bool { return spec.permanent })
	if copies < 0 {
		copies = len(order)
	}
	if err := w.removeIdle(ctx, order[:copies], total); err != nil {
		return err
	}
	if err := w.removeChapterPictures(ctx, pictures, total); err != nil {
		return err
	}
	if err := w.removeIdle(ctx, order[copies:], total); err != nil {
		return err
	}
	if *total > w.Budget {
		w.Log.Warn("the transcode store is over its budget and nothing left can be removed now: what is left is being watched or made, "+
			"the finished 1080p copies of 4K films, earlier generations of such a spec, removed once nobody watches it, or in a folder that could not be listed",
			"bytes", *total, "budget", w.Budget, "earlier_generations_bytes", earlierGenerations(order))
	}
	return nil
}

// removeIdle removes those of order that nobody watches, in turn, until total
// is within Budget. A finished permanent copy stays.
func (w *Worker) removeIdle(ctx context.Context, order []*specUse, total *int64) error {
	for _, spec := range order {
		if *total <= w.Budget {
			return nil
		}
		if spec.watched || spec.permanent && spec.whole {
			continue
		}
		objects, size := len(spec.objects), spec.size
		freed, done, err := w.evict(ctx, spec, watchedWindow.Seconds(), watchedWindow.Seconds(), false)
		*total -= freed
		if err != nil {
			return err
		}
		if done {
			w.Log.Info("deleted the segments of the least recently used spec, the transcode store being over its budget",
				"spec", spec.hash, "objects", objects, "bytes", size, "budget", w.Budget)
		}
	}
	return nil
}

// evict removes a spec's objects. In one short transaction, under the spec's
// lock and only if nobody has asked for the spec in window and no job of it is
// live, it moves the spec on to its next generation (spec_generations), records
// the generation left in sweep_evictions, and makes the spec's finished jobs
// cover nothing, so that no viewer is told a segment is stored that is not.
// Every request from then on reads and every job writes the next generation, so
// the old one's objects are deleted with no lock held, however long the store
// takes; a sweeper stopped partway leaves objects that the next sweep deletes
// (removeOldGenerations). For the age sweep (ageOnly) a stopped viewer's request
// counts too, and the viewers' rows go with the spec. It returns the bytes freed
// and whether the whole spec went.
func (w *Worker) evict(ctx context.Context, spec *specUse, window, keep float64, ageOnly bool) (freed int64, done bool, err error) {
	if spec.unreadable {
		return 0, false, nil
	}
	locked := func(do func(pgx.Tx) error) (bool, error) {
		ran := false
		err := pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", spec.hash); err != nil {
				return err
			}
			var unused bool
			err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM transcode_viewers WHERE spec_hash = $1
					AND last_seen_at >= now() - make_interval(secs => $2) AND (NOT stopped OR $3))
				AND NOT EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND state IN ('queued', 'running'))
				AND NOT EXISTS (SELECT 1 FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NULL
					AND (kept_at >= now() - make_interval(secs => $4) OR permanent AND ready_at IS NOT NULL))`,
				spec.hash, window, ageOnly, keep).Scan(&unused)
			if err != nil || !unused {
				return err
			}
			ran = true
			return do(tx)
		})
		return ran, err
	}
	if len(spec.objects) > 0 {
		var left int
		var evicted bool
		ok, err := locked(func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
				ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1,
					slow_workers = '{}', slow_cause = '', slow_at = NULL
				RETURNING generation - 1`, spec.hash).Scan(&left); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO sweep_evictions (spec_hash, generation) VALUES ($1, $2) ON CONFLICT DO NOTHING", spec.hash, left); err != nil {
				return err
			}
			var err error
			if evicted, err = evictPrepared(ctx, tx, spec.hash); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE transcode_jobs SET next_segment = start_segment
				WHERE spec_hash = $1 AND state NOT IN ('queued', 'running') AND next_segment > start_segment`, spec.hash)
			return err
		})
		if err != nil || !ok {
			return 0, false, err
		}
		if evicted {
			preparedOutcomes.WithLabelValues("evicted").Inc()
		}
		if freed, err = w.deleteGenerations(ctx, spec, left); err != nil {
			return freed, false, err
		}
	}
	if ageOnly {
		var evicted bool
		ok, err := locked(func(tx pgx.Tx) error {
			var err error
			if evicted, err = evictPrepared(ctx, tx, spec.hash); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "DELETE FROM transcode_viewers WHERE spec_hash = $1", spec.hash)
			return err
		})
		if err == nil && ok && evicted {
			preparedOutcomes.WithLabelValues("evicted").Inc()
		}
		return freed, ok, err
	}
	return freed, true, nil
}

// evictPrepared removes a gone file version's prepared_renditions row (kept_at = '-infinity') and tombstones an
// expired or budget-evicted rendition so the preparer does not immediately re-encode an unwatched film.
func evictPrepared(ctx context.Context, tx pgx.Tx, hash string) (bool, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM prepared_renditions WHERE spec_hash = $1 AND kept_at = '-infinity'`, hash); err != nil {
		return false, err
	}
	// An unfinished permanent copy gets no tombstone: it is still wanted.
	tag, err := tx.Exec(ctx, `UPDATE prepared_renditions SET made = 0, ready_at = NULL,
			evicted_at = CASE WHEN permanent THEN NULL ELSE now() END, kept_at = CASE WHEN permanent THEN now() ELSE kept_at END
		WHERE spec_hash = $1 AND evicted_at IS NULL AND (NOT permanent OR made > 0)`, hash)
	return tag.RowsAffected() > 0, err
}

// sweepLostPrepared resets any ready (completed before listBegan) or partial
// in_progress (made > 0, no live job) non-expired prepared rendition whose
// current-generation init or segment objects are absent or empty in specs AND
// confirmed missing by Stat, deleting any leftover objects of that generation
// so the preparer rebuilds it cleanly from segment 0.
func (w *Worker) sweepLostPrepared(ctx context.Context, specs map[string]*specUse, total *int64, listBegan time.Time) error {
	rows, err := w.Pool.Query(ctx, `SELECT p.spec_hash, p.generation, p.segments, p.made, p.ready_at IS NOT NULL
		FROM prepared_renditions p
		WHERE p.evicted_at IS NULL
			AND p.kept_at > '-infinity'
			AND p.generation = `+currentGeneration("p.spec_hash")+`
			AND ((p.ready_at IS NOT NULL AND p.ready_at < $1)
				OR (p.ready_at IS NULL AND p.made > 0))
			AND NOT EXISTS (SELECT 1 FROM transcode_jobs j WHERE j.spec_hash = p.spec_hash AND j.state IN ('queued', 'running'))`,
		listBegan)
	if err != nil {
		return err
	}
	type candidateRow struct {
		Hash       string
		Generation int
		Segments   int
		Made       int
		Ready      bool
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidateRow])
	if err != nil {
		return err
	}
	for _, row := range candidates {
		spec := specs[row.Hash]
		if spec != nil && (spec.unreadable || spec.incomplete) {
			continue
		}
		needed := row.Segments
		if !row.Ready {
			needed = min(row.Made, row.Segments)
		}
		missing := missingPreparedKey(spec, row.Hash, row.Generation, needed)
		if missing == "" {
			continue
		}
		obj, statErr := w.Segments.Stat(ctx, missing)
		if statErr == nil && obj.Size > 0 {
			continue
		}
		if statErr != nil && !errors.Is(statErr, store.ErrNotFound) {
			w.Log.Warn("confirming a missing prepared rendition object failed; leaving it untouched",
				"spec", row.Hash, "generation", row.Generation, "key", missing, "error", statErr)
			continue
		}
		hasObjects := spec != nil && spec.holds(row.Generation)
		nextGen, reset, err := resetLostPrepared(ctx, w.Pool, row.Hash, row.Generation, hasObjects, listBegan, true)
		if err != nil {
			return err
		}
		if !reset {
			continue
		}
		w.Log.Warn("a prepared rendition is missing stored segments; clearing it so it can be made again",
			"spec", row.Hash, "generation", row.Generation, "next_generation", nextGen,
			"ready", row.Ready, "made", row.Made, "segments", row.Segments, "missing_key", missing)
		if hasObjects {
			freed, err := w.deleteGenerations(ctx, spec, row.Generation)
			*total -= freed
			if err != nil {
				return err
			}
			if len(spec.objects) == 0 {
				delete(specs, row.Hash)
			}
		}
	}
	return nil
}

// missingPreparedKey returns the first required key (init.mp4 or segment 0..segments-1)
// missing or empty in generation from spec's listed objects, or "" when complete.
func missingPreparedKey(spec *specUse, hash string, generation, segments int) string {
	present := map[string]bool{}
	if spec != nil {
		for _, object := range spec.objects {
			if object.generation == generation && object.Size > 0 {
				present[object.Key] = true
			}
		}
	}
	if key := pieceKey(hash, generation, -1); !present[key] {
		return key
	}
	for n := range segments {
		if key := pieceKey(hash, generation, n); !present[key] {
			return key
		}
	}
	return ""
}

// deleteGenerations deletes the spec's objects of generation upTo and those before, which no request reads and no
// job writes any more, with no lock held; then the record that their removal began. It returns the bytes freed.
func (w *Worker) deleteGenerations(ctx context.Context, spec *specUse, upTo int) (freed int64, err error) {
	kept := spec.objects[:0]
	for i, object := range spec.objects {
		if object.generation > upTo {
			kept = append(kept, object)
			continue
		}
		if err := w.Segments.Delete(ctx, object.Key); err != nil {
			spec.objects = append(kept, spec.objects[i:]...)
			return freed, err
		}
		freed += object.Size
		spec.size -= object.Size
	}
	spec.objects = kept
	_, err = w.Pool.Exec(ctx, "DELETE FROM sweep_evictions WHERE spec_hash = $1 AND generation <= $2", spec.hash, upTo)
	return freed, err
}

// removeOldGenerations deletes what is left of the generations specs have moved past: what a sweeper stopped
// partway began to delete, and a piece a worker stored late into a generation its job no longer had. Only of a
// spec nobody is watching, for a replica of a release before generations that still runs (none starts once the
// database has them) reads generation 0 whatever the spec's.
// It takes what it freed off total, and forgets the removals that have nothing left.
func (w *Worker) removeOldGenerations(ctx context.Context, specs map[string]*specUse, total *int64) error {
	hashes := make([]string, 0, len(specs))
	for hash := range specs {
		hashes = append(hashes, hash)
	}
	rows, err := w.Pool.Query(ctx, "SELECT spec_hash, generation FROM spec_generations WHERE spec_hash = ANY($1)", hashes)
	if err != nil {
		return err
	}
	current := map[string]int{}
	for rows.Next() {
		var hash string
		var generation int
		if err := rows.Scan(&hash, &generation); err != nil {
			rows.Close()
			return err
		}
		current[hash] = generation
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for hash, generation := range current {
		spec := specs[hash]
		spec.generation = generation
		if spec.unreadable || spec.watched || !spec.holds(generation-1) {
			continue
		}
		before := len(spec.objects)
		freed, err := w.deleteGenerations(ctx, spec, generation-1)
		*total -= freed
		if err != nil {
			return err
		}
		w.Log.Info("deleted the pieces of a spec's earlier generations", "spec", hash, "objects", before-len(spec.objects))
		if len(spec.objects) == 0 {
			delete(specs, hash)
		}
	}
	rows, err = w.Pool.Query(ctx, "SELECT spec_hash, generation FROM sweep_evictions")
	if err != nil {
		return err
	}
	type eviction struct {
		Hash       string
		Generation int
	}
	evictions, err := pgx.CollectRows(rows, pgx.RowToStructByPos[eviction])
	if err != nil {
		return err
	}
	for _, each := range evictions {
		spec := specs[each.Hash]
		if spec != nil && spec.unreadable {
			continue
		}
		// A removal begun before generations left the spec where it was: it is finished as one begun now.
		if spec != nil && !spec.watched && spec.holds(each.Generation) && current[each.Hash] <= each.Generation {
			objects := len(spec.objects)
			freed, done, err := w.evict(ctx, spec, watchedWindow.Seconds(), watchedWindow.Seconds(), false)
			*total -= freed
			if err != nil {
				return err
			}
			if done {
				w.Log.Info("finished removing a spec that an earlier sweep began to remove", "spec", each.Hash, "objects", objects)
				delete(specs, each.Hash)
			}
			continue
		}
		if spec != nil && spec.holds(each.Generation) {
			continue
		}
		if _, err := w.Pool.Exec(ctx, "DELETE FROM sweep_evictions WHERE spec_hash = $1 AND generation = $2", each.Hash, each.Generation); err != nil {
			return err
		}
	}
	return nil
}

// earlierGenerations is the bytes of the specs' objects of generations before their own.
func earlierGenerations(specs []*specUse) int64 {
	var size int64
	for _, spec := range specs {
		for _, object := range spec.objects {
			if object.generation < spec.generation {
				size += object.Size
			}
		}
	}
	return size
}

// holds says whether the spec has objects of the generation or one before.
func (spec *specUse) holds(generation int) bool {
	for _, object := range spec.objects {
		if object.generation <= generation {
			return true
		}
	}
	return false
}

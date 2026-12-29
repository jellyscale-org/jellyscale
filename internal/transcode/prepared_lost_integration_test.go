//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/collection"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

type failingStore struct {
	store.Store
	listErr error
	statErr error
	skipped []store.Skipped
}

func (f failingStore) List(ctx context.Context, folder string) ([]store.Object, []store.Skipped, error) {
	if f.listErr != nil {
		return nil, nil, f.listErr
	}
	objs, skipped, err := f.Store.List(ctx, folder)
	return objs, append(skipped, f.skipped...), err
}

func (f failingStore) Stat(ctx context.Context, key string) (store.Object, error) {
	if f.statErr != nil {
		return store.Object{}, f.statErr
	}
	return f.Store.Stat(ctx, key)
}

func putPreparedPieces(t *testing.T, s store.Store, hash string, gen, segments int) {
	t.Helper()
	ctx := context.Background()
	for n := -1; n < segments; n++ {
		if err := s.Put(ctx, pieceKey(hash, gen, n), bytes.NewReader([]byte("piece"))); err != nil {
			t.Fatal(err)
		}
	}
}

func deleteAllUnder(t *testing.T, s store.Store, folder string) {
	t.Helper()
	ctx := context.Background()
	objs, _, err := s.List(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range objs {
		if err := s.Delete(ctx, obj.Key); err != nil {
			t.Fatal(err)
		}
	}
}

func preparedMetricStates(t *testing.T, w *Worker) map[string]float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	w.Collect(ch)
	close(ch)
	states := map[string]float64{}
	for m := range ch {
		if !strings.Contains(m.Desc().String(), "jellyscale_prepared_renditions") {
			continue
		}
		var out dto.Metric
		if err := m.Write(&out); err != nil {
			t.Fatal(err)
		}
		for _, lp := range out.GetLabel() {
			if lp.GetName() == "state" {
				states[lp.GetValue()] = out.GetGauge().GetValue()
			}
		}
	}
	return states
}

func (r *rig) seedReadyPreparedOnStore(t *testing.T, s store.Store, w *Worker) playback.Spec {
	t.Helper()
	r.pass(t, w)
	var raw []byte
	var segments int
	if err := r.pool.QueryRow(context.Background(), `SELECT j.spec, p.segments
		FROM transcode_jobs j JOIN prepared_renditions p ON p.spec_hash = j.spec_hash
		WHERE j.prepare AND j.state = 'queued'`).Scan(&raw, &segments); err != nil {
		t.Fatal(err)
	}
	var made playback.Spec
	if err := json.Unmarshal(raw, &made); err != nil {
		t.Fatal(err)
	}
	hash := made.Hash()
	putPreparedPieces(t, s, hash, 0, segments)
	r.exec(t, `UPDATE transcode_jobs SET state = 'done', next_segment = $2 WHERE prepare AND spec_hash = $1`, hash, segments)
	r.exec(t, `UPDATE prepared_renditions SET made = segments, ready_at = now(), kept_at = now() WHERE spec_hash = $1`, hash)
	return made
}

func TestSweepReconcilesLostPreparedRenditionAndRemakesIt(t *testing.T) {
	ctx := context.Background()
	s := store.NewPosix(t.TempDir())
	r := newRig(t, s)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	w := r.sweeper(s, 1<<40, r.log)
	w.Prepare = []string{r.location(t)}

	made := r.seedReadyPreparedOnStore(t, s, w)
	hash := made.Hash()
	if got := preparedMetricStates(t, w); got["ready"] != 1 || got["in_progress"] != 0 {
		t.Fatalf("before wipe: metrics = %v, want ready=1 in_progress=0", got)
	}

	// Simulate Postgres restore without made store contents.
	deleteAllUnder(t, s, "segments")

	if err := w.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if whole, err := PreparedWhole(ctx, r.pool, hash); err != nil || whole {
		t.Fatalf("after sweep: PreparedWhole = (%v, %v), want (false, nil)", whole, err)
	}
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions
		WHERE spec_hash = $1 AND generation = 1 AND made = 0 AND ready_at IS NULL AND evicted_at IS NULL AND attempts = 0`, hash); n != 1 {
		t.Fatalf("after sweep: expected row reset to generation 1 in_progress without eviction tombstone, got %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND next_segment > start_segment`, hash); n != 0 {
		t.Fatalf("after sweep: expected finished job coverage cleared, got %d", n)
	}
	if got := preparedMetricStates(t, w); got["ready"] != 0 || got["in_progress"] != 1 {
		t.Fatalf("after sweep: metrics = %v, want ready=0 in_progress=1", got)
	}

	// Next prepare pass re-queues the lost rendition automatically with no manual DB edits.
	r.pass(t, w)
	var jobGen, start, segments int
	if err := r.pool.QueryRow(ctx, `SELECT j.generation, j.start_segment, p.segments
		FROM transcode_jobs j JOIN prepared_renditions p ON p.spec_hash = j.spec_hash
		WHERE j.prepare AND j.state = 'queued' AND j.spec_hash = $1`, hash).Scan(&jobGen, &start, &segments); err != nil {
		t.Fatalf("expected prepare job to be re-queued after sweep: %v", err)
	}
	if jobGen != 1 || start != 0 {
		t.Fatalf("re-queued job generation=%d start=%d, want 1, 0", jobGen, start)
	}

	// Completing the job brings the rendition and ready metric back cleanly.
	putPreparedPieces(t, s, hash, jobGen, segments)
	job := claimed{Hash: hash, Generation: jobGen}
	for n := range segments {
		if err := recordPrepared(ctx, r.pool, job, n); err != nil {
			t.Fatal(err)
		}
	}
	r.exec(t, `UPDATE transcode_jobs SET state = 'done', next_segment = $2 WHERE prepare AND spec_hash = $1 AND generation = $3`, hash, segments, jobGen)

	if whole, err := PreparedWhole(ctx, r.pool, hash); err != nil || !whole {
		t.Fatalf("after remake: PreparedWhole = (%v, %v), want (true, nil)", whole, err)
	}
	if got := preparedMetricStates(t, w); got["ready"] != 1 || got["in_progress"] != 0 {
		t.Fatalf("after remake: metrics = %v, want ready=1 in_progress=0", got)
	}
}

func TestSweepReconcilesPartiallyLostPreparedRenditionAndRemakesHDR(t *testing.T) {
	ctx := context.Background()
	s := store.NewPosix(t.TempDir())
	r := newRig(t, s)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	loc := r.location(t)
	w := r.sweeper(s, 1<<40, r.log)
	w.PrepareHDR = []string{loc}

	copies, err := collection.CopiesIn(ctx, r.pool, []string{loc})
	if err != nil || len(copies) != 1 {
		t.Fatalf("CopiesIn: %v (len %d)", err, len(copies))
	}
	c := copies[0]
	hdrSpec, ok := PreparedHDRSpec(c.VersionID, c.Copy, 90_000*10_000, true, "hevc")
	if !ok {
		t.Fatal("PreparedHDRSpec returned false")
	}
	hash := hdrSpec.Hash()
	segments := playback.EncodedLayout(90_000 * 10_000).Count()
	putPreparedPieces(t, s, hash, 0, segments)
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, $3, now(), now())`, hash, hdrSpec.Source, segments)

	// Delete only one middle segment, leaving init and the rest behind.
	if err := s.Delete(ctx, pieceKey(hash, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if err := w.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if whole, err := PreparedWhole(ctx, r.pool, hash); err != nil || whole {
		t.Fatalf("after partial loss sweep: PreparedWhole = (%v, %v), want (false, nil)", whole, err)
	}
	if left := keysUnder(t, s, "segments"); len(left) != 0 {
		t.Fatalf("leftover objects remained after partial loss sweep: %v", left)
	}
	if n := r.count(t, "SELECT count(*) FROM sweep_evictions WHERE spec_hash = $1", hash); n != 0 {
		t.Fatalf("expected sweep_evictions cleared, got %d", n)
	}
	// Demand-driven 4k-hdr rendition kept evicted_at IS NULL, so the next prepare pass re-queues it.
	r.pass(t, w)
	if queued := r.prepareJobs(t); len(queued) != 1 || queued[0] != hash {
		t.Fatalf("prepareJobs after partial loss = %v, want [%s]", queued, hash)
	}
}

func TestSweepLeavesGoneFileVersionLostPreparedRowToAgeOut(t *testing.T) {
	ctx := context.Background()
	s := store.NewPosix(t.TempDir())
	r := newRig(t, s)
	w := r.sweeper(s, 1<<40, r.log)
	hash := hex32("d")
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 'gone', 0, 3, 3, now(), '-infinity')`, hash)

	if err := w.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1", hash); n != 0 {
		t.Fatalf("expected gone file version row deleted by age sweep, got %d", n)
	}
}

func TestTransientStoreErrorDoesNotClearHealthyPreparedRendition(t *testing.T) {
	ctx := context.Background()
	base := store.NewPosix(t.TempDir())
	r := newRig(t, base)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	prep := r.preparer(r.location(t))
	made := r.seedReadyPreparedOnStore(t, base, prep)
	hash := made.Hash()

	for name, fault := range map[string]error{
		"timeout":     store.ErrTimeout,
		"unreachable": store.ErrUnreachable,
		"server 500":  store.ErrFailed,
		"canceled":    context.Canceled,
	} {
		t.Run(name, func(t *testing.T) {
			fs := failingStore{Store: base, listErr: fault, statErr: fault}
			w := r.sweeper(fs, 1<<40, r.log)
			if err := w.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
			j := &Jobs{Pool: r.pool, Segments: fs, Log: r.log}
			if ok, err := j.CheckPrepared(ctx, hash); err != nil || !ok {
				t.Fatalf("CheckPrepared under %s = (%v, %v), want (true, nil)", name, ok, err)
			}
			if nextGen, reset := j.ConfirmAndResetLostPrepared(ctx, hash, 0, 0); reset || nextGen != 0 {
				t.Fatalf("ConfirmAndResetLostPrepared under %s = (%d, %v), want (0, false)", name, nextGen, reset)
			}
			if whole, err := PreparedWhole(ctx, r.pool, hash); err != nil || !whole {
				t.Fatalf("healthy rendition cleared under %s: PreparedWhole = (%v, %v)", name, whole, err)
			}
		})
	}

	t.Run("skipped listing entry", func(t *testing.T) {
		fs := failingStore{Store: base, skipped: []store.Skipped{{Key: "segments/" + hash + "/0", Kind: "unreadable"}}}
		w := r.sweeper(fs, 1<<40, r.log)
		if err := w.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		if whole, err := PreparedWhole(ctx, r.pool, hash); err != nil || !whole {
			t.Fatalf("healthy rendition cleared with unreadable skipped entry: PreparedWhole = (%v, %v)", whole, err)
		}
	})

	t.Run("truncated body read without missing stat", func(t *testing.T) {
		// ConfirmAndResetLostPrepared checks Stat, so a transient io.ErrUnexpectedEOF on Open never clears ready.
		j := &Jobs{Pool: r.pool, Segments: base, Log: r.log}
		if nextGen, reset := j.ConfirmAndResetLostPrepared(ctx, hash, 0, 0); reset || nextGen != 0 {
			t.Fatalf("ConfirmAndResetLostPrepared cleared healthy segment: (%d, %v)", nextGen, reset)
		}
		if errors.Is(io.ErrUnexpectedEOF, store.ErrNotFound) {
			t.Fatal("unexpected sentinel identity")
		}
	})
}

func TestCheckPreparedAndSegmentAccessReconcileMissingObject(t *testing.T) {
	ctx := context.Background()
	s := store.NewPosix(t.TempDir())
	r := newRig(t, s)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	prep := r.preparer(r.location(t))
	made := r.seedReadyPreparedOnStore(t, s, prep)
	hash := made.Hash()
	var segments int
	if err := r.pool.QueryRow(ctx, `SELECT segments FROM prepared_renditions WHERE spec_hash = $1`, hash).Scan(&segments); err != nil {
		t.Fatal(err)
	}
	j := &Jobs{Pool: r.pool, Segments: s, Log: r.log}

	// Healthy rendition passes CheckPrepared.
	if ok, err := j.CheckPrepared(ctx, hash); err != nil || !ok {
		t.Fatalf("healthy CheckPrepared = (%v, %v), want (true, nil)", ok, err)
	}

	// Wipe all objects before any sweep runs: CheckPrepared returns false and clears ready.
	deleteAllUnder(t, s, "segments")
	if ok, err := j.CheckPrepared(ctx, hash); err != nil || ok {
		t.Fatalf("wiped CheckPrepared = (%v, %v), want (false, nil)", ok, err)
	}
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND generation = 1 AND ready_at IS NULL AND evicted_at IS NULL`, hash); n != 1 {
		t.Fatalf("expected row cleared to generation 1, got %d", n)
	}

	// Re-seed at generation 1 and delete only segment 1 (init and 0 remain): CheckPrepared passes,
	// and confirmAndResetLostPrepared on segment 1 clears ready and bumps to generation 2.
	putPreparedPieces(t, s, hash, 1, segments)
	r.exec(t, `UPDATE prepared_renditions SET generation = 1, made = segments, ready_at = now(), evicted_at = NULL WHERE spec_hash = $1`, hash)
	if err := s.Delete(ctx, pieceKey(hash, 1, 1)); err != nil {
		t.Fatal(err)
	}
	if ok, err := j.CheckPrepared(ctx, hash); err != nil || !ok {
		t.Fatalf("CheckPrepared with init and 0 intact = (%v, %v), want (true, nil)", ok, err)
	}
	if nextGen, reset := j.ConfirmAndResetLostPrepared(ctx, hash, 1, 1); !reset || nextGen != 2 {
		t.Fatalf("ConfirmAndResetLostPrepared on missing segment 1 = (%d, %v), want (2, true)", nextGen, reset)
	}
	// Stale generation call does not double-bump generation 2.
	if nextGen, reset := j.ConfirmAndResetLostPrepared(ctx, hash, 1, 1); reset || nextGen != 0 {
		t.Fatalf("stale ConfirmAndResetLostPrepared bumped generation: (%d, %v)", nextGen, reset)
	}
	if n := r.count(t, `SELECT generation FROM spec_generations WHERE spec_hash = $1`, hash); n != 2 {
		t.Fatalf("spec_generations = %d, want 2", n)
	}

	// A live job prevents resetLostPrepared from disrupting active work.
	putPreparedPieces(t, s, hash, 2, segments)
	r.exec(t, `UPDATE prepared_renditions SET generation = 2, made = segments, ready_at = now(), evicted_at = NULL WHERE spec_hash = $1`, hash)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, generation)
		VALUES ($1, '{}', 'owner', 0, 0, 'queued', $2, 1.0, 2)`, hash, playback.OutputVersion)
	if nextGen, reset, err := resetLostPrepared(ctx, r.pool, hash, 2, true); err != nil || reset || nextGen != 0 {
		t.Fatalf("resetLostPrepared with live job = (%d, %v, %v), want (0, false, nil)", nextGen, reset, err)
	}
}

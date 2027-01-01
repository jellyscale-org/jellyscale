//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// The 1080p copy of a 4K file: what keeps it in the store, what removes it, what room it takes and what the operator
// is told. Time is moved by backdating the rows.

// madeCopy is a rig whose 4K film has its copy made and stored: a video and a sound rendition, whose hashes it
// returns, and the worker that prepares and sweeps them.
func madeCopy(t *testing.T) (r *rig, st store.Store, w *Worker, hashes []string) {
	t.Helper()
	st = store.NewPosix(t.TempDir())
	r = newRig(t, st)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	log, _ := newLogs()
	w = r.copier(t, st, log)
	for range 2 {
		r.pass(t, w)
		jobs := r.prepareJobs(t)
		if len(jobs) != 1 {
			t.Fatalf("prepare jobs %v, want one", jobs)
		}
		hashes = append(hashes, jobs[0])
		r.storeRendition(t, st, jobs[0])
	}
	return r, st, w, hashes
}

func (r *rig) copier(t *testing.T, st store.Store, log *slog.Logger) *Worker {
	t.Helper()
	w := r.sweeper(st, 1<<40, log)
	w.Prepare = []string{r.location(t)}
	return w
}

// storeRendition finishes the prepare job of hash, as its worker would.
func (r *rig) storeRendition(t *testing.T, st store.Store, hash string) {
	t.Helper()
	sizes := make([]int64, r.count(t, "SELECT segments FROM prepared_renditions WHERE spec_hash = $1", hash)+1)
	for i := range sizes {
		sizes[i] = 1000
	}
	r.seedSpec(t, st, hash, sizes, -1)
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE spec_hash = $1", hash)
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now() WHERE spec_hash = $1", hash)
}

// passAndSweep is one turn of the preparer and then of the sweep.
func (r *rig) passAndSweep(t *testing.T, w *Worker) {
	t.Helper()
	r.pass(t, w)
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) ready(t *testing.T, st store.Store, hash string) bool {
	t.Helper()
	return len(keysUnder(t, st, "segments/"+hash)) > 0 &&
		r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL AND evicted_at IS NULL", hash) == 1
}

func TestAFinished4KCopyOutlivesItsKeepAndAFileThatCannotBeReached(t *testing.T) {
	r, st, w, hashes := madeCopy(t)
	older := hex32("a") // a copy of a smaller film, made before only 4K films were made ahead
	r.seedSpec(t, st, older, []int64{1000, 1000}, -1)
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at)
		VALUES ($1, 's', 0, 1, 1, now())`, older)
	r.exec(t, "UPDATE prepared_renditions SET kept_at = now() - interval '400 days'")

	for _, state := range []string{"state = 'present'", "state = 'held'", "state = 'hidden', awaited = true"} {
		r.exec(t, "UPDATE media_sources SET "+state)
		r.passAndSweep(t, w)
		for _, hash := range hashes {
			if !r.ready(t, st, hash) {
				t.Fatalf("media_sources %s: the 4K film's copy %.8s is gone", state, hash)
			}
		}
	}
	if left := keysUnder(t, st, "segments/"+older); len(left) != 0 {
		t.Errorf("a copy made before, of a film that is not made ahead, outlived its keep: %v", left)
	}
}

func TestA4KCopyIsRemovedOnceItsFileOrItsSettingIsGone(t *testing.T) {
	for _, c := range []struct {
		name string
		gone func(*testing.T, *rig, *Worker)
	}{
		{"a finished scan no longer finds the file", func(t *testing.T, r *rig, _ *Worker) {
			r.exec(t, "UPDATE media_sources SET state = 'hidden'")
		}},
		{"the file changed", func(t *testing.T, r *rig, _ *Worker) {
			r.exec(t, "UPDATE media_sources SET object_etag = 'changed'")
		}},
		{"the location no longer asks for copies", func(_ *testing.T, _ *rig, w *Worker) { w.Prepare = nil }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, st, w, hashes := madeCopy(t)
			c.gone(t, r, w)
			r.passAndSweep(t, w)
			for _, hash := range hashes {
				if left := keysUnder(t, st, "segments/"+hash); len(left) != 0 {
					t.Errorf("rendition %.8s keeps %v", hash, left)
				}
				if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1", hash); n != 0 {
					t.Errorf("rendition %.8s keeps its row", hash)
				}
			}
		})
	}
}

// Over the budget everything else nobody watches goes, then an unfinished copy, which is made again; a finished copy
// never does.
func TestTheBudgetNeverRemovesAFinished4KCopy(t *testing.T) {
	r, st, w, hashes := madeCopy(t)
	viewed, older, partial := hex32("v"), hex32("a"), hex32("b")
	three := []int64{1000, 1000, 1000}
	r.seedSpec(t, st, viewed, three, 3*3600e9)
	r.seedSpec(t, st, older, three, -1)
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, 2, 2, now(), now())`, older)
	r.seedSpec(t, st, partial, three, -1)
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, permanent)
		VALUES ($1, 's', 0, 9, 2, true)`, partial)
	// Over the budget too, what was kept in the last minutes stays.
	r.exec(t, "UPDATE prepared_renditions SET kept_at = now() - interval '1 hour'")
	var held int64
	for _, hash := range append(slices.Clone(hashes), partial) {
		held += 1000 * int64(len(keysUnder(t, st, "segments/"+hash)))
	}

	sweep := func(budget int64) {
		t.Helper()
		w.Budget = budget
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	sweep(held)
	for _, hash := range []string{viewed, older} {
		if left := keysUnder(t, st, "segments/"+hash); len(left) != 0 {
			t.Errorf("spec %.1s was to go before any copy and keeps %v", hash, left)
		}
	}
	if left := keysUnder(t, st, "segments/"+partial); len(left) != 3 {
		t.Fatalf("the unfinished copy went while there was something else to remove: %v", left)
	}

	sweep(1)
	if left := keysUnder(t, st, "segments/"+partial); len(left) != 0 {
		t.Errorf("the unfinished copy keeps %v over the budget", left)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NULL AND made = 0", partial); n != 1 {
		t.Error("the removed unfinished copy is not still wanted")
	}
	var finished int64
	for _, hash := range hashes {
		if !r.ready(t, st, hash) {
			t.Errorf("the budget removed the finished copy %.8s", hash)
		}
		finished += 1000 * int64(len(keysUnder(t, st, "segments/"+hash)))
	}
	// The room kept for playing is measured against this, so what went is taken off it once.
	if n := r.count(t, "SELECT store_bytes FROM sweeps WHERE name = 'permanent'"); int64(n) != finished {
		t.Errorf("the permanent copies are recorded as holding %d bytes, and hold %d", n, finished)
	}
}

// A copy leaves a tenth of the budget for playing, counts only what other copies hold, and the operator is told of one
// that does not fit and of the room all would need.
func TestA4KCopyLeavesRoomForPlayingAndOneThatDoesNotFitIsReported(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	log, said := newLogs()
	w := r.copier(t, store.NewPosix(t.TempDir()), log)
	r.pass(t, w)
	var made playback.Spec
	if err := json.Unmarshal([]byte(r.stringOf(t, "SELECT spec::text FROM transcode_jobs WHERE prepare")), &made); err != nil {
		t.Fatal(err)
	}
	ceiling := preparedCeiling(made)
	r.exec(t, "DELETE FROM transcode_jobs")
	r.exec(t, "DELETE FROM prepared_renditions")

	w.Budget = ceiling + ceiling/20 // holds it, but not within nine tenths
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 && jobs[0] == made.Hash() {
		t.Fatal("a copy that takes the room kept for playing was queued")
	}
	if !strings.Contains(said.String(), "has no room for it") {
		t.Errorf("nothing said of the copy without room: %s", said.String())
	}
	if ready, remaining := gauge(t, w, "jellyscale_prepared_4k_files", "ready"), gauge(t, w, "jellyscale_prepared_4k_files", "remaining"); ready != 0 || remaining != 1 {
		t.Errorf("4K files ready %v, remaining %v; want 0 and 1", ready, remaining)
	}
	if need := gauge(t, w, "jellyscale_prepared_4k_needed_budget_bytes", ""); need <= float64(w.Budget) {
		t.Errorf("needed budget %v does not exceed the budget %d that is too small", need, w.Budget)
	}

	r.exec(t, "DELETE FROM transcode_jobs")
	r.exec(t, "DELETE FROM prepared_renditions")
	r.exec(t, "INSERT INTO sweeps (name, store_bytes) VALUES ('segments', $1) ON CONFLICT (name) DO UPDATE SET store_bytes = $1", int64(1)<<50)
	w.Budget = ceiling * 12 / 10
	r.pass(t, w)
	if jobs := r.prepareJobs(t); !slices.Contains(jobs, made.Hash()) {
		t.Errorf("a store full of what the sweep can remove kept the copy from being queued: %v", jobs)
	}
}

// A copy removed for age or room before copies were permanent is made again.
func TestATombstoned4KCopyIsMadeAgain(t *testing.T) {
	r, _, w, hashes := madeCopy(t)
	r.exec(t, "UPDATE prepared_renditions SET permanent = false, evicted_at = now(), ready_at = NULL, made = 0")
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 1 || jobs[0] != hashes[0] {
		t.Errorf("prepare jobs %v, want the copy's video %s again", jobs, hashes[0])
	}
}

// gauge is the value the worker's metrics give name, under its state label where it has one.
func gauge(t *testing.T, w *Worker, name, state string) float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(w)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		for _, metric := range family.Metric {
			if family.GetName() == name && (state == "" || metric.Label[0].GetValue() == state) {
				return metric.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("no metric %s %s", name, state)
	return 0
}

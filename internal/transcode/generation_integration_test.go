//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A viewer who asks while a removal is moving the spec on waits for the move and is given the generation it moved
// to, never the one being deleted. The interleaving is forced: the move's transaction is held open, its lock taken
// and the generation raised, until the viewer's request is seen waiting on the lock.
func TestAViewerWhoAsksDuringARemovalsMoveIsGivenTheNewGeneration(t *testing.T) {
	r := newRig(t, nil)
	j := r.jobs(t)
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, "INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 3)", r.hash); err != nil {
		t.Fatal(err)
	}
	move, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer move.Rollback(ctx) //nolint:errcheck
	// What the sweep's move does, short of its commit.
	if _, err := move.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", r.hash); err != nil {
		t.Fatal(err)
	}
	if _, err := move.Exec(ctx, "UPDATE spec_generations SET generation = generation + 1 WHERE spec_hash = $1", r.hash); err != nil {
		t.Fatal(err)
	}

	type answer struct {
		generation int
		err        error
	}
	asked := make(chan answer, 1)
	go func() {
		_, generation, err := j.WatchFirst(ctx, r.viewer("viewer"), r.hash, 0)
		asked <- answer{generation, err}
	}()
	waiting := func() bool {
		return r.count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'
			AND query LIKE '%pg_advisory_xact_lock_shared%'`) > 0
	}
	for deadline := time.Now().Add(30 * time.Second); !waiting(); time.Sleep(20 * time.Millisecond) {
		select {
		case got := <-asked:
			t.Fatalf("the viewer was answered while the move was open, with generation %d (%v): the generation being deleted", got.generation, got.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the viewer's request never waited for the move's lock, nor was answered")
		}
	}
	if err := move.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-asked
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.generation != 4 {
		t.Errorf("the viewer was given generation %d once the move committed, want 4, the one it moved to", got.generation)
	}
}

// A helper is queued in the spec's generation, not that of the job it helps, which may be of one a removal has
// since moved the spec past: its pieces would be written where the next sweep deletes them.
func TestAHelperIsQueuedInTheSpecsGenerationNotItsParents(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", costFree, playback.OutputVersion)
	r.addNode(t, "b", costFree, playback.OutputVersion)
	spec, id := r.viewedOn(t, "a")
	if _, err := r.pool.Exec(context.Background(), "INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 2)", spec.Hash()); err != nil {
		t.Fatal(err)
	}
	parent := claimed{ID: id, Hash: spec.Hash(), Spec: spec, Generation: 1}
	if _, err := (&Worker{Pool: r.pool, ID: "a", Cores: costFree}).insertHelper(context.Background(), parent, 3, 12); err != nil {
		t.Fatal(err)
	}
	if n := r.helperRowsAll(t); n != 1 {
		t.Fatalf("%d helper rows, want 1", n)
	}
	if got := r.count(t, "SELECT generation FROM transcode_jobs WHERE helper"); got != 2 {
		t.Errorf("the helper is of generation %d, want the spec's, 2", got)
	}
}

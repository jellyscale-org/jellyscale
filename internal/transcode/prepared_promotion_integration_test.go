//go:build integration

package transcode

import (
	"context"
	"testing"

	playback "jellyscale/internal/spec"
)

// onDemandJob is an ordinary viewer job of a prepared spec, made from the start in the spec's current generation.
func onDemandJob(hash string, generation, segments int) claimed {
	spec := playback.Spec{Item: "item", Source: "source", Prepared: true, LengthMs: int64(segments) * playback.SegmentSeconds * 1000}
	return claimed{ID: 1, Hash: hash, Spec: spec, Generation: generation, Start: 0}
}

// cover inserts a job row whose stored run is [start, next) in the given generation.
func (r *rig) cover(t *testing.T, hash string, generation, start, next int) {
	t.Helper()
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, generation, output_version)
		VALUES ($1, '{}', 'owner', $2, $3, 'done', $4, $5)`, hash, start, next, generation, playback.OutputVersion)
}

// Promotion needs a whole, contiguous, current-generation run from segment 0 of a prepared job. Anything partial,
// stale or from an ordinary live conversion never makes a rendition selectable.
func TestOnDemandPreparedIsPromotedOnlyWhenWholeAndCurrent(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	hash := hex32("on-demand")
	job := onDemandJob(hash, 0, 3)
	ready := func() int { return r.count(t, "SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") }

	// A resume that reached the end without the first segment is partial.
	r.cover(t, hash, 0, 1, 3)
	if err := promotePrepared(ctx, r.pool, job, 3); err != nil {
		t.Fatal(err)
	}
	if ready() != 0 {
		t.Fatal("a partial rendition was promoted")
	}
	// Gap in the middle: still not contiguous from 0.
	r.exec(t, "DELETE FROM transcode_jobs WHERE spec_hash = $1", hash)
	r.cover(t, hash, 0, 0, 1)
	r.cover(t, hash, 0, 2, 3)
	if err := promotePrepared(ctx, r.pool, job, 3); err != nil {
		t.Fatal(err)
	}
	if ready() != 0 {
		t.Fatal("a rendition with a gap was promoted")
	}
	// An earlier generation's work cannot promote the current one.
	r.exec(t, "DELETE FROM transcode_jobs WHERE spec_hash = $1", hash)
	r.exec(t, "INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)", hash)
	r.cover(t, hash, 0, 0, 3)
	if err := promotePrepared(ctx, r.pool, job, 3); err != nil {
		t.Fatal(err)
	}
	if ready() != 0 {
		t.Fatal("a stale generation was promoted")
	}
	// A live conversion of the same spec is never promoted.
	live := job
	live.Spec.Prepared = false
	if err := promotePrepared(ctx, r.pool, live, 3); err != nil {
		t.Fatal(err)
	}
	if ready() != 0 {
		t.Fatal("an ordinary live conversion was promoted")
	}

	// Whole contiguous coverage in the current generation promotes exactly once, with a fresh 30-day keep and no
	// tombstone or failure count.
	current := onDemandJob(hash, 1, 3)
	r.cover(t, hash, 1, 0, 3)
	if err := promotePrepared(ctx, r.pool, current, 3); err != nil {
		t.Fatal(err)
	}
	if ready() != 1 {
		t.Fatal("a whole current rendition was not promoted")
	}
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND made = 3 AND segments = 3
		AND generation = 1 AND evicted_at IS NULL AND attempts = 0 AND error IS NULL
		AND kept_at > now() - interval '1 minute'`, hash); n != 1 {
		t.Errorf("the promoted row is not a whole current rendition with a fresh keep: %d", n)
	}
	if err := promotePrepared(ctx, r.pool, current, 3); err != nil {
		t.Fatal(err)
	}
	if ready() != 1 {
		t.Fatal("promotion wrote more than one row")
	}
	selected, err := SelectPrepared(ctx, r.pool, hash)
	if err != nil || !selected {
		t.Fatalf("the promoted rendition was not selectable: %v", err)
	}
}

// A failed on-demand job leaves its partial segments unpromoted and counts toward the rendition's attempts, so three
// failures stop the preparer retrying an unchanged film. Cancelled or stalled work is not counted here.
func TestFailedOnDemandPreparedJobIsCountedAndNeverPromoted(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	hash := hex32("failed")
	job := onDemandJob(hash, 0, 3)
	if err := TrackPrepared(ctx, r.pool, hash, "source", 3); err != nil {
		t.Fatal(err)
	}
	r.cover(t, hash, 0, 0, 1)
	if err := promotePrepared(ctx, r.pool, job, 3); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL"); n != 0 {
		t.Fatal("a failed job's partial segments were promoted")
	}
	w := &Worker{Pool: r.pool, Log: r.log}
	w.preparationFailed(ctx, job, "the encoder stopped", r.log)
	if n := r.count(t, "SELECT attempts FROM prepared_renditions WHERE spec_hash = $1 AND attempts = 1", hash); n != 1 {
		t.Fatal("a failed on-demand job did not count toward the rendition's attempts")
	}
}

// TrackPrepared starts and refreshes an unready row's keep, clears a tombstone on genuine demand, and never makes a
// whole rendition unready. RoomForPrepared is the same ceiling the preparer uses.
func TestOnDemandPreparedRowAndBudgetRoom(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	hash := hex32("tracked")
	made := playback.Spec{VideoBitrate: 4_000_000, AudioBitrate: 192_000, LengthMs: 600_000, Prepared: true}
	ceiling := preparedCeiling(made)
	if ceiling <= 0 {
		t.Fatal("fixture has no ceiling")
	}

	budget := 2 * ceiling
	r.exec(t, "INSERT INTO sweeps (name, store_bytes) VALUES ('segments', $1)", ceiling-1)
	fits, held, err := RoomForPrepared(ctx, r.pool, budget, made)
	if err != nil || !fits || held != ceiling-1 {
		t.Fatalf("a rendition that just fits was refused: fits=%v held=%d err=%v", fits, held, err)
	}
	r.exec(t, "UPDATE sweeps SET store_bytes = $1 WHERE name = 'segments'", ceiling+1)
	if fits, _, err = RoomForPrepared(ctx, r.pool, budget, made); err != nil || fits {
		t.Fatalf("a rendition over budget was admitted: fits=%v err=%v", fits, err)
	}
	if fits, _, err = RoomForPrepared(ctx, r.pool, 0, made); err != nil || fits {
		t.Fatalf("no budget was treated as room: fits=%v err=%v", fits, err)
	}

	if err := TrackPrepared(ctx, r.pool, hash, "source", 3); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND segments = 3
		AND ready_at IS NULL AND kept_at > now() - interval '1 minute'`, hash); n != 1 {
		t.Fatal("demand did not start an unready row")
	}
	r.exec(t, "UPDATE prepared_renditions SET kept_at = now() - interval '20 days', evicted_at = now() WHERE spec_hash = $1", hash)
	if err := TrackPrepared(ctx, r.pool, hash, "source", 3); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NULL
		AND attempts = 0 AND kept_at > now() - interval '1 minute'`, hash); n != 1 {
		t.Fatal("demand did not clear the tombstone and refresh the keep")
	}

	r.exec(t, `UPDATE prepared_renditions SET ready_at = now(), made = 3, kept_at = now() - interval '20 days' WHERE spec_hash = $1`, hash)
	if err := TrackPrepared(ctx, r.pool, hash, "source", 3); err != nil {
		t.Fatal(err)
	}
	// A whole current rendition is left alone: Play refreshes its keep through SelectPrepared, not on-demand tracking.
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL
		AND kept_at < now() - interval '10 days'`, hash); n != 1 {
		t.Fatal("on-demand tracking changed a whole current rendition")
	}
}

// A viewer job that completes the contiguous run from 0 only by storing an earlier segment promotes even when that
// segment is not the film's last, as when a mid-film job already stored the end.
func TestOnDemandPreparedPromotesWhenAnotherJobCompletesTheRun(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	hash := hex32("union")
	r.cover(t, hash, 0, 2, 3)
	var id int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, generation, output_version)
		VALUES ($1, '{}', 'owner', 0, 0, 'running', 'worker-1', 0, $2) RETURNING id`, hash, playback.OutputVersion).Scan(&id); err != nil {
		t.Fatal(err)
	}
	job := onDemandJob(hash, 0, 3)
	job.ID = id
	w := &Worker{Pool: r.pool, ID: "worker-1", Log: r.log}
	if ok, err := w.recordSegment(ctx, job, 0); err != nil || !ok {
		t.Fatalf("recording segment 0: ok=%v err=%v", ok, err)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL"); n != 0 {
		t.Fatal("a rendition with a gap was promoted")
	}
	if ok, err := w.recordSegment(ctx, job, 1); err != nil || !ok {
		t.Fatalf("recording segment 1: ok=%v err=%v", ok, err)
	}
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL AND made = 3
		AND segments = 3 AND generation = 0 AND kept_at > now() - interval '1 minute'`, hash); n != 1 {
		t.Fatal("the union of two jobs covering the whole film was not promoted")
	}
}

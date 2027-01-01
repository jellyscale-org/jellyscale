//go:build integration

package transcode

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
)

// onDemandJob is an ordinary viewer job of a prepared spec, made from the start in the spec's current generation.
func onDemandJob(hash string, generation, segments int) claimed {
	spec := playback.Spec{Item: "item", Source: "source", Prepared: true, LengthMs: int64(segments) * playback.SegmentSeconds * 1000}
	return claimed{ID: 1, Hash: hash, Spec: spec, Generation: generation, Start: 0}
}

// cover inserts a job row whose stored run is [start, next) in the given generation, in state.
func (r *rig) coverInState(t *testing.T, hash string, generation, start, next int, state string) {
	t.Helper()
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, generation, output_version)
		VALUES ($1, '{}', 'owner', $2, $3, $4, $5, $6)`, hash, start, next, state, generation, playback.OutputVersion)
}

func (r *rig) cover(t *testing.T, hash string, generation, start, next int) {
	t.Helper()
	r.coverInState(t, hash, generation, start, next, "done")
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
	// A stale job cannot promote complete coverage in the current generation: the job's generation is checked too.
	r.cover(t, hash, 1, 0, 3)
	if err := promotePrepared(ctx, r.pool, job, 3); err != nil {
		t.Fatal(err)
	}
	if ready() != 0 {
		t.Fatal("a stale job promoted complete current-generation coverage")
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
	selected := false
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var err error
		selected, err = SelectPreparedIn(ctx, tx, hash)
		return err
	})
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
	r.coverInState(t, hash, 0, 0, 1, "failed")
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
	fits, held, err := RoomForPrepared(ctx, r.pool, budget, made, false)
	if err != nil || !fits || held != ceiling-1 {
		t.Fatalf("a rendition that just fits was refused: fits=%v held=%d err=%v", fits, held, err)
	}
	r.exec(t, "UPDATE sweeps SET store_bytes = $1 WHERE name = 'segments'", ceiling+1)
	if fits, _, err = RoomForPrepared(ctx, r.pool, budget, made, false); err != nil || fits {
		t.Fatalf("a rendition over budget was admitted: fits=%v err=%v", fits, err)
	}
	if fits, _, err = RoomForPrepared(ctx, r.pool, 0, made, false); err != nil || fits {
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
	// A whole current rendition is left alone: Play refreshes its keep through SelectPreparedIn, not on-demand tracking.
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL
		AND kept_at < now() - interval '10 days'`, hash); n != 1 {
		t.Fatal("on-demand tracking changed a whole current rendition")
	}
}

// Failed, cancelled and still-running jobs never contribute coverage, even when their recorded span covers the film;
// the rendition promotes only once successfully completed jobs cover it contiguously from segment 0.
func TestOnDemandPreparedIgnoresUnsuccessfulAndUnfinishedCoverage(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	hash := hex32("states")
	job := onDemandJob(hash, 0, 3)
	ready := func() int { return r.count(t, "SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") }

	for _, state := range []string{"failed", "cancelled", "running"} {
		r.exec(t, "DELETE FROM transcode_jobs WHERE spec_hash = $1", hash)
		r.coverInState(t, hash, 0, 0, 3, state)
		if err := promotePrepared(ctx, r.pool, job, 3); err != nil {
			t.Fatal(err)
		}
		if ready() != 0 {
			t.Fatalf("a %s job's coverage promoted the rendition", state)
		}
	}

	r.exec(t, "DELETE FROM transcode_jobs WHERE spec_hash = $1", hash)
	r.coverInState(t, hash, 0, 0, 2, "done")
	r.coverInState(t, hash, 0, 2, 3, "running")
	if err := promotePrepared(ctx, r.pool, job, 3); err != nil {
		t.Fatal(err)
	}
	if ready() != 0 {
		t.Fatal("a still-running job's coverage completed the rendition")
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE spec_hash = $1 AND state = 'running'", hash)
	if err := promotePrepared(ctx, r.pool, job, 3); err != nil {
		t.Fatal(err)
	}
	if ready() != 1 {
		t.Fatal("completed contiguous coverage was not promoted")
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 1 {
		t.Fatalf("promotion wrote %d rows, want one", n)
	}
}

// TrackPrepared writes in its caller's transaction, so admission rolls the prepared row back with the job when
// admission fails and commits it together with the job otherwise.
func TestTrackPreparedRollsBackWithAdmission(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.addNode(t, "w", 4, playback.OutputVersion)
	j := r.jobs(t)
	hash := r.spec.Hash()
	viewer := Viewer{PlaySessionID: psid(0), DeviceID: "device", UserID: r.user}
	abort := errors.New("abort admission")
	_, err := j.Reserve(ctx, Reservation{Spec: r.spec, Start: 0, Segments: 3, Viewer: viewer}, func(tx pgx.Tx, _ Admission) error {
		if err := TrackPrepared(ctx, tx, hash, "source", 3); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatalf("Reserve error = %v, want the onAdmit error", err)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1", hash); n != 0 {
		t.Fatalf("%d jobs committed after a rolled-back admission", n)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1", hash); n != 0 {
		t.Fatalf("%d prepared rows committed after a rolled-back admission", n)
	}

	admission, err := j.Reserve(ctx, Reservation{Spec: r.spec, Start: 0, Segments: 3, Viewer: viewer}, func(tx pgx.Tx, _ Admission) error {
		return TrackPrepared(ctx, tx, hash, "source", 3)
	})
	if err != nil || admission.Reason != "" {
		t.Fatalf("Reserve = %+v, %v; want admitted", admission, err)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state = 'queued' AND reserved", hash); n != 1 {
		t.Fatalf("%d reserved jobs after admission, want one", n)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND segments = 3 AND ready_at IS NULL", hash); n != 1 {
		t.Fatalf("%d prepared rows after admission, want one", n)
	}
}

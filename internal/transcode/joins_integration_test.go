//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// Only capacity known to be joining is reported: a worker that has registered
// but not published its capacity, or a helper queued for this spec. A stale,
// stopped, lockless or zero-capacity worker row, another role's row, a queued
// viewer job and a helper of another film are not a join to wait for. The
// states are written explicitly, so the answer never depends on the runner's
// timing.
func TestJoiningCapacityIsOnlyARealJoinInProgress(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	j := r.jobs(t)
	spec := r.costSpec(t, "sdr1080")
	other := r.costSpec(t, "sdr4k")
	clear := func() {
		r.exec(t, "TRUNCATE transcode_jobs, transcode_nodes")
	}
	worker := func(id string) {
		r.exec(t, `INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
			VALUES (1099511627776, 1099511627776, $1, 'worker', '', $2)`, id, playback.OutputVersion)
	}
	helper := func(of playback.Spec, state string, age time.Duration) {
		r.addJob(t, of, state, "", true, age)
	}
	wantVersion := func(label string, version int, joined bool) {
		t.Helper()
		got, err := j.JoiningIn(ctx, r.pool, spec.Hash(), version)
		if err != nil {
			t.Fatalf("%s: reading joining capacity: %v", label, err)
		}
		if got != joined {
			t.Errorf("%s: joining %v, want %v", label, got, joined)
		}
	}
	want := func(label string, joined bool) {
		wantVersion(label, playback.OutputVersion, joined)
	}

	clear()
	want("an empty cluster", false)
	r.exec(t, `INSERT INTO transcode_nodes (id, roles, store, slots, output_version) VALUES ('api', 'api', '', 0, $1)`, playback.OutputVersion)
	want("an api replica with no capacity", false)
	worker("registering")
	want("a worker registered before its capacity is known", true)
	r.exec(t, "UPDATE transcode_nodes SET cores = 2, slots = 2 WHERE id = 'registering'")
	want("a worker whose capacity arrived", false)
	r.exec(t, "UPDATE transcode_nodes SET locked = true WHERE id = 'registering'")
	want("a stopped worker whose liveness lock is gone", false)
	r.exec(t, "UPDATE transcode_nodes SET locked = false WHERE id = 'registering'")
	want("a worker whose lock came back", false)
	r.exec(t, "UPDATE transcode_nodes SET seen_at = now() - interval '1 minute' WHERE id = 'registering'")
	want("a worker last seen a minute ago", false)

	clear()
	helper(spec, "queued", 0)
	want("a helper queued for this spec", true)
	r.exec(t, "UPDATE transcode_jobs SET prepare = true")
	want("a queued prepare job, which is no viewer's join demand", false)
	r.exec(t, "UPDATE transcode_jobs SET state = 'running', lease_expires_at = now() + interval '1 hour'")
	want("a helper claimed by a worker", false)
	clear()
	helper(other, "queued", 0)
	want("a helper queued for another spec", false)
	clear()
	r.addJob(t, spec, "queued", "", false, 0)
	want("a viewer's job waiting for a worker", false)
	clear()
	helper(spec, "queued", queueTimeout+time.Second)
	want("a helper that waited past the queue's bound", false)

	clear()
	// A worker that published its capacity as zero still holds its liveness
	// lock: its row is permanent, not a worker whose figures are still coming.
	const published = "published-empty"
	r.exec(t, `INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version, locked)
		VALUES (1099511627776, 1099511627776, $1, 'worker', '', $2, true)`, published, playback.OutputVersion)
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Release)
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock("+livenessClass+", hashtext($1))", published); err != nil {
		t.Fatal(err)
	}
	want("a published worker with no capacity and its lock held", false)

	clear()
	worker("upgrading")
	r.exec(t, "UPDATE transcode_nodes SET output_version = $1 WHERE id = 'upgrading'", playback.OutputVersion+1)
	want("a worker of the next output version, judged on this build", false)
	wantVersion("a worker joining the plan's output version", playback.OutputVersion+1, true)
}

// Making reports that capacity is joining with a refusal, so Play can wait or
// answer machines-busy with Retry-After instead of starting a doomed playback;
// once the worker publishes its capacity the same Play is admitted.
func TestAdmissionReportsJoiningCapacityUntilItArrives(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	j := r.jobs(t)
	spec := r.costSpec(t, "hdr4k")
	r.exec(t, `INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, playback.OutputVersion)

	refused, err := j.Admit(ctx, spec, r.user, "device")
	if err != nil {
		t.Fatal(err)
	}
	if refused.Reason != playback.NoWorkerRunning || !refused.Joining {
		t.Fatalf("with capacity joining: %+v, want %s and joining", refused, playback.NoWorkerRunning)
	}
	r.exec(t, "UPDATE transcode_nodes SET cores = 4, slots = 4 WHERE id = 'joining'")
	admitted, err := j.Admit(ctx, spec, r.user, "device")
	if err != nil {
		t.Fatal(err)
	}
	if admitted.Reason != "" || admitted.Joining || admitted.How != AdmittedOnOneWorker {
		t.Errorf("with capacity arrived: %+v, want admitted on one worker", admitted)
	}

	// A join is also reported with a refusal that no current machine could
	// hold: the answer is temporary, since the joining worker's figure is not
	// known yet. Play turns it into machines-busy with Retry-After.
	r.exec(t, "UPDATE transcode_nodes SET cores = 1, slots = 1 WHERE id = 'joining'")
	r.exec(t, `INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining-too', 'worker', '', $1)`, playback.OutputVersion)
	short, err := j.Admit(ctx, spec, r.user, "device")
	if err != nil {
		t.Fatal(err)
	}
	if short.Reason != playback.NoWorkerHoldsIt || !short.Joining {
		t.Errorf("with no current machine and one joining: %+v, want %s and joining", short, playback.NoWorkerHoldsIt)
	}
}

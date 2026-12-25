//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

func (r *rig) jobKind(t *testing.T, id int64) string {
	t.Helper()
	var kind string
	if err := r.pool.QueryRow(context.Background(), "SELECT kind FROM transcode_jobs WHERE id = $1", id).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	return kind
}

// Every enqueue path (Reserve, ensure/place, helperDesk, and queuePrepared)
// records kind = 'muxed'.
func TestEveryEnqueuePathRecordsMuxedKind(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	j := r.jobs(t)

	// 1. Reserve
	spec1 := r.costSpec(t, "sdr1080")
	r.addNode(t, "w1", 4, playback.OutputVersion)
	r.addNode(t, "w2", 4, playback.OutputVersion)
	admit, err := j.Reserve(ctx, Reservation{
		Spec:     spec1,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: "dev-1", Item: spec1.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || admit.Reason != "" || admit.JobID == 0 {
		t.Fatalf("Reserve = (%+v, %v), want admitted job", admit, err)
	}
	if got := r.jobKind(t, admit.JobID); got != jobKindMuxed {
		t.Errorf("Reserve job kind = %q, want %q", got, jobKindMuxed)
	}

	// 2. ensure / place
	spec2 := r.costSpec(t, "sdr1080")
	ensuredID, _, err := j.ensure(ctx, spec2, spec2.Hash(), psid(2), 0, 0)
	if err != nil {
		t.Fatalf("ensure failed: %v", err)
	}
	if got := r.jobKind(t, ensuredID); got != jobKindMuxed {
		t.Errorf("ensure job kind = %q, want %q", got, jobKindMuxed)
	}

	// 3. helperDesk (insertHelper)
	r.exec(t, "UPDATE transcode_jobs SET state = 'running', worker = 'w1', lease_expires_at = now() + interval '1 hour' WHERE id = $1", ensuredID)
	r.watchedBy(t, spec2, "dev-2")
	w1 := &Worker{Pool: r.pool, ID: "w1", Cores: 4}
	if ok, err := w1.insertHelper(ctx, claimed{ID: ensuredID, Hash: spec2.Hash(), Spec: spec2}, 3, 12); err != nil || !ok {
		t.Fatalf("insertHelper = (%v, %v), want queued", ok, err)
	}
	var helperID int64
	if err := r.pool.QueryRow(ctx, "SELECT id FROM transcode_jobs WHERE spec_hash = $1 AND helper", spec2.Hash()).Scan(&helperID); err != nil {
		t.Fatal(err)
	}
	if got := r.jobKind(t, helperID); got != jobKindMuxed {
		t.Errorf("helper job kind = %q, want %q", got, jobKindMuxed)
	}

	// 4. queuePrepared (cancel earlier queued jobs so the idle worker is free)
	r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running')")
	spec3 := r.costSpec(t, "sdr1080")
	spec3.Prepared = true
	spec3.LengthMs = 60_000
	prepWorker := &Worker{Pool: r.pool, ID: "w1", Cores: 4, Log: r.log, Budget: 20 * playback.GiB}
	outcome, err := prepWorker.queuePrepared(ctx, spec3, 0)
	if err != nil || outcome != prepareQueued {
		t.Fatalf("queuePrepared = (%v, %v), want prepareQueued", outcome, err)
	}
	var prepID int64
	if err := r.pool.QueryRow(ctx, "SELECT id FROM transcode_jobs WHERE spec_hash = $1 AND prepare", spec3.Hash()).Scan(&prepID); err != nil {
		t.Fatal(err)
	}
	if got := r.jobKind(t, prepID); got != jobKindMuxed {
		t.Errorf("prepare job kind = %q, want %q", got, jobKindMuxed)
	}
}

// A worker that only understands muxed skips unknown-kind rows completely
// (leaving them queued, untouched, with no worker, lease, error, or ended_at),
// while still claiming muxed jobs queued behind them. Unknown-kind helpers and
// queued rows also do not block or get disrupted by muxed scheduling,
// preemption, or admission.
func TestWorkerSkipsUnknownJobKindsAndLeavesThemUntouched(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.addNode(t, "w", 1.4, playback.OutputVersion)
	w := &Worker{Pool: r.pool, ID: "w", Cores: 1.4, Log: r.log}

	audioSpec := r.costSpec(t, "sdr1080")
	audioRaw, err := json.Marshal(audioSpec)
	if err != nil {
		t.Fatal(err)
	}
	var audioID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, kind)
		VALUES ($1, $2, 'audio-owner', 0, 0, $3, 0.2, 'audio') RETURNING id`,
		audioSpec.Hash(), audioRaw, playback.OutputVersion).Scan(&audioID); err != nil {
		t.Fatal(err)
	}

	assertUntouched := func(id int64, wantState string) {
		t.Helper()
		var state string
		var worker, errText *string
		var lease, ended *time.Time
		if err := r.pool.QueryRow(ctx, `SELECT state, worker, lease_expires_at, error, ended_at FROM transcode_jobs WHERE id = $1`, id).
			Scan(&state, &worker, &lease, &errText, &ended); err != nil {
			t.Fatal(err)
		}
		if state != wantState || errText != nil || ended != nil {
			t.Errorf("job %d state=%q error=%v ended_at=%v, want state=%q with no error or ended_at", id, state, errText, ended, wantState)
		}
		if wantState == "queued" && (worker != nil || lease != nil) {
			t.Errorf("queued job %d was touched: worker=%v lease=%v", id, worker, lease)
		}
	}

	// Alone: claim finds nothing and leaves the audio row untouched.
	if got, ok, err := w.claim(ctx); err != nil || ok {
		t.Fatalf("worker claimed unknown-kind job: (%+v, %v, %v)", got, ok, err)
	}
	assertUntouched(audioID, "queued")

	// Beside a muxed job queued after it: muxed is claimed and audio stays untouched.
	muxedSpec := r.costSpec(t, "sdr1080")
	muxedID := r.addJob(t, muxedSpec, "queued", "", false, 0)
	got, ok, err := w.claim(ctx)
	if err != nil || !ok || got.ID != muxedID || got.Kind != jobKindMuxed {
		t.Fatalf("claim = (%+v, %v, %v), want muxed job %d", got, ok, err, muxedID)
	}
	assertUntouched(audioID, "queued")

	// A queued unknown-kind job must not delay a muxed helper either.
	r.exec(t, "DELETE FROM transcode_jobs WHERE id = $1", muxedID)
	helperSpec := r.costSpec(t, "sdr1080")
	helperID := r.addJob(t, helperSpec, "queued", "", true, 2*time.Second)
	got, ok, err = w.claim(ctx)
	if err != nil || !ok || got.ID != helperID {
		t.Fatalf("helper claim with queued audio job = (%+v, %v, %v), want helper %d", got, ok, err, helperID)
	}
	assertUntouched(audioID, "queued")

	// A running unknown-kind helper on this worker is not preempted or counted
	// against muxed admission when a new muxed viewer arrives.
	r.exec(t, "DELETE FROM transcode_jobs WHERE id = $1", helperID)
	r.exec(t, `UPDATE transcode_jobs SET helper = true, state = 'running', worker = 'w', lease_expires_at = now() + interval '1 hour', cost = 1.4 WHERE id = $1`, audioID)
	j := r.jobs(t)
	newSpec := r.costSpec(t, "sdr1080")
	admit, err := j.LookAt(ctx, newSpec, 0, r.user, "dev-new")
	if err != nil || admit.Reason != "" {
		t.Fatalf("LookAt refused muxed job because of running audio row: (%+v, %v)", admit, err)
	}
	if _, _, err := j.ensure(ctx, newSpec, newSpec.Hash(), psid(9), 0, 0); err != nil {
		t.Fatalf("ensure failed: %v", err)
	}
	assertUntouched(audioID, "running")
}

// A worker skips a job whose stored spec decodes into playback.Spec with a
// hash that does not match spec_hash, leaving the row queued and untouched
// without failing or setting an error, while still claiming a valid muxed job
// queued behind it.
func TestWorkerSkipsJobWithMismatchedSpecHashWithoutFailingIt(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.addNode(t, "w", 4, playback.OutputVersion)
	w := &Worker{Pool: r.pool, ID: "w", Cores: 4, Log: r.log}

	spec := r.costSpec(t, "sdr1080")
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var mismatchedID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, kind)
		VALUES ('different-hash-from-spec', $1, 'mismatch-owner', 0, 0, $2, 1.4, 'muxed') RETURNING id`,
		raw, playback.OutputVersion).Scan(&mismatchedID); err != nil {
		t.Fatal(err)
	}

	assertQueuedUntouched := func(id int64) {
		t.Helper()
		var state string
		var worker, errText *string
		var lease, ended *time.Time
		if err := r.pool.QueryRow(ctx, `SELECT state, worker, lease_expires_at, error, ended_at FROM transcode_jobs WHERE id = $1`, id).
			Scan(&state, &worker, &lease, &errText, &ended); err != nil {
			t.Fatal(err)
		}
		if state != "queued" || worker != nil || lease != nil || errText != nil || ended != nil {
			t.Errorf("mismatched job %d = (state=%q worker=%v lease=%v error=%v ended=%v), want untouched queued row",
				id, state, worker, lease, errText, ended)
		}
	}

	if got, ok, err := w.claim(ctx); err != nil || ok {
		t.Fatalf("worker claimed job with mismatched spec hash: (%+v, %v, %v)", got, ok, err)
	}
	assertQueuedUntouched(mismatchedID)

	validSpec := r.costSpec(t, "sdr1080")
	validID := r.addJob(t, validSpec, "queued", "", false, 0)
	got, ok, err := w.claim(ctx)
	if err != nil || !ok || got.ID != validID {
		t.Fatalf("claim = (%+v, %v, %v), want valid job %d", got, ok, err, validID)
	}
	assertQueuedUntouched(mismatchedID)
}

// releaseUnknown returns a claimed row to queued with no worker, lease, error,
// or ended_at so another build that understands it can claim it cleanly.
func TestReleaseUnknownReturnsJobToQueueWithoutFailure(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.addNode(t, "w", 4, playback.OutputVersion)
	w := &Worker{Pool: r.pool, ID: "w", Cores: 4, Log: r.log}
	spec := r.costSpec(t, "sdr1080")
	id := r.addJob(t, spec, "running", "w", false, 0)

	w.releaseUnknown(ctx, id, "audio", "stored", "computed")

	var state string
	var worker, errText *string
	var lease, ended *time.Time
	if err := r.pool.QueryRow(ctx, `SELECT state, worker, lease_expires_at, error, ended_at FROM transcode_jobs WHERE id = $1`, id).
		Scan(&state, &worker, &lease, &errText, &ended); err != nil {
		t.Fatal(err)
	}
	if state != "queued" || worker != nil || lease != nil || errText != nil || ended != nil {
		t.Errorf("released job %d = (state=%q worker=%v lease=%v error=%v ended=%v), want clean queued row",
			id, state, worker, lease, errText, ended)
	}
}

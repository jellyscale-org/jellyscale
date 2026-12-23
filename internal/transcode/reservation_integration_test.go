//go:build integration

package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
)

func TestReserveOneWorkerPromotesSameRowAndBlocksOvercommit(t *testing.T) {
	r := newRig(t, nil)
	first := r.costSpec(t, "sdr1080")
	second := r.costSpec(t, "sdr1080")
	cores := first.Cost() * 1.5 // Holds one job alone, not two.
	r.addNode(t, "w", cores, playback.OutputVersion)
	j := r.jobs(t)
	ctx := context.Background()

	a1, err := j.Reserve(ctx, Reservation{
		Spec:     first,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: first.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || a1.Reason != "" || a1.How != AdmittedOnOneWorker || a1.Delivery != DeliveryNew || a1.JobID == 0 {
		t.Fatalf("first reserve = %+v, %v; want admitted one-worker new job", a1, err)
	}

	// Workers must not claim a reserved row before the first media request promotes it.
	w := &Worker{Pool: r.pool, ID: "w", Cores: cores}
	if _, claimed, err := w.claim(ctx); err != nil || claimed {
		t.Fatalf("worker claimed reserved job before promotion: claimed=%v err=%v", claimed, err)
	}

	// A second Play for another film that cannot fit alongside the reservation is refused.
	a2, err := j.Reserve(ctx, Reservation{
		Spec:     second,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: second.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || a2.Reason != playback.NoWorkerWithFreeCores {
		t.Fatalf("second reserve = %+v, %v; want %s", a2, err, playback.NoWorkerWithFreeCores)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs"); n != 1 {
		t.Fatalf("%d jobs after second refusal, want only the first reservation", n)
	}

	// First media request promotes the exact reserved row in place and makes it claimable.
	id, created, err := j.ensure(ctx, first, first.Hash(), psid(1), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if id != a1.JobID || !created {
		t.Fatalf("ensure returned id=%d created=%v, want reserved id=%d created=true", id, created, a1.JobID)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs"); n != 1 {
		t.Fatalf("%d jobs after promotion, want 1 (promoted in place)", n)
	}
	got, ok := r.claimAs(t, w)
	if !ok || got != a1.JobID {
		t.Fatalf("worker claimed (%d, %v), want promoted job %d", got, ok, a1.JobID)
	}
}

func TestReserveSharedPairBlocksSecondSharedPlayAndPromotesForHostAndPartner(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
	r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
	first := r.costSpec(t, "hdr4k")
	second := r.costSpec(t, "hdr4k")
	j := r.jobs(t)
	ctx := context.Background()

	a1, err := j.Reserve(ctx, Reservation{
		Spec:     first,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: first.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || a1.Reason != "" || a1.How != AdmittedShared || a1.Delivery != DeliveryNew || a1.JobID == 0 {
		t.Fatalf("first shared reserve = %+v, %v; want admitted shared new job", a1, err)
	}

	a2, err := j.Reserve(ctx, Reservation{
		Spec:     second,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: second.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || a2.Reason != playback.NoWorkerWithFreeCores {
		t.Fatalf("second shared reserve = %+v, %v; want %s", a2, err, playback.NoWorkerWithFreeCores)
	}

	id, created, err := j.ensure(ctx, first, first.Hash(), psid(1), 0, 0)
	if err != nil || id != a1.JobID || !created {
		t.Fatalf("ensure promoted (%d, %v, %v), want (%d, true, nil)", id, created, err, a1.JobID)
	}
	wa := &Worker{Pool: r.pool, ID: "a", Cores: sharedCapacity}
	wb := &Worker{Pool: r.pool, ID: "b", Cores: sharedCapacity}
	claimedID, ok := r.claimAs(t, wa)
	taker, partner := wa, wb
	if !ok {
		claimedID, ok = r.claimAs(t, wb)
		taker, partner = wb, wa
	}
	if !ok || claimedID != a1.JobID {
		t.Fatalf("neither worker claimed promoted shared job %d", a1.JobID)
	}
	if done, err := taker.insertHelper(ctx, claimed{ID: claimedID, Hash: first.Hash(), Spec: first}, 3, 12); err != nil || !done {
		t.Fatalf("insertHelper: done=%v err=%v", done, err)
	}
	if _, ok := r.claimAs(t, partner); !ok {
		t.Fatalf("partner worker %s did not claim the shared job's helper", partner.ID)
	}
}

// A reserved shared Play keeps its pair beside a running helper or Prepare
// job on the partner worker: Reserve places the row without preempting, so
// the claim rule cannot take it until its first media request promotes it
// and cancels the blocker. Until then a second Play is refused and no
// worker claims a later job onto the reserved room; at promotion the
// blocker is cancelled and a worker claims the reserved job.
func TestReserveSharedKeepsPairBesideRunningHelperOrPrepare(t *testing.T) {
	reserve := func(t *testing.T, j *Jobs, r *rig, spec playback.Spec, who int) Admission {
		t.Helper()
		a, err := j.Reserve(context.Background(), Reservation{
			Spec: spec, Start: 0, Segments: 10,
			Viewer: Viewer{PlaySessionID: psid(who), UserID: r.user, DeviceID: psid(who), Item: spec.Item},
			UserID: r.user,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	t.Run("beside a running helper", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
		r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
		// A running helper of another film on b: the claim rule counts it,
		// leaving b below the partner share the reserved job needs.
		helper := r.addJob(t, r.costSpec(t, "sdr1080"), "running", "b", true, 0)
		j := r.jobs(t)
		ctx := context.Background()
		first := r.costSpec(t, "hdr4k")

		a1 := reserve(t, j, r, first, 1)
		if a1.Reason != "" || a1.How != AdmittedShared || a1.Delivery != DeliveryNew {
			t.Fatalf("first shared reserve beside helper = %+v, want admitted shared new job", a1)
		}
		if a2 := reserve(t, j, r, r.costSpec(t, "hdr4k"), 2); a2.Reason != playback.NoWorkerWithFreeCores {
			t.Errorf("second shared reserve beside helper = %+v, want %s", a2, playback.NoWorkerWithFreeCores)
		}
		if a3 := reserve(t, j, r, r.costSpec(t, "hdr1080"), 3); a3.Reason != playback.NoWorkerWithFreeCores {
			t.Errorf("hdr1080 reserve beside helper = %+v, want %s", a3, playback.NoWorkerWithFreeCores)
		}

		// No worker claims a later queued job onto the reserved room.
		next := r.addJob(t, r.costSpec(t, "hdr1080"), "queued", "", false, 0)
		wa := &Worker{Pool: r.pool, ID: "a", Cores: sharedCapacity}
		wb := &Worker{Pool: r.pool, ID: "b", Cores: sharedCapacity}
		if id, ok := r.claimAs(t, wa); ok {
			t.Errorf("worker a claimed job %d beside the reserved pair, want no claim", id)
		}
		if id, ok := r.claimAs(t, wb); ok {
			t.Errorf("worker b claimed job %d beside the reserved pair, want no claim", id)
		}
		// The later play leaves before the first media request: its queued
		// job no longer holds the host worker ahead of promotion.
		r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = $1", next)

		// Promotion cancels the helper and frees the pair to claim.
		id, created, err := j.ensure(ctx, first, first.Hash(), psid(1), 0, 0)
		if err != nil || id != a1.JobID || !created {
			t.Fatalf("ensure promoted (%d, %v, %v), want (%d, true, nil)", id, created, err, a1.JobID)
		}
		if got := r.jobState(t, helper); got != "cancelled" {
			t.Errorf("helper state after promotion = %q, want cancelled", got)
		}
		if claimedID, ok := r.claimAs(t, wa); !ok || claimedID != a1.JobID {
			if claimedID, ok = r.claimAs(t, wb); !ok || claimedID != a1.JobID {
				t.Fatalf("neither worker claimed promoted shared job %d", a1.JobID)
			}
		}
	})

	t.Run("beside a running prepare job", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
		r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
		// A running Prepare job holds worker b whole.
		prepareID := r.addPrepareJob(t, r.costSpec(t, "sdr1080"), "b")
		j := r.jobs(t)
		ctx := context.Background()
		first := r.costSpec(t, "hdr4k")

		a1 := reserve(t, j, r, first, 1)
		if a1.Reason != "" || a1.How != AdmittedShared || a1.Delivery != DeliveryNew {
			t.Fatalf("first shared reserve beside prepare = %+v, want admitted shared new job", a1)
		}
		if a2 := reserve(t, j, r, r.costSpec(t, "hdr4k"), 2); a2.Reason != playback.NoWorkerWithFreeCores {
			t.Errorf("second shared reserve beside prepare = %+v, want %s", a2, playback.NoWorkerWithFreeCores)
		}
		if a3 := reserve(t, j, r, r.costSpec(t, "hdr1080"), 3); a3.Reason != playback.NoWorkerWithFreeCores {
			t.Errorf("hdr1080 reserve beside prepare = %+v, want %s", a3, playback.NoWorkerWithFreeCores)
		}

		// No worker claims a later viewer job or Prepare job onto the
		// reserved room.
		wa := &Worker{Pool: r.pool, ID: "a", Cores: sharedCapacity}
		wb := &Worker{Pool: r.pool, ID: "b", Cores: sharedCapacity}
		next := r.addJob(t, r.costSpec(t, "hdr1080"), "queued", "", false, 0)
		if id, ok := r.claimAs(t, wa); ok {
			t.Errorf("worker a claimed job %d beside the reserved pair, want no claim", id)
		}
		if id, ok := r.claimAs(t, wb); ok {
			t.Errorf("worker b claimed job %d beside the reserved pair, want no claim", id)
		}
		// The later play leaves before the first media request: its queued
		// job no longer holds the host worker ahead of promotion.
		r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = $1", next)

		id, created, err := j.ensure(ctx, first, first.Hash(), psid(1), 0, 0)
		if err != nil || id != a1.JobID || !created {
			t.Fatalf("ensure promoted (%d, %v, %v), want (%d, true, nil)", id, created, err, a1.JobID)
		}
		if got := r.jobState(t, prepareID); got != "cancelled" {
			t.Errorf("prepare state after promotion = %q, want cancelled", got)
		}
		if claimedID, ok := r.claimAs(t, wa); !ok || claimedID != a1.JobID {
			if claimedID, ok = r.claimAs(t, wb); !ok || claimedID != a1.JobID {
				t.Fatalf("neither worker claimed promoted shared job %d", a1.JobID)
			}
		}
	})
}

func TestReserveRestartStartUsesRestartGPUPriceAndPromotesAtStart(t *testing.T) {
	r := newRig(t, nil)
	film := playback.Spec{Item: r.spec.Item, Source: r.spec.Source, ETag: r.spec.ETag,
		SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080,
		ToneMap: playback.PQ, VideoBitrate: 8_000_000, AudioBitrate: 128_000 + specSerial.Add(1),
		GPUDecode: playback.DecodeHEVC10}
	// 4K HDR HEVC10 GPU decode: 2.628 from segment 0, 3.276 at a restart (start > 0).
	// A 3.3-core GPU worker holds one restart, and leaves 0.024 free.
	r.addNode(t, "gpu", 3.3, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{hevc10}' WHERE id = 'gpu'`)
	j := r.jobs(t)
	ctx := context.Background()

	a1, err := j.Reserve(ctx, Reservation{
		Spec:     film,
		Start:    5,
		Segments: 20,
		Viewer:   Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: film.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || a1.Reason != "" || a1.How != AdmittedOnOneWorker || a1.JobID == 0 {
		t.Fatalf("restart reserve = %+v, %v; want admitted", a1, err)
	}
	if got := r.count(t, fmt.Sprintf("SELECT start_segment FROM transcode_jobs WHERE id = %d", a1.JobID)); got != 5 {
		t.Fatalf("reserved start_segment = %d, want 5", got)
	}

	// A 0.05-core copy would fit beside a from-start GPU price (3.3 - 2.628 = 0.672),
	// so refusing it proves the reserved row is charged at its start=5 restart price (3.276).
	small := r.costSpec(t, "copy")
	aCopy, err := j.Reserve(ctx, Reservation{
		Spec:     small,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: small.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || aCopy.Reason != playback.NoWorkerWithFreeCores {
		t.Fatalf("copy reserve beside start=5 GPU reservation = %+v, %v; want %s", aCopy, err, playback.NoWorkerWithFreeCores)
	}

	// Same film from segment 0 cannot join a start=5 job and is refused rather than joining it.
	a0, err := j.Reserve(ctx, Reservation{
		Spec:     film,
		Start:    0,
		Segments: 20,
		Viewer:   Viewer{PlaySessionID: psid(3), UserID: r.user, DeviceID: psid(3), Item: film.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || a0.Reason == "" {
		t.Fatalf("segment-0 reserve beside start=5 reservation = %+v, %v; want refusal (must not join)", a0, err)
	}

	// Promoting at segment 5 reuses the exact same row with start_segment = 5.
	id, created, err := j.ensure(ctx, film, film.Hash(), psid(1), 5, 5)
	if err != nil || id != a1.JobID || !created {
		t.Fatalf("ensure at segment 5 = (%d, %v, %v), want (%d, true, nil)", id, created, err, a1.JobID)
	}
	if got := r.count(t, fmt.Sprintf("SELECT start_segment FROM transcode_jobs WHERE id = %d", id)); got != 5 {
		t.Fatalf("promoted start_segment = %d, want 5", got)
	}
}

func TestReserveJoinReusesReservedJobWithoutDuplicatingOrStealingAndSurvivesOwnerStop(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "w", 2.0, playback.OutputVersion)
	spec := r.costSpec(t, "sdr1080")
	j := r.jobs(t)
	ctx := context.Background()

	first, err := j.Reserve(ctx, Reservation{
		Spec:     spec,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: spec.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || first.Reason != "" || first.Delivery != DeliveryNew || first.JobID == 0 {
		t.Fatalf("first reserve = %+v, %v", first, err)
	}

	// Second viewer joins the reserved job before any media request arrives.
	joined, err := j.Reserve(ctx, Reservation{
		Spec:     spec,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: spec.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || joined.Reason != "" || joined.Delivery != DeliveryInProgress || joined.JobID != first.JobID {
		t.Fatalf("join reserve = %+v, %v; want DeliveryInProgress on job %d", joined, err, first.JobID)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs"); n != 1 {
		t.Fatalf("%d jobs after join, want 1", n)
	}

	// Stopping the first viewer must keep the reserved job alive for the joiner.
	if err := j.Stop(ctx, r.user, psid(1), psid(1), ""); err != nil {
		t.Fatal(err)
	}
	if state := r.state(t, first.JobID); state != "queued" {
		t.Fatalf("job state after first viewer stopped = %q, want queued (joiner still watches)", state)
	}

	// Joiner's first media request promotes the job without stealing its owner or duplicating it.
	id, created, err := j.ensure(ctx, spec, spec.Hash(), psid(2), 0, 0)
	if err != nil || id != first.JobID || !created {
		t.Fatalf("joiner ensure = (%d, %v, %v), want (%d, true, nil)", id, created, err, first.JobID)
	}
	if owner := mustScalar(t, r, fmt.Sprintf("SELECT owner FROM transcode_jobs WHERE id = %d", id)); owner != psid(1) {
		t.Errorf("job owner = %q, want original owner %q (joiner must not steal)", owner, psid(1))
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs"); n != 1 {
		t.Fatalf("%d jobs after joiner promotion, want 1", n)
	}
}

func TestReserveRollsBackOnCallbackErrorAndExpiresWhenAbandoned(t *testing.T) {
	r := newRig(t, nil)
	first := r.costSpec(t, "sdr1080")
	second := r.costSpec(t, "sdr1080")
	r.addNode(t, "w", first.Cost()*1.5, playback.OutputVersion)
	j := r.jobs(t)
	ctx := context.Background()

	boom := errors.New("playbacks insert failed")
	if _, err := j.Reserve(ctx, Reservation{
		Spec:     first,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: first.Item},
		UserID:   r.user,
	}, func(pgx.Tx, Admission) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("reserve callback err = %v, want %v", err, boom)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs"); n != 0 {
		t.Fatalf("%d jobs left after rolled-back reserve, want 0", n)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_viewers"); n != 0 {
		t.Fatalf("%d viewers left after rolled-back reserve, want 0", n)
	}

	// An abandoned reservation expires past queueTimeout and frees room for the next Play.
	res, err := j.Reserve(ctx, Reservation{
		Spec:     first,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: first.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || res.Reason != "" || res.JobID == 0 {
		t.Fatalf("reserve = %+v, %v", res, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '1 minute' WHERE id = $1", res.JobID)
	next, err := j.Reserve(ctx, Reservation{
		Spec:     second,
		Start:    0,
		Segments: 10,
		Viewer:   Viewer{PlaySessionID: psid(3), UserID: r.user, DeviceID: psid(3), Item: second.Item},
		UserID:   r.user,
	}, nil)
	if err != nil || next.Reason != "" || next.JobID == 0 {
		t.Fatalf("reserve after expired reservation = %+v, %v; want admitted", next, err)
	}
	if state := r.state(t, res.JobID); state != "cancelled" {
		t.Errorf("expired reservation state = %q, want cancelled", state)
	}
}

func TestReserveLeaseSurvivesQueueTimeoutRefreshesAndExpiresAtReserveTimeout(t *testing.T) {
	r := newRig(t, nil)
	first := r.costSpec(t, "sdr1080")
	second := r.costSpec(t, "sdr1080")
	r.addNode(t, "w", first.Cost()*1.5, playback.OutputVersion)
	j := r.jobs(t)
	ctx := context.Background()

	v1 := Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: first.Item}
	a1, err := j.Reserve(ctx, Reservation{Spec: first, Start: 0, Segments: 10, Viewer: v1, UserID: r.user}, nil)
	if err != nil || a1.Reason != "" || a1.JobID == 0 {
		t.Fatalf("first reserve = %+v, %v", a1, err)
	}
	if seg := r.count(t, "SELECT segment FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2", v1.PlaySessionID, first.Hash()); seg != -1 {
		t.Errorf("owner viewer segment before media fetch = %d, want -1", seg)
	}

	// Aging past the 6 s queueTimeout but inside the 30 s reserveTimeout keeps the reservation live.
	r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '10 seconds' WHERE id = $1", a1.JobID)
	a2, err := j.Reserve(ctx, Reservation{
		Spec: second, Start: 0, Segments: 10,
		Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: second.Item},
		UserID: r.user,
	}, nil)
	if err != nil || a2.Reason != playback.NoWorkerWithFreeCores {
		t.Fatalf("second reserve at 10 s age = %+v, %v; want %s", a2, err, playback.NoWorkerWithFreeCores)
	}
	if state := r.state(t, a1.JobID); state != "queued" {
		t.Fatalf("reserved job state at 10 s age = %q, want queued", state)
	}

	ageSecs := func() float64 {
		var s float64
		if err := r.pool.QueryRow(ctx, "SELECT extract(epoch FROM now() - created_at) FROM transcode_jobs WHERE id = $1", a1.JobID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	// TouchReservation (from a live Report) refreshes the reservation timestamp.
	r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '25 seconds' WHERE id = $1", a1.JobID)
	if err := j.TouchReservation(ctx, v1.PlaySessionID); err != nil {
		t.Fatal(err)
	}
	if age := ageSecs(); age >= 5 {
		t.Errorf("age after TouchReservation = %.1fs, want refreshed (< 5s)", age)
	}

	// WatchFirst refreshes a still-live reservation.
	r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '25 seconds' WHERE id = $1", a1.JobID)
	if _, _, err := j.WatchFirst(ctx, v1, first.Hash(), 0); err != nil {
		t.Fatal(err)
	}
	if age := ageSecs(); age >= 5 {
		t.Errorf("age after WatchFirst = %.1fs, want refreshed (< 5s)", age)
	}

	// A joining Play refreshes the reservation and records a non-negative segment (not -1).
	r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '25 seconds' WHERE id = $1", a1.JobID)
	vJoin := Viewer{PlaySessionID: psid(3), UserID: r.user, DeviceID: psid(3), Item: first.Item}
	joined, err := j.Reserve(ctx, Reservation{Spec: first, Start: 0, Segments: 10, Viewer: vJoin, UserID: r.user}, nil)
	if err != nil || joined.Reason != "" || joined.JobID != a1.JobID {
		t.Fatalf("join reserve = %+v, %v; want job %d", joined, err, a1.JobID)
	}
	if age := ageSecs(); age >= 5 {
		t.Errorf("age after joining Reserve = %.1fs, want refreshed (< 5s)", age)
	}
	if seg := r.count(t, "SELECT segment FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2", vJoin.PlaySessionID, first.Hash()); seg != 0 {
		t.Errorf("joiner viewer segment = %d, want 0 (not -1)", seg)
	}

	// Once past reserveTimeout, neither TouchReservation nor WatchFirst revives the lapsed reservation.
	r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '1 minute' WHERE id = $1", a1.JobID)
	if err := j.TouchReservation(ctx, v1.PlaySessionID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := j.WatchFirst(ctx, v1, first.Hash(), 0); err != nil {
		t.Fatal(err)
	}
	if age := ageSecs(); age < 30 {
		t.Errorf("lapsed reservation was revived to age %.1fs", age)
	}

	// The next Reserve expires the lapsed reservation with 'reservation expired' and admits second.
	aNext, err := j.Reserve(ctx, Reservation{
		Spec: second, Start: 0, Segments: 10,
		Viewer: Viewer{PlaySessionID: psid(4), UserID: r.user, DeviceID: psid(4), Item: second.Item},
		UserID: r.user,
	}, nil)
	if err != nil || aNext.Reason != "" || aNext.JobID == 0 {
		t.Fatalf("reserve after lapsed reservation = %+v, %v; want admitted", aNext, err)
	}
	if state := r.state(t, a1.JobID); state != "cancelled" {
		t.Errorf("expired reservation state = %q, want cancelled", state)
	}
	if reason := mustScalar(t, r, fmt.Sprintf("SELECT COALESCE(error, '') FROM transcode_jobs WHERE id = %d", a1.JobID)); reason != "reservation expired" {
		t.Errorf("expired reservation error = %q, want %q", reason, "reservation expired")
	}
}

func TestExpiredReservationReAdmitsInEnsureWithoutQueueingUnclaimableJob(t *testing.T) {
	r := newRig(t, nil)
	first := r.costSpec(t, "sdr1080")
	second := r.costSpec(t, "sdr1080")
	cores := first.Cost() * 1.5
	r.addNode(t, "w", cores, playback.OutputVersion)
	j := r.jobs(t)
	ctx := context.Background()

	a1, err := j.Reserve(ctx, Reservation{
		Spec: first, Start: 0, Segments: 10,
		Viewer: Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: first.Item},
		UserID: r.user,
	}, nil)
	if err != nil || a1.Reason != "" || a1.JobID == 0 {
		t.Fatalf("first reserve = %+v, %v", a1, err)
	}

	// First reservation lapses past reserveTimeout; second Play takes the worker's cores.
	r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '1 minute' WHERE id = $1", a1.JobID)
	a2, err := j.Reserve(ctx, Reservation{
		Spec: second, Start: 0, Segments: 10,
		Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: second.Item},
		UserID: r.user,
	}, nil)
	if err != nil || a2.Reason != "" || a2.JobID == 0 {
		t.Fatalf("second reserve = %+v, %v", a2, err)
	}

	// First viewer's media request re-admits and refuses immediately with ErrBusy,
	// without inserting a doomed queued job for first.
	if _, _, err := j.ensure(ctx, first, first.Hash(), psid(1), 0, 0); !errors.Is(err, ErrBusy) {
		t.Fatalf("ensure after expired reservation with busy worker = %v, want %v", err, ErrBusy)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1", first.Hash()); n != 1 {
		t.Fatalf("%d jobs for first spec after ErrBusy re-admission, want only the 1 cancelled reservation", n)
	}

	// Once the second viewer stops and frees the worker, re-admission succeeds and inserts a claimable job.
	if err := j.Stop(ctx, r.user, psid(2), psid(2), ""); err != nil {
		t.Fatal(err)
	}
	id, created, err := j.ensure(ctx, first, first.Hash(), psid(1), 0, 0)
	if err != nil || !created || id == a1.JobID {
		t.Fatalf("ensure after worker freed = (%d, %v, %v), want fresh job id != %d", id, created, err, a1.JobID)
	}
	w := &Worker{Pool: r.pool, ID: "w", Cores: cores}
	if got, ok := r.claimAs(t, w); !ok || got != id {
		t.Fatalf("worker claimed (%d, %v), want re-admitted job %d", got, ok, id)
	}
}

type captureHandler struct {
	mu   sync.Mutex
	msgs []string
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, rec slog.Record) error {
	h.mu.Lock()
	h.msgs = append(h.msgs, rec.Message)
	h.mu.Unlock()
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func TestMixedVersionRunningReservedRowIsClearedAndJoinedWithoutPhantomQueue(t *testing.T) {
	r := newRig(t, nil)
	first := r.costSpec(t, "sdr1080")
	other := r.costSpec(t, "sdr1080")
	r.addNode(t, "w", first.Cost()*1.5, playback.OutputVersion)
	logs := &captureHandler{}
	j := r.jobs(t)
	j.Log = slog.New(logs)
	ctx := context.Background()

	a1, err := j.Reserve(ctx, Reservation{
		Spec: first, Start: 0, Segments: 10,
		Viewer: Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: first.Item},
		UserID: r.user,
	}, nil)
	if err != nil || a1.Reason != "" || a1.JobID == 0 {
		t.Fatalf("reserve = %+v, %v", a1, err)
	}

	// Simulate an older worker during a rolling upgrade claiming the reserved row
	// without clearing reserved, plus a running helper on the same worker that
	// would be preempted if ensureVersion treated the row as promotable.
	r.exec(t, `UPDATE transcode_jobs SET state = 'running', worker = 'w', lease_expires_at = now() + interval '10 seconds' WHERE id = $1`, a1.JobID)
	var helperID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, helper, state, worker, lease_expires_at)
		VALUES ($1, '{}'::jsonb, $2, 0, 0, $3, $4, 1, 1, true, 'running', 'w', now() + interval '10 seconds') RETURNING id`,
		other.Hash(), psid(9), playback.OutputVersion, other.Cost()).Scan(&helperID); err != nil {
		t.Fatal(err)
	}

	id, created, preempted, err := j.ensureVersion(ctx, first, first.Hash(), playback.OutputVersion, psid(1), 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if id != a1.JobID || created || preempted {
		t.Fatalf("ensureVersion on running reserved row = (id=%d, created=%v, preempted=%v), want (id=%d, false, false)", id, created, preempted, a1.JobID)
	}
	if stillReserved := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE id = $1 AND reserved", a1.JobID); stillReserved != 0 {
		t.Errorf("reserved flag was not cleared on running row %d", a1.JobID)
	}
	if helperState := r.state(t, helperID); helperState != "running" {
		t.Errorf("running helper state = %q, want running (must not preempt on join)", helperState)
	}
	for _, msg := range logs.msgs {
		if msg == "a conversion job was queued" {
			t.Errorf("logged phantom %q for already-running reserved row", msg)
		}
	}
}

func TestHelperClaimDoesNotBlockOnReservedViewerJobWhenWorkerHasRoom(t *testing.T) {
	ctx := context.Background()

	t.Run("worker with room for both claims helper immediately", func(t *testing.T) {
		r := newRig(t, nil)
		liveSpec := r.costSpec(t, "sdr1080")
		waitingSpec := r.costSpec(t, "sdr1080")
		oneJob := liveSpec.Cost() * 1.5
		twoJobs := liveSpec.Cost() * 2.5
		r.addNode(t, "a", oneJob, playback.OutputVersion)
		r.addNode(t, "b", twoJobs, playback.OutputVersion)
		j := r.jobs(t)

		// Live job running on worker a, with a queued helper eligible for worker b.
		if _, _, err := j.WatchFirst(ctx, Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: liveSpec.Item}, liveSpec.Hash(), 0); err != nil {
			t.Fatal(err)
		}
		liveID, _, err := j.ensure(ctx, liveSpec, liveSpec.Hash(), psid(1), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		wa := &Worker{Pool: r.pool, ID: "a", Cores: oneJob}
		if got, ok := r.claimAs(t, wa); !ok || got != liveID {
			t.Fatalf("worker a claimed (%d, %v), want %d", got, ok, liveID)
		}
		if done, err := wa.insertHelper(ctx, claimed{ID: liveID, Hash: liveSpec.Hash(), Spec: liveSpec}, 3, 12); err != nil || !done {
			t.Fatalf("insertHelper: done=%v err=%v", done, err)
		}
		if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE helper AND state = 'queued'"); n != 1 {
			t.Fatalf("%d queued helpers after insertHelper, want 1", n)
		}
		// Past the 1 s helper stagger so worker b may claim it right away.
		r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '2 seconds' WHERE helper")

		// Another viewer reserves room on the cluster (b holds both the reservation and the helper).
		res, err := j.Reserve(ctx, Reservation{
			Spec: waitingSpec, Start: 0, Segments: 10,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: waitingSpec.Item},
			UserID: r.user,
		}, nil)
		if err != nil || res.Reason != "" || res.JobID == 0 {
			t.Fatalf("reserve = %+v, %v", res, err)
		}

		wb := &Worker{Pool: r.pool, ID: "b", Cores: twoJobs}
		got, ok := r.claimAs(t, wb)
		if !ok {
			t.Fatalf("worker b refused helper while it had room beside reserved job %d", res.JobID)
		}
		if isHelper := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE id = $1 AND helper", got); isHelper != 1 {
			t.Errorf("worker b claimed job %d, want the queued helper", got)
		}
	})

	t.Run("worker without room for both protects reserved viewer job", func(t *testing.T) {
		r := newRig(t, nil)
		liveSpec := r.costSpec(t, "sdr1080")
		waitingSpec := r.costSpec(t, "sdr1080")
		oneJob := liveSpec.Cost() * 1.5 // Holds one job alone, not both the reservation and the helper.
		r.addNode(t, "a", oneJob, playback.OutputVersion)
		r.addNode(t, "b", oneJob, playback.OutputVersion)
		j := r.jobs(t)

		if _, _, err := j.WatchFirst(ctx, Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: liveSpec.Item}, liveSpec.Hash(), 0); err != nil {
			t.Fatal(err)
		}
		liveID, _, err := j.ensure(ctx, liveSpec, liveSpec.Hash(), psid(1), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		wa := &Worker{Pool: r.pool, ID: "a", Cores: oneJob}
		if got, ok := r.claimAs(t, wa); !ok || got != liveID {
			t.Fatalf("worker a claimed (%d, %v), want %d", got, ok, liveID)
		}
		if done, err := wa.insertHelper(ctx, claimed{ID: liveID, Hash: liveSpec.Hash(), Spec: liveSpec}, 3, 12); err != nil || !done {
			t.Fatalf("insertHelper: done=%v err=%v", done, err)
		}
		if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE helper AND state = 'queued'"); n != 1 {
			t.Fatalf("%d queued helpers after insertHelper, want 1", n)
		}
		r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '2 seconds' WHERE helper")

		// Another viewer reserves room on worker b, leaving no room for the helper alongside it.
		res, err := j.Reserve(ctx, Reservation{
			Spec: waitingSpec, Start: 0, Segments: 10,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: waitingSpec.Item},
			UserID: r.user,
		}, nil)
		if err != nil || res.Reason != "" || res.JobID == 0 {
			t.Fatalf("reserve = %+v, %v", res, err)
		}

		wb := &Worker{Pool: r.pool, ID: "b", Cores: oneJob}
		if got, ok := r.claimAs(t, wb); ok {
			t.Fatalf("worker b claimed helper %d, stealing room reserved for job %d", got, res.JobID)
		}
	})
}

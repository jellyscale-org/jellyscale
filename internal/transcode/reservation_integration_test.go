//go:build integration

package transcode

import (
	"context"
	"errors"
	"fmt"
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
	}, func(pgx.Tx) error { return boom }); !errors.Is(err, boom) {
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

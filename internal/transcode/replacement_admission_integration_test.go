//go:build integration

package transcode

import (
	"context"
	"sync"
	"testing"

	playback "jellyscale/internal/spec"
)

func TestReplacementReserveClaimAndHelperFlowAcrossAllThreeMechanisms(t *testing.T) {
	ctx := context.Background()

	t.Run("learned capacity fell after first admission", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "w1", 2.6, playback.OutputVersion)
		r.addNode(t, "w2", 2.6, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 2.6, class_cores = '{"live-tonemap-4k": 2.6}'::jsonb`)

		spec1 := hdr4KReencodeSpec(1)
		spec2 := hdr4KReencodeSpec(2)
		j := r.jobs(t)

		first, err := j.Reserve(ctx, Reservation{
			Spec: spec1, Start: 0, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: spec1.Item},
			UserID: r.user,
		}, nil)
		if err != nil || first.Reason != "" || first.Admitted == nil {
			t.Fatalf("first Reserve = (%+v, %v), want admitted with baseline", first, err)
		}

		// Promote and run the first playback on w1, plus a Kept helper on w2.
		if _, _, _, err := j.ensureVersion(ctx, spec1, spec1.Hash(), playback.OutputVersion, psid(1), 0, 0, false); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.claimBy(t, "w1", 2.6); !ok {
			t.Fatal("w1 did not claim first playback")
		}
		r.exec(t, "UPDATE transcode_viewers SET segment = 0 WHERE play_session_id = $1", psid(1))
		w1 := &Worker{Pool: r.pool, ID: "w1", Cores: 2.6}
		if done, noRoom, err := w1.tryHelperWith(ctx, claimed{Hash: spec1.Hash(), Spec: spec1}, 1, 4, true); err != nil || !done || noRoom {
			t.Fatalf("first helper queue: done=%v noRoom=%v err=%v", done, noRoom, err)
		}
		if _, ok := r.claimBy(t, "w2", 2.6); !ok {
			t.Fatal("w2 did not claim first helper")
		}

		// Learned capacity falls on both workers below 3.6 * 0.65 = 2.34 while
		// start_cores remains 2.6.
		r.exec(t, `UPDATE transcode_nodes SET cores = 1.95, slots = 2, class_cores = '{"live-tonemap-4k": 1.95}'::jsonb`)

		// Without Replacement, spec2 is refused NoWorkerHoldsIt.
		refused, err := j.Reserve(ctx, Reservation{
			Spec: spec2, Start: 50, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: spec2.Item},
			UserID: r.user,
		}, nil)
		if err != nil || refused.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("non-replacement Reserve = (%+v, %v), want %s", refused, err, playback.NoWorkerHoldsIt)
		}

		// With Replacement while psid(1) is still live (and its job + Kept helper
		// are running!), spec2 is admitted and reserves a job carrying admitted.
		switched, err := j.Reserve(ctx, Reservation{
			Spec: spec2, Start: 50, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: spec2.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(1),
				SpecHash:      spec1.Hash(),
				Admitted:      first.Admitted,
			},
		}, nil)
		if err != nil || switched.Reason != "" || switched.JobID == 0 {
			t.Fatalf("replacement Reserve = (%+v, %v), want admitted", switched, err)
		}

		// End the old playback (as the client does on 201), promote the new
		// reservation, and verify w1 claims it and w2 can queue + claim a helper.
		if err := j.Stop(ctx, r.user, psid(1), psid(1), ""); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := j.ensureVersion(ctx, spec2, spec2.Hash(), playback.OutputVersion, psid(2), 50, 50, false); err != nil {
			t.Fatal(err)
		}
		claimedJob, ok, err := (&Worker{Pool: r.pool, ID: "w1", Cores: 2.6}).claim(ctx)
		if err != nil || !ok || claimedJob.ID != switched.JobID || claimedJob.Admitted == nil {
			t.Fatalf("w1 claim replacement = (%+v, ok=%v, err=%v), want job %d with Admitted", claimedJob, ok, err, switched.JobID)
		}
		r.exec(t, "UPDATE transcode_viewers SET segment = 50 WHERE play_session_id = $1", psid(2))
		if done, noRoom, err := w1.tryHelperWith(ctx, claimedJob, 13, 52, true); err != nil || !done || noRoom {
			t.Fatalf("replacement helper queue: done=%v noRoom=%v err=%v", done, noRoom, err)
		}
		helperJob, ok, err := (&Worker{Pool: r.pool, ID: "w2", Cores: 2.6}).claim(ctx)
		if err != nil || !ok || !helperJob.Helper || helperJob.Hash != spec2.Hash() {
			t.Fatalf("w2 claim replacement helper = (%+v, ok=%v, err=%v), want helper of spec2", helperJob, ok, err)
		}

		// Seeking later during the replacement playback carries the baseline onto
		// the newly inserted job row so unchanged workers can still claim it.
		r.exec(t, "UPDATE transcode_viewers SET segment = 80 WHERE play_session_id = $1", psid(2))
		seekID, created, _, err := j.ensureVersion(ctx, spec2, spec2.Hash(), playback.OutputVersion, psid(2), 80, 80, false)
		if err != nil || !created {
			t.Fatalf("seek on replacement playback: id=%d created=%v err=%v", seekID, created, err)
		}
		r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled' WHERE id = $1", helperJob.ID)
		seekClaim, ok, err := (&Worker{Pool: r.pool, ID: "w1", Cores: 2.6}).claim(ctx)
		if err != nil || !ok || seekClaim.ID != seekID {
			t.Fatalf("w1 claim seek job on replacement playback = (%+v, ok=%v, err=%v), want %d", seekClaim, ok, err, seekID)
		}
	})

	t.Run("mid-film GPU restart and disabled GPU profile", func(t *testing.T) {
		r := newRig(t, nil)
		// Start g1 at 3.3 cores so fresh start=0 satisfies RestartGPUCost (3.276),
		// then lower g1 to 3.0 cores (unchanged start_cores) so the mid-film
		// replacement must rely on its admitted baseline.
		r.addNode(t, "g1", 3.3, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 3.3, gpu_decode_profiles = ARRAY['hevc10'] WHERE id = 'g1'`)

		spec1 := hdr4KReencodeSpec(1)
		spec2 := hdr4KReencodeSpec(2)
		spec3 := hdr4KReencodeSpec(3)
		j := r.jobs(t)

		first, err := j.Reserve(ctx, Reservation{
			Spec: spec1, Start: 0, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: spec1.Item},
			UserID: r.user,
		}, nil)
		if err != nil || first.Reason != "" || first.How != AdmittedOnOneWorker {
			t.Fatalf("first GPU Reserve = (%+v, %v), want one_worker", first, err)
		}
		r.exec(t, `UPDATE transcode_nodes SET cores = 3.0, slots = 3 WHERE id = 'g1'`)

		// Mid-film audio switch (Start=60: RestartGPUCost 3.276 > 3.0).
		switched, err := j.Reserve(ctx, Reservation{
			Spec: spec2, Start: 60, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: spec2.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(1),
				SpecHash:      spec1.Hash(),
				Admitted:      first.Admitted,
			},
		}, nil)
		if err != nil || switched.Reason != "" || switched.How != AdmittedOnOneWorker {
			t.Fatalf("mid-film GPU replacement Reserve = (%+v, %v), want one_worker", switched, err)
		}
		if err := j.Stop(ctx, r.user, psid(1), psid(1), ""); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := j.ensureVersion(ctx, spec2, spec2.Hash(), playback.OutputVersion, psid(2), 60, 60, false); err != nil {
			t.Fatal(err)
		}
		gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeHEVC10: true}}
		claimed2, ok, err := (&Worker{Pool: r.pool, ID: "g1", Cores: 3.0, GPU: gpu}).claim(ctx)
		if err != nil || !ok || claimed2.ID != switched.JobID {
			t.Fatalf("g1 claim mid-film GPU job = (%+v, ok=%v, err=%v), want %d", claimed2, ok, err, switched.JobID)
		}

		// Now GPU decode fails and disables hevc10 on g1 (both in memory and on row).
		gpu.disable(DecodeHEVC10)
		r.exec(t, `UPDATE transcode_nodes SET gpu_decode_profiles = '{}' WHERE id = 'g1'`)

		// A second audio switch after GPU disable still admits and claims on g1.
		switched3, err := j.Reserve(ctx, Reservation{
			Spec: spec3, Start: 80, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(3), UserID: r.user, DeviceID: psid(3), Item: spec3.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(2),
				SpecHash:      spec2.Hash(),
				Admitted:      switched.Admitted,
			},
		}, nil)
		if err != nil || switched3.Reason != "" || switched3.How != AdmittedOnOneWorker {
			t.Fatalf("post-GPU-disable replacement Reserve = (%+v, %v), want one_worker", switched3, err)
		}
		if err := j.Stop(ctx, r.user, psid(2), psid(2), ""); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := j.ensureVersion(ctx, spec3, spec3.Hash(), playback.OutputVersion, psid(3), 80, 80, false); err != nil {
			t.Fatal(err)
		}
		claimed3, ok, err := (&Worker{Pool: r.pool, ID: "g1", Cores: 3.0, GPU: gpu}).claim(ctx)
		if err != nil || !ok || claimed3.ID != switched3.JobID {
			t.Fatalf("g1 claim post-GPU-disable job = (%+v, ok=%v, err=%v), want %d", claimed3, ok, err, switched3.JobID)
		}
	})

	t.Run("shared viewer on replaced spec keeps its room busy, and slow_workers still refuses", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "w1", 2.6, playback.OutputVersion)
		r.addNode(t, "w2", 2.6, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 2.6`)

		spec1 := hdr4KReencodeSpec(1)
		spec2 := hdr4KReencodeSpec(2)
		j := r.jobs(t)

		first, err := j.Reserve(ctx, Reservation{
			Spec: spec1, Start: 0, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: spec1.Item},
			UserID: r.user,
		}, nil)
		if err != nil || first.Reason != "" {
			t.Fatalf("first Reserve = (%+v, %v)", first, err)
		}
		// A second viewer joins spec1 so psid(1) ending will NOT cancel spec1's job.
		if _, err := j.Reserve(ctx, Reservation{
			Spec: spec1, Start: 0, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(9), UserID: r.user, DeviceID: psid(9), Item: spec1.Item},
			UserID: r.user,
		}, nil); err != nil {
			t.Fatal(err)
		}
		busy, err := j.Reserve(ctx, Reservation{
			Spec: spec2, Start: 50, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: spec2.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(1),
				SpecHash:      spec1.Hash(),
				Admitted:      first.Admitted,
			},
		}, nil)
		if err != nil || busy.Reason != playback.NoWorkerWithFreeCores {
			t.Fatalf("replacement while another viewer shares spec1 = (%+v, %v), want %s", busy, err, playback.NoWorkerWithFreeCores)
		}

		// Once the other viewer stops, record spec2 as a slow pair on [w1, w2]
		// (real fall-behind): even a replacement must refuse NoWorkerHoldsIt.
		if err := j.Stop(ctx, r.user, psid(9), psid(9), ""); err != nil {
			t.Fatal(err)
		}
		r.exec(t, `INSERT INTO spec_generations (spec_hash, generation, slow_workers, slow_cause, slow_at)
			VALUES ($1, 0, ARRAY['w1', 'w2'], 'machine', now())`, spec2.Hash())
		slow, err := j.Reserve(ctx, Reservation{
			Spec: spec2, Start: 50, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: spec2.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(1),
				SpecHash:      spec1.Hash(),
				Admitted:      first.Admitted,
			},
		}, nil)
		if err != nil || slow.Reason != playback.NoWorkerHoldsIt || !slow.SlowPair {
			t.Fatalf("replacement onto recorded slow pair = (%+v, %v), want SlowPair %s", slow, err, playback.NoWorkerHoldsIt)
		}

		// Real capacity loss: remove w2 and clear slow_generations -> still refuses.
		r.exec(t, `DELETE FROM spec_generations WHERE spec_hash = $1`, spec2.Hash())
		r.exec(t, `DELETE FROM transcode_nodes WHERE id = 'w2'`)
		r.exec(t, `UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running')`)
		lost, err := j.Reserve(ctx, Reservation{
			Spec: spec2, Start: 50, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: spec2.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(1),
				SpecHash:      spec1.Hash(),
				Admitted:      first.Admitted,
			},
		}, nil)
		if err != nil || lost.Reason != playback.NoWorkerHoldsIt || lost.SlowPair {
			t.Fatalf("replacement after w2 died = (%+v, %v), want non-SlowPair %s", lost, err, playback.NoWorkerHoldsIt)
		}
	})

	t.Run("replaced playback room can be consumed at most once across overlapping and repeated Plays", func(t *testing.T) {
		r := newRig(t, nil)
		// Start high enough (5.0) that a naive double-waiver would fit TWO shared
		// 2.34 jobs (4.68 <= 5.0), then learn down to 1.95 (short of 2.34 by more than estimate noise).
		r.addNode(t, "w1", 5.0, playback.OutputVersion)
		r.addNode(t, "w2", 5.0, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 5.0, class_cores = '{"live-tonemap-4k": 5.0}'::jsonb`)

		spec1 := hdr4KReencodeSpec(1)
		spec2 := hdr4KReencodeSpec(2)
		spec3 := hdr4KReencodeSpec(3)
		j := r.jobs(t)

		first, err := j.Reserve(ctx, Reservation{
			Spec: spec1, Start: 0, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: spec1.Item},
			UserID: r.user,
		}, nil)
		if err != nil || first.Reason != "" || first.Admitted == nil {
			t.Fatalf("first Reserve = (%+v, %v), want admitted", first, err)
		}
		// Learned capacity drops below one share on both workers.
		r.exec(t, `UPDATE transcode_nodes SET cores = 1.95, slots = 2, class_cores = '{"live-tonemap-4k": 1.95}'::jsonb`)

		// Two overlapping Plays both name psid(1) as their replaced playback.
		// Under the admission lock, at most one may consume psid(1)'s room.
		startGate := make(chan struct{})
		results := make(chan Admission, 2)
		var wg sync.WaitGroup
		for _, req := range []struct {
			session string
			spec    playback.Spec
		}{
			{psid(2), spec2},
			{psid(3), spec3},
		} {
			wg.Add(1)
			go func(session string, s playback.Spec) {
				defer wg.Done()
				<-startGate
				a, err := j.Reserve(ctx, Reservation{
					Spec: s, Start: 50, Segments: 100,
					Viewer: Viewer{PlaySessionID: session, UserID: r.user, DeviceID: session, Item: s.Item},
					UserID: r.user,
					Replacement: &Replacement{
						PlaySessionID: psid(1),
						SpecHash:      spec1.Hash(),
						Admitted:      first.Admitted,
					},
				}, nil)
				if err != nil {
					t.Errorf("concurrent Reserve(%s): %v", session, err)
					return
				}
				results <- a
			}(req.session, req.spec)
		}
		close(startGate)
		wg.Wait()
		close(results)

		admittedCount, refusedCount := 0, 0
		var winnerJob int64
		for a := range results {
			if a.Reason == "" {
				admittedCount++
				winnerJob = a.JobID
			} else if a.Reason == playback.NoWorkerHoldsIt {
				refusedCount++
			} else {
				t.Errorf("unexpected concurrent refusal: %+v", a)
			}
		}
		if admittedCount != 1 || refusedCount != 1 {
			t.Fatalf("overlapping replacements of psid(1): admitted=%d refused=%d, want 1 and 1", admittedCount, refusedCount)
		}

		// A sequential repeated Play still naming psid(1) while the first
		// replacement is live is also judged as a fresh Play and refused.
		repeat, err := j.Reserve(ctx, Reservation{
			Spec: hdr4KReencodeSpec(4), Start: 60, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(4), UserID: r.user, DeviceID: psid(4), Item: spec1.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(1),
				SpecHash:      spec1.Hash(),
				Admitted:      first.Admitted,
			},
		}, nil)
		if err != nil || repeat.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("repeated replacement of psid(1) = (%+v, %v), want %s", repeat, err, playback.NoWorkerHoldsIt)
		}

		// Once the earlier replacement is cancelled while psid(1) is still live,
		// psid(1)'s room may be claimed again.
		r.exec(t, `UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = $1`, winnerJob)
		afterCancel, err := j.Reserve(ctx, Reservation{
			Spec: hdr4KReencodeSpec(4), Start: 60, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(5), UserID: r.user, DeviceID: psid(5), Item: spec1.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(1),
				SpecHash:      spec1.Hash(),
				Admitted:      first.Admitted,
			},
		}, nil)
		if err != nil || afterCancel.Reason != "" {
			t.Fatalf("replacement after earlier replacement cancelled = (%+v, %v), want admitted", afterCancel, err)
		}
	})

	t.Run("joiner switching audio while Viewer A still watches gets no learned-capacity waiver", func(t *testing.T) {
		r := newRig(t, nil)
		// Four workers start at 2.6: w1+w2 hold Viewer A's spec1, w3+w4 are idle.
		for _, id := range []string{"w1", "w2", "w3", "w4"} {
			r.addNode(t, id, 2.6, playback.OutputVersion)
		}
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 2.6, class_cores = '{"live-tonemap-4k": 2.6}'::jsonb`)

		spec1 := hdr4KReencodeSpec(1)
		spec2 := hdr4KReencodeSpec(2)
		j := r.jobs(t)

		// Viewer A starts spec1 and runs it on w1.
		viewerA, err := j.Reserve(ctx, Reservation{
			Spec: spec1, Start: 0, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: spec1.Item},
			UserID: r.user,
		}, nil)
		if err != nil || viewerA.Reason != "" {
			t.Fatalf("Viewer A Reserve = (%+v, %v)", viewerA, err)
		}
		if _, _, _, err := j.ensureVersion(ctx, spec1, spec1.Hash(), playback.OutputVersion, psid(1), 0, 0, false); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.claimBy(t, "w1", 2.6); !ok {
			t.Fatal("w1 did not claim Viewer A's job")
		}
		// Viewer B joins spec1 and receives an Admitted snapshot including w3+w4 at 2.6.
		viewerB, err := j.Reserve(ctx, Reservation{
			Spec: spec1, Start: 0, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: spec1.Item},
			UserID: r.user,
		}, nil)
		if err != nil || viewerB.Reason != "" || viewerB.Delivery != DeliveryInProgress || viewerB.Admitted == nil {
			t.Fatalf("Viewer B join Reserve = (%+v, %v), want DeliveryInProgress with Admitted", viewerB, err)
		}

		// Learned capacity falls below 2.34 on all four workers (even idle w3 and w4).
		r.exec(t, `UPDATE transcode_nodes SET cores = 1.95, slots = 2, class_cores = '{"live-tonemap-4k": 1.95}'::jsonb`)

		// Viewer B switches audio while Viewer A still watches spec1: releases
		// zero capacity, so must NOT use the waiver on w3/w4 -> refused honestly.
		switched, err := j.Reserve(ctx, Reservation{
			Spec: spec2, Start: 40, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(3), UserID: r.user, DeviceID: psid(3), Item: spec2.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(2),
				SpecHash:      spec1.Hash(),
				Admitted:      viewerB.Admitted,
			},
		}, nil)
		if err != nil || switched.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("joiner switch while Viewer A watches = (%+v, %v), want %s", switched, err, playback.NoWorkerHoldsIt)
		}

		// If real free capacity exists (a capable w5 joins), Viewer B's switch
		// succeeds honestly as a fresh Play.
		r.addNode(t, "w5", 4.0, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 4.0, class_cores = '{"live-tonemap-4k": 4.0}'::jsonb WHERE id = 'w5'`)
		admitted, err := j.Reserve(ctx, Reservation{
			Spec: spec2, Start: 40, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(3), UserID: r.user, DeviceID: psid(3), Item: spec2.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(2),
				SpecHash:      spec1.Hash(),
				Admitted:      viewerB.Admitted,
			},
		}, nil)
		if err != nil || admitted.Reason != "" || admitted.How != AdmittedOnOneWorker {
			t.Fatalf("joiner switch with capable w5 = (%+v, %v), want admitted on w5", admitted, err)
		}
	})

	t.Run("replacement helper does not over-commit a worker holding another viewer's job", func(t *testing.T) {
		r := newRig(t, nil)
		for _, id := range []string{"w1", "w2", "w3"} {
			r.addNode(t, id, 3.5, playback.OutputVersion)
		}
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 3.5, class_cores = '{"live-tonemap-4k": 3.5}'::jsonb`)

		spec1 := hdr4KReencodeSpec(1)
		spec2 := hdr4KReencodeSpec(2)
		otherSpec := r.costSpec(t, "sdr1080")
		j := r.jobs(t)

		first, err := j.Reserve(ctx, Reservation{
			Spec: spec1, Start: 0, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(1), UserID: r.user, DeviceID: psid(1), Item: spec1.Item},
			UserID: r.user,
		}, nil)
		if err != nil || first.Reason != "" {
			t.Fatalf("first Reserve = (%+v, %v)", first, err)
		}

		// Learned capacity drops below 2.34 on all three workers while start_cores stays 3.5.
		r.exec(t, `UPDATE transcode_nodes SET cores = 1.95, slots = 2, class_cores = '{"live-tonemap-4k": 1.95, "live-sdr-hd": 1.95}'::jsonb`)

		// Another viewer holds a 1.0-cost job on w3 (3.5 - 1.0 = 2.5 >= 2.34 if
		// waiver applied on w3, but real free is 1.95 - 1.0 = 0.95 < 2.34).
		otherJob := r.addJob(t, otherSpec, "running", "w3", false, 0)
		r.exec(t, `UPDATE transcode_jobs SET cost = 1.0 WHERE id = $1`, otherJob)

		// Replacement admits on idle (w1, w2), not w3.
		switched, err := j.Reserve(ctx, Reservation{
			Spec: spec2, Start: 50, Segments: 100,
			Viewer: Viewer{PlaySessionID: psid(2), UserID: r.user, DeviceID: psid(2), Item: spec2.Item},
			UserID: r.user,
			Replacement: &Replacement{
				PlaySessionID: psid(1),
				SpecHash:      spec1.Hash(),
				Admitted:      first.Admitted,
			},
		}, nil)
		if err != nil || switched.Reason != "" {
			t.Fatalf("replacement Reserve with idle w1+w2 and busy w3 = (%+v, %v)", switched, err)
		}
		if err := j.Stop(ctx, r.user, psid(1), psid(1), ""); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := j.ensureVersion(ctx, spec2, spec2.Hash(), playback.OutputVersion, psid(2), 50, 50, false); err != nil {
			t.Fatal(err)
		}
		claimed2, ok, err := (&Worker{Pool: r.pool, ID: "w1", Cores: 3.5}).claim(ctx)
		if err != nil || !ok || claimed2.ID != switched.JobID {
			t.Fatalf("w1 claim replacement = (%+v, ok=%v, err=%v)", claimed2, ok, err)
		}
		r.exec(t, "UPDATE transcode_viewers SET segment = 50 WHERE play_session_id = $1", psid(2))

		// Remove w2 so only w3 (holding another viewer's job) remains: helper
		// must NOT be queued onto w3 via waiver.
		r.exec(t, `DELETE FROM transcode_nodes WHERE id = 'w2'`)
		w1 := &Worker{Pool: r.pool, ID: "w1", Cores: 3.5}
		if done, noRoom, err := w1.tryHelperWith(ctx, claimed2, 13, 52, true); err != nil || !done || !noRoom {
			t.Fatalf("tryHelperWith onto busy w3: done=%v noRoom=%v err=%v, want noRoom=true", done, noRoom, err)
		}

		// Restore idle w2: helper queues and w2 claims it cleanly, while w3 stays untouched.
		r.addNode(t, "w2", 1.95, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 3.5, class_cores = '{"live-tonemap-4k": 1.95}'::jsonb WHERE id = 'w2'`)
		if done, noRoom, err := w1.tryHelperWith(ctx, claimed2, 13, 52, true); err != nil || !done || noRoom {
			t.Fatalf("tryHelperWith with idle w2 restored: done=%v noRoom=%v err=%v, want queued", done, noRoom, err)
		}
		if _, ok, err := (&Worker{Pool: r.pool, ID: "w3", Cores: 3.5}).claim(ctx); err != nil || ok {
			t.Fatalf("busy w3 claimed replacement helper: ok=%v err=%v, want false", ok, err)
		}
		helperClaim, ok, err := (&Worker{Pool: r.pool, ID: "w2", Cores: 3.5}).claim(ctx)
		if err != nil || !ok || !helperClaim.Helper || helperClaim.Hash != spec2.Hash() {
			t.Fatalf("idle w2 claim replacement helper = (%+v, ok=%v, err=%v), want helper of spec2", helperClaim, ok, err)
		}
	})
}

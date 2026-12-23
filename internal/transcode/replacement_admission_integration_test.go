//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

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
		r.exec(t, `UPDATE transcode_nodes SET cores = 2.25, slots = 3, class_cores = '{"live-tonemap-4k": 2.25}'::jsonb`)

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
		r.addNode(t, "g1", 3.0, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET start_cores = 3.0, gpu_decode_profiles = ARRAY['hevc10'] WHERE id = 'g1'`)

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
		_ = time.Second
	})
}

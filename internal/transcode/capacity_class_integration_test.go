//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A worker publishes its per-class capacity ratings, and admission
// prices a job against its class's figure and the overall cores.

func TestAWorkerRegistrationPublishesAllClassRatings(t *testing.T) {
	r := newRig(t, nil)
	w, _ := r.learner(t, idleKernelOn(8), nil)
	waitFor(t, "the worker to register", learnHang, func() bool { return r.count(t, "SELECT count(*) FROM transcode_nodes WHERE id = $1", w.ID) == 1 })
	var raw []byte
	if err := r.pool.QueryRow(context.Background(), "SELECT class_cores FROM transcode_nodes WHERE id = $1", w.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var classes map[string]float64
	if err := json.Unmarshal(raw, &classes); err != nil {
		t.Fatal(err)
	}
	want := playback.CapacityClasses()
	if len(classes) != len(want) {
		t.Fatalf("registered %d class ratings (%v), want %d", len(classes), classes, len(want))
	}
	for _, class := range want {
		if got := classes[class]; math.Abs(got-4) > 1e-9 {
			t.Errorf("registered class %q at %g, want its start 4", class, got)
		}
	}
}

// A worker's row carries what its rehearsal and its unproven start say, and admission reads both from it.
func TestAdmissionDoubtsWhatAWorkersRowSaysIsUnproven(t *testing.T) {
	t.Run("a tone map rehearsal far below real time", func(t *testing.T) {
		r := newRig(t, nil)
		r.learner(t, &fakeKernel{cpus: 16, demand: 0.25, rehearse: 0.5}, nil)
		if reason, text := r.refusal(t, r.costSpec(t, "hdr4k"), "device-1"); reason != playback.NoWorkerHoldsIt {
			t.Errorf("4K HDR tone map: reason %q (%s), want %s", reason, text, playback.NoWorkerHoldsIt)
		}
		if reason, text := r.refusal(t, r.costSpec(t, "sdr1080"), "device-1"); reason != "" {
			t.Errorf("1080p SDR on the same worker is refused (%s): %s", reason, text)
		}
	})
	t.Run("a start no job has supported", func(t *testing.T) {
		r := newRig(t, nil)
		r.learner(t, idleKernelOn(16), nil) // It starts at 8 cores, room for two dearest jobs.
		j := r.jobs(t)
		for n, want := range []string{"", playback.NoWorkerWithFreeCores} {
			spec := hdr4KReencodeSpec(n + 1)
			got, err := j.Reserve(context.Background(), Reservation{Spec: spec, Segments: 100, UserID: r.user,
				Viewer: Viewer{PlaySessionID: psid(n + 1), UserID: r.user, DeviceID: psid(n + 1), Item: spec.Item}}, nil)
			if err != nil || got.Reason != want {
				t.Errorf("4K HDR tone map %d: %+v err %v, want reason %q", n+1, got, err, want)
			}
		}
	})
}

func TestAdmissionPricesAJobByItsClassRatingFromTheWorkerRow(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, class_cores = '{"live-tonemap-4k": 2.64, "live-sdr-hd": 4}'::jsonb WHERE id = 'a'`)
	hdr4k := r.costSpec(t, "hdr4k")
	reason, text := r.refusal(t, hdr4k, "device-1")
	if reason != playback.NoWorkerHoldsIt {
		t.Fatalf("4K HDR tone map on a worker rated 2.64 for it: reason %q (%s), want %s", reason, text, playback.NoWorkerHoldsIt)
	}
	if !strings.Contains(text, "3.6") || !strings.Contains(text, "2.64") {
		t.Errorf("the refusal does not give the job's cost 3.6 and the class rating 2.64: %s", text)
	}
	if reason, text := r.refusal(t, r.costSpec(t, "sdr1080"), "device-1"); reason != "" {
		t.Errorf("1080p SDR on the same worker is refused (%s): %s", reason, text)
	}
	// A class the row never published counts its start.
	r.exec(t, `UPDATE transcode_nodes SET class_cores = '{"live-sdr-hd": 4}'::jsonb WHERE id = 'a'`)
	if admission, err := r.jobs(t).LookAt(context.Background(), hdr4k, -1, r.user, "device-1"); err != nil {
		t.Fatal(err)
	} else if admission.Reason != "" || admission.How != AdmittedOnOneWorker {
		t.Errorf("4K HDR tone map with its class missing from the row: %+v, want admitted on one worker at its start 4", admission)
	}
	// A class rating never admits above the overall learned figure.
	r.exec(t, `UPDATE transcode_nodes SET cores = 2, slots = 2, class_cores = '{"live-tonemap-4k": 4}'::jsonb WHERE id = 'a'`)
	if reason, text := r.refusal(t, hdr4k, "device-1"); reason != playback.NoWorkerHoldsIt {
		t.Fatalf("4K HDR tone map against overall 2 and class 4: reason %q (%s), want %s", reason, text, playback.NoWorkerHoldsIt)
	}
	// A pair of workers rated 2.64 each holds the play shared, and the
	// admission counts the class's figures.
	r.exec(t, `UPDATE transcode_nodes SET cores = 4, slots = 4, start_cores = 4, class_cores = '{"live-tonemap-4k": 2.64, "live-sdr-hd": 4}'::jsonb WHERE id = 'a'`)
	r.addNode(t, "b", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, class_cores = '{"live-tonemap-4k": 2.64, "live-sdr-hd": 4}'::jsonb WHERE id = 'b'`)
	admission, err := r.jobs(t).LookAt(context.Background(), hdr4k, -1, r.user, "device-1")
	if err != nil {
		t.Fatal(err)
	}
	if admission.Reason != "" || admission.How != AdmittedShared || len(admission.Capacities) != 2 ||
		math.Abs(admission.Capacities[0]-2.64) > 1e-9 || math.Abs(admission.Capacities[1]-2.64) > 1e-9 || math.Abs(admission.Most-2.64) > 1e-9 {
		t.Errorf("4K HDR tone map on a pair rated 2.64 each: %+v, want shared with capacities 2.64", admission)
	}
}

func TestASlowJobsHelperIsStoredSharedAndCanBeClaimedByAShare(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", 4, playback.OutputVersion)
	r.addNode(t, "b", 2.5, playback.OutputVersion)
	spec, parent := r.running(t, "hdr4k", "a")
	r.watchedBy(t, spec, "device")
	w := &Worker{Pool: r.pool, ID: "a", Cores: 4}
	job := claimed{ID: parent, Hash: spec.Hash(), Spec: spec}
	if done, noRoom, err := w.tryHelperWith(context.Background(), job, 3, 12, false); err != nil || !done || !noRoom {
		t.Fatalf("full-cost helper on a worker with 2.5 free: done %v noRoom %v err %v; want refused for room", done, noRoom, err)
	}
	if n := r.helperRowsAll(t); n != 0 {
		t.Fatalf("%d helper rows with room only for a share, want none", n)
	}
	if done, noRoom, err := w.tryHelperWith(context.Background(), job, 3, 12, true); err != nil || !done || noRoom {
		t.Fatalf("shared helper: done %v noRoom %v err %v; want queued", done, noRoom, err)
	}
	var helper int64
	var shared bool
	if err := r.pool.QueryRow(context.Background(), "SELECT id, shared FROM transcode_jobs WHERE helper AND state = 'queued'").Scan(&helper, &shared); err != nil {
		t.Fatal(err)
	}
	if !shared {
		t.Error("the slow job's helper row is not marked shared")
	}
	if id, ok := r.claimBy(t, "b", 2.5); !ok || id != helper {
		t.Fatalf("worker b with 2.5 cores claimed %d, %v; want the shared helper %d", id, ok, helper)
	}
	if got := r.state(t, helper); got != "running" {
		t.Errorf("the shared helper is %s, want running", got)
	}
}

func TestASlowJobAsksForASharedHelperThroughAskForHelp(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", 4, playback.OutputVersion)
	r.addNode(t, "b", 2.5, playback.OutputVersion)
	spec, parent := r.running(t, "hdr4k", "a")
	r.watchedBy(t, spec, "device")
	r.exec(t, "UPDATE transcode_viewers SET segment = 0 WHERE spec_hash = $1", spec.Hash())
	w := &Worker{Pool: r.pool, ID: "a", Segments: r.segments}
	reason, err := w.askForHelp(context.Background(), claimed{ID: parent, Hash: spec.Hash(), Spec: spec}, true, 0, playback.EncodedLayout(900_000_000))
	if err != nil || reason != "" {
		t.Fatalf("askForHelp: reason %q err %v, want a shared helper queued", reason, err)
	}
	var helper int64
	var shared bool
	if err := r.pool.QueryRow(context.Background(), "SELECT id, shared FROM transcode_jobs WHERE helper AND state = 'queued'").Scan(&helper, &shared); err != nil {
		t.Fatal(err)
	}
	if !shared {
		t.Error("askForHelp queued a slow job's helper without shared = true")
	}
}

func TestAHelperWaitsBehindAQueuedViewerJobByThatJobsClassRating(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, class_cores = '{"live-sdr-hd": 4, "live-tonemap-4k": 2}'::jsonb WHERE id = 'a'`)
	viewerSpec := r.costSpec(t, "hdr4k")
	helperSpec := r.costSpec(t, "sdr1080")
	viewer := r.addJob(t, viewerSpec, "queued", "", false, time.Second)
	helper := r.addJob(t, helperSpec, "queued", "", true, 2*time.Second)
	r.exec(t, "UPDATE transcode_jobs SET cost = $2 WHERE id = $1", viewer, viewerSpec.Cost())
	r.exec(t, "UPDATE transcode_jobs SET cost = $2 WHERE id = $1", helper, helperSpec.Cost())
	if id, ok := r.claimAs(t, &Worker{Pool: r.pool, ID: "a", Cores: 4}); !ok || id != helper {
		t.Errorf("claim got job %d (%v), want the helper %d: the queued viewer job does not fit this worker's class rating", id, ok, helper)
	}
}

func TestUndecodableSpecIsToleratedByReadCapacityAndMakeRoom(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", 4, playback.OutputVersion)
	var id int64
	if err := r.pool.QueryRow(context.Background(), `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, state)
		VALUES ('bad', '"not a spec"'::jsonb, 'owner', 0, 0, $1, 0.8, 1, 1, 'queued') RETURNING id`, playback.OutputVersion).Scan(&id); err != nil {
		t.Fatal(err)
	}
	_, jobs, err := readCapacity(context.Background(), r.pool, capQuery{Filter: "true", Queue: queueTimeout, Reserve: reserveTimeout})
	if err != nil {
		t.Fatalf("readCapacity on an undecodable spec: %v", err)
	}
	found := false
	for _, job := range jobs {
		if job.ID == id {
			found = true
			if job.Class != "" || job.GPUCost != 0 || job.RestartGPUCost != 0 {
				t.Errorf("undecodable job read class %q GPU prices %g/%g, want no class or GPU price", job.Class, job.GPUCost, job.RestartGPUCost)
			}
		}
	}
	if !found {
		t.Fatal("readCapacity did not return the undecodable queued job")
	}
	if err := r.jobs(t).makeRoom(context.Background(), id); err != nil {
		t.Errorf("makeRoom on an undecodable spec: %v", err)
	}
}

//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// JEL-300: a worker publishes its per-class capacity ratings, and admission
// prices a job against its class's figure rather than only the overall cores.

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
	if admission, err := r.jobs(t).Admit(context.Background(), hdr4k, r.user, "device-1"); err != nil {
		t.Fatal(err)
	} else if admission.Reason != "" || admission.How != AdmittedOnOneWorker {
		t.Errorf("4K HDR tone map with its class missing from the row: %+v, want admitted on one worker at its start 4", admission)
	}
	// A pair of workers rated 2.64 each holds the play shared, and the
	// admission counts the class's figures.
	r.exec(t, `UPDATE transcode_nodes SET class_cores = '{"live-tonemap-4k": 2.64, "live-sdr-hd": 4}'::jsonb WHERE id = 'a'`)
	r.addNode(t, "b", 4, playback.OutputVersion)
	r.exec(t, `UPDATE transcode_nodes SET start_cores = 4, class_cores = '{"live-tonemap-4k": 2.64, "live-sdr-hd": 4}'::jsonb WHERE id = 'b'`)
	admission, err := r.jobs(t).Admit(context.Background(), hdr4k, r.user, "device-1")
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

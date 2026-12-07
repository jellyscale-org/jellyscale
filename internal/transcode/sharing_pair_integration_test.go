//go:build integration

package transcode

import (
	"context"
	"fmt"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// D-046, D-066 and the shared play's one reservation: a play no worker holds alone is admitted on two workers each with
// 0.65 of its cost free, and a play no pair could hold is refused before any job is written. A queued shared play
// reserves that share once on each of the two workers it will use, so neither a newcomer that would fit in what is
// left nor a second viewer sees a whole worker free.

// The pair test behind Play: two workers too small alone and together are refused with no job, two that can hold the
// play are admitted shared, a pair with one worker full is busy rather than too slow, and exactly 0.65 of the cost on
// each worker is the line.
func TestASharedPlayIsAdmittedOnAPairAndRefusedWhenNoPairCouldHoldIt(t *testing.T) {
	cases := []struct {
		name   string
		nodes  func(t *testing.T, r *rig)
		reason string
		shared bool
	}{
		{"two workers below 0.65 of the cost", func(t *testing.T, r *rig) {
			r.addNode(t, "a", 2.05, playback.OutputVersion)
			r.addNode(t, "b", 2.05, playback.OutputVersion)
		}, playback.NoPairFastEnough, false},
		{"one worker below 0.65 of the cost", func(t *testing.T, r *rig) {
			r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
		}, playback.NoPairFastEnough, false},
		{"two workers that ask for no helpers", func(t *testing.T, r *rig) {
			r.addHelperlessNode(t, "a", sharedCapacity)
			r.addHelperlessNode(t, "b", sharedCapacity)
		}, playback.NoPairFastEnough, false},
		{"two workers at exactly 0.65 of the cost", func(t *testing.T, r *rig) {
			r.addNode(t, "a", 2.08, playback.OutputVersion)
			r.addNode(t, "b", 2.08, playback.OutputVersion)
		}, "", true},
		{"two workers just under it", func(t *testing.T, r *rig) {
			r.addNode(t, "a", 2.0, playback.OutputVersion)
			r.addNode(t, "b", 2.0, playback.OutputVersion)
		}, playback.NoPairFastEnough, false},
		{"a pair that could hold it with one worker full", func(t *testing.T, r *rig) {
			r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
			r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
			r.running(t, "hdr4k", "b")
		}, playback.NoWorkerWithFreeCores, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			c.nodes(t, r)
			spec := r.costSpec(t, "hdr4k")
			reason, text := r.refusal(t, spec, "device")
			if reason != c.reason {
				t.Fatalf("reason %q (%s), want %q", reason, text, c.reason)
			}
			if c.shared {
				return
			}
			if jobs := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1", spec.Hash()); jobs != 0 {
				t.Errorf("a refused play queued %d jobs", jobs)
			}
			if !strings.Contains(text, "3.2") {
				t.Errorf("the refusal %q does not give the play's cost, 3.2", text)
			}
			// Every worker's capacity is in the line, so the operator sees how short the cluster is.
			for _, node := range r.nodes(t) {
				if !strings.Contains(text, fmt.Sprintf("%.2f", node)) {
					t.Errorf("the refusal %q does not give a worker's %.2f cores", text, node)
				}
			}
		})
	}
}

// nodes is the capacity of every worker row the test made, from the database.
func (r *rig) nodes(t *testing.T) []float64 {
	t.Helper()
	rows, err := r.pool.Query(context.Background(), "SELECT cores::float8 FROM transcode_nodes ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var found []float64
	for rows.Next() {
		var cores float64
		if err := rows.Scan(&cores); err != nil {
			t.Fatal(err)
		}
		found = append(found, cores)
	}
	return found
}

// A shared play left queued has taken 0.65 of its cost on each of the two workers it will use: a small play that fits
// in what is left is admitted, one that needs more is busy, a second viewer of another film is busy, and a second
// viewer of the same film joins the queued job without a row of its own.
func TestAQueuedSharedPlayReservesAShareOnEachOfItsTwoWorkers(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
	r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
	spec := r.costSpec(t, "hdr4k")
	r.wantOffered(t, spec)
	if _, _, err := r.jobs(t).ensure(context.Background(), spec, spec.Hash(), psid(0), 0, 0); err != nil {
		t.Fatal(err)
	}
	if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'queued' AND NOT helper"); got != 1 {
		t.Fatalf("%d queued viewer jobs, want the one shared play", got)
	}
	// What is free on each worker is 2.72 - 2.08 = 0.64: a 0.8 play's share, 0.52, fits on both; a 1.6 play's share,
	// 1.04, fits on neither. A ledger that charged the whole 3.2 on one would leave 2.72 on the other and admit it.
	if reason, text := r.refusal(t, r.costSpec(t, "sdr1080"), "device"); reason != "" {
		t.Errorf("a 0.8 play is refused beside a queued shared play: %q %s", reason, text)
	}
	if reason, text := r.refusal(t, r.costSpec(t, "sdr4k"), "device"); reason != playback.NoWorkerWithFreeCores {
		t.Errorf("a 1.6 play: reason %q (%s), want %s: the shares are taken", reason, text, playback.NoWorkerWithFreeCores)
	}
	if reason, text := r.refusal(t, r.costSpec(t, "hdr4k"), "device"); reason != playback.NoWorkerWithFreeCores {
		t.Errorf("a second 3.2 film: reason %q (%s), want %s", reason, text, playback.NoWorkerWithFreeCores)
	}

	before := r.count(t, "SELECT count(*) FROM transcode_jobs")
	if reason, text := r.refusal(t, spec, "device-2"); reason != "" {
		t.Errorf("another viewer of the same film is refused: %q %s", reason, text)
	}
	if _, _, err := r.jobs(t).ensure(context.Background(), spec, spec.Hash(), psid(1), 0, 0); err != nil {
		t.Fatal(err)
	}
	if after := r.count(t, "SELECT count(*) FROM transcode_jobs"); after != before {
		t.Errorf("a second viewer of the same film started %d jobs, want to join the queued one", after-before)
	}

	// The queued play is then claimed and runs.
	w := &Worker{Pool: r.pool, ID: "a", Cores: sharedCapacity}
	if id, ok := r.claimAs(t, w); !ok || id == 0 {
		t.Fatal("the shared play's job was not claimed by the worker that holds its share")
	}
	if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND worker = 'a'"); got != 1 {
		t.Errorf("%d jobs run on a, want the shared play's own", got)
	}
}

// A play one worker holds keeps its whole cost on that worker and nothing on another: a second play that would fit
// only in the difference between a whole charge and a share is refused.
func TestAPlayOneWorkerHoldsTakesItsWholeCostOnThatWorkerOnly(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", 4, playback.OutputVersion)
	r.addNode(t, "b", 1.1, playback.OutputVersion)
	spec, _ := r.running(t, "hdr4k", "a")
	r.watchedBy(t, spec, "device-1")
	// b has 1.1 free, enough for a 1.6 play's share but not for a's; a has 0.8 free. A ledger that charged the running
	// 3.2 as a share, 2.08, would leave 1.92 on a and admit the pair.
	reason, text := r.refusal(t, r.costSpec(t, "sdr4k"), "device-2")
	if reason != playback.NoWorkerWithFreeCores {
		t.Errorf("reason %q (%s), want %q: the whole 3.2 is held on a", reason, text, playback.NoWorkerWithFreeCores)
	}
}

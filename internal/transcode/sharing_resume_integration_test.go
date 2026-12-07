//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A newcomer takes the fewest helpers that make its job fit, and the ones furthest ahead first: a helper's chunk far
// ahead of its viewer is the least missed, and one stop is enough here. The film's own job is never the one stopped.
func TestANewcomerStopsTheFewestHelpersFurthestAheadAndNeverTheFilmsOwnJob(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "w", 6, playback.OutputVersion)
	_, watching := r.running(t, "hdr4k", "w") // 3.2 held, 0.8 free.
	helperSpec := r.costSpec(t, "sdr1080")
	near := r.addJob(t, helperSpec, "running", "w", true, 0)
	far := r.addJob(t, helperSpec, "running", "w", true, 0)
	r.startsAt(t, near, 4)
	r.startsAt(t, far, 12)
	// The newcomer needs 1.6; one helper's 0.8 makes it fit, and the one at segment 12 is the one to stop.
	newcomer := r.costSpec(t, "sdr4k")
	if _, _, err := r.jobs(t).ensure(context.Background(), newcomer, newcomer.Hash(), psid(0), 0, 0); err != nil {
		t.Fatal(err)
	}
	if got := r.state(t, far); got != "cancelled" {
		t.Errorf("the helper furthest ahead is %s, want cancelled", got)
	}
	if got := r.state(t, near); got != "running" {
		t.Errorf("the helper nearer the viewer is %s, want left running: one stop was enough", got)
	}
	if got := r.state(t, watching); got != "running" {
		t.Errorf("the film's own job is %s, want running", got)
	}
}

// A stopped helper is replaced at the film's own job's next beat when a share is free again, and the film's own job is
// not restarted for it: the same row goes on, and what the helper stored stays.
func TestAStoppedHelperIsAskedForAgainWithoutRestartingTheFilmsOwnJob(t *testing.T) {
	slow(t)
	r := newRig(t, nil)
	// Two workers with two cores each: the film's own job takes 0.8 of one, its two helpers 1.6 of the other, and a
	// 1.6-core newcomer has no room until a helper's share is freed.
	r.workers(t, 2, 2, 6, r.ownStore(t))
	j := r.jobs(t)
	played := r.playInBackground(t, j, psid(0))
	waitFor(t, "the film's own job and two helpers", 60*time.Second, func() bool {
		return len(running(r.jobsOf(t, r.hash))) == 3 && r.helperRows(t, "running") == 2
	})
	own := job{}
	for _, each := range r.jobsOf(t, r.hash) {
		if each.Start == 0 && !r.isHelper(t, each.ID) {
			own = each
		}
	}
	if own.ID == 0 {
		t.Fatalf("no own job of the film: %+v", r.jobsOf(t, r.hash))
	}
	// A second viewer takes one helper's slot.
	spec := r.costSpec(t, "sdr4k")
	if _, err := r.firstSegment(j, spec, spec.Hash(), psid(1)); err != nil {
		t.Fatalf("the newcomer got no first segment: %v", err)
	}
	if n := r.helperRows(t, "cancelled"); n < 1 {
		t.Fatalf("no helper was stopped for the newcomer: %+v", r.jobsOf(t, r.hash))
	}
	// The newcomer leaves, and the share it took is free again.
	if err := j.Stop(context.Background(), r.user, psid(1), "", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a helper again at the film's next beat", 60*time.Second, func() bool {
		for _, each := range running(r.jobsOf(t, r.hash)) {
			if each.ID > own.ID && r.isHelper(t, each.ID) {
				return true
			}
		}
		return false
	})
	if got := r.state(t, own.ID); got != "running" {
		t.Errorf("the film's own job is %s, want still the one running", got)
	}
	select {
	case <-played:
	case <-time.After(150 * time.Second):
		t.Fatalf("the film never played to its end: %+v", r.jobsOf(t, r.hash))
	}
	for n := 0; n < filmSegments; n++ {
		if !r.stored(n) {
			t.Errorf("segment %d was never made", n)
		}
	}
}

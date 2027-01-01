//go:build integration

package transcode

import (
	"context"
	"testing"

	playback "jellyscale/internal/spec"
)

// reserve is a Play of the rig's spec that begins at segment start.
func (r *rig) reserve(t *testing.T, j *Jobs, psid string, start int) {
	t.Helper()
	a, err := j.Reserve(context.Background(), Reservation{Spec: r.spec, Start: start, Segments: 30, Viewer: r.viewer(psid), UserID: r.user}, nil)
	if err != nil || a.Reason != "" || a.JobID == 0 {
		t.Fatalf("reserve = %+v, %v; want admitted", a, err)
	}
}

// An earlier play left the first pieces in the store. The next play reads them from there, so its reserved job is
// first asked for the piece past them, and starts there: a job that started where it was reserved would remake a
// stored piece, stop at the one after it and leave the viewer waiting on a second job.
func TestASecondPlayBeginsWhereTheFirstPiecesAreAlreadyStored(t *testing.T) {
	r := newRig(t, nil)
	r.storedRun(t, 0, 0, 2)
	r.worker(t, nil)
	j := r.jobs(t)
	r.reserve(t, j, psid(0), 0)
	for n := range 3 {
		if _, err := r.fetch(t, j, psid(0), n); err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
	}
	if rows := r.rows(t); len(rows) != 1 || rows[0].Start != 2 {
		t.Fatalf("jobs = %+v, want one that starts at segment 2", rows)
	}
}

// A promoted reservation starts at the first piece the store does not hold, from where it was reserved up to the
// piece asked for.
func TestAPromotedReservationStartsAtTheFirstPieceNotStored(t *testing.T) {
	for _, c := range []struct {
		name                 string
		reserved, generation int
		stored               []int
		joins                bool
		asked, wantStart     int
	}{
		{name: "a resumed play", reserved: 5, stored: []int{5, 6}, asked: 7, wantStart: 7},
		// Requests arrive out of order: the later piece asked first leaves no earlier one unmade.
		{name: "a piece missing below the one asked for", stored: []int{0}, asked: 2, wantStart: 1},
		{name: "a piece missing at the reserved start", stored: []int{1}, asked: 2, wantStart: 0},
		{name: "pieces of another generation", generation: 1, stored: []int{0, 1}, asked: 2, wantStart: 0},
		{name: "a playback that joined the reservation asks first", stored: []int{0, 1}, joins: true, asked: 2, wantStart: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.sweptElsewhere(t)
			for _, n := range c.stored {
				putSized(t, r.segments, pieceKey(r.hash, c.generation, n), 1000)
			}
			r.addNode(t, "w", 64, playback.OutputVersion)
			j := r.jobs(t)
			asks := psid(0)
			r.reserve(t, j, psid(0), c.reserved)
			if c.joins {
				asks = psid(1)
				r.reserve(t, j, asks, c.reserved)
			}
			if err := j.Watch(context.Background(), r.viewer(asks), r.hash, c.asked); err != nil {
				t.Fatal(err)
			}
			if _, _, err := j.ensure(context.Background(), r.spec, r.hash, asks, c.asked, c.asked); err != nil {
				t.Fatal(err)
			}
			if rows := r.rows(t); len(rows) != 1 || rows[0].Start != c.wantStart || rows[0].Next != c.wantStart {
				t.Fatalf("jobs = %+v, want one that starts at segment %d", rows, c.wantStart)
			}
		})
	}
}

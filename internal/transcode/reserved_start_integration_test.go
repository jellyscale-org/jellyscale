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

// A job decoded on the GPU costs more away from the film's start than the room its reservation held, and another play
// may have taken the rest. It moves past the stored pieces only where both plays can then still be claimed; background
// work gives way to it.
func TestAPromotedReservationMovesOffTheFilmsStartOnlyWhereItCanStillBeClaimed(t *testing.T) {
	for _, c := range []struct {
		name      string
		cores     float64
		other     string // What else the worker holds: a play's job, claimed before this one is asked for or after, or a helper.
		wantStart int
		doubted   bool // A start-up rehearsal says the worker is too slow for the film.
	}{
		// The film holds 2.628 cores at its start and needs 3.276 past it, beside 0.8 for the other job,
		// or 3.276 for a helper of its own.
		{"the room left is a running play's", 3.8, "running", 0, false},
		{"the room left is a play's that has not asked yet", 3.8, "reserved", 0, false},
		{"the restart price fits", 4.5, "running", 1, false},
		{"the room left is a helper's", 3.8, "helper", 1, false},
		{"the room left is the film's own helper's, which stays", 6.2, "own helper", 0, false},
		{"the worker is in doubt, so no helper would be stopped", 3.8, "helper", 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.sweptElsewhere(t)
			r.addNode(t, "g", c.cores, playback.OutputVersion)
			r.exec(t, "UPDATE transcode_nodes SET gpu_decode_profiles = '{hevc10}' WHERE id = 'g'")
			j := r.jobs(t)
			plays := func(spec playback.Spec, viewer Viewer) int64 {
				t.Helper()
				a, err := j.Reserve(context.Background(), Reservation{Spec: spec, Segments: 30, Viewer: viewer, UserID: r.user}, nil)
				if err != nil || a.Reason != "" || a.JobID == 0 {
					t.Fatalf("reserve = %+v, %v; want admitted", a, err)
				}
				return a.JobID
			}
			// asks is the viewer's ask for a piece of its play, and the worker's claim of the job that makes it.
			asks := func(spec playback.Spec, viewer Viewer, n int, job int64) {
				t.Helper()
				if err := j.Watch(context.Background(), viewer, spec.Hash(), n); err != nil {
					t.Fatal(err)
				}
				if _, _, err := j.ensure(context.Background(), spec, spec.Hash(), viewer.PlaySessionID, n, n); err != nil {
					t.Fatal(err)
				}
				// A worker claims at the profiles it holds itself, whatever its row says.
				w := &Worker{Pool: r.pool, ID: "g", Cores: c.cores, GPU: &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeHEVC10: true}}}
				if got, ok, err := w.claim(context.Background()); err != nil || !ok || got.ID != job {
					t.Errorf("the worker claimed job %d (%v, %v), want %d: its viewer waits on a job no worker takes", got.ID, ok, err, job)
				}
			}
			film, short := gpuHDRSpec(t, r), r.costSpec(t, "sdr1080")
			second := r.viewer(psid(1))
			second.DeviceID = "another device"
			first := plays(film, r.viewer(psid(0)))
			var other int64
			switch c.other {
			case "helper":
				r.addJob(t, short, "running", "g", true, 0)
			case "own helper": // Far ahead of the viewer who asks, as another viewer's helper is.
				r.exec(t, "UPDATE transcode_jobs SET start_segment = 20, next_segment = 20 WHERE id = $1", r.addJob(t, film, "running", "g", true, 0))
			default:
				other = plays(short, second)
			}
			if c.doubted {
				r.exec(t, `UPDATE transcode_nodes SET class_cores = '{"rehearsal": 0.5}'::jsonb WHERE id = 'g'`)
			}
			putSized(t, r.segments, pieceKey(film.Hash(), 0, 0), 1000)
			if c.other == "running" {
				asks(short, second, 0, other)
			}
			asks(film, r.viewer(psid(0)), 1, first)
			if got := r.count(t, "SELECT start_segment FROM transcode_jobs WHERE id = $1", first); got != c.wantStart {
				t.Errorf("the job starts at segment %d, want %d", got, c.wantStart)
			}
			if c.other == "reserved" {
				asks(short, second, 0, other)
			}
		})
	}
}

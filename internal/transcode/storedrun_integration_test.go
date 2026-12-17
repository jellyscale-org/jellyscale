//go:build integration

package transcode

import (
	"context"
	"errors"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A viewer can play on through pieces an earlier play of the spec left stored.
// The job that reaches them stops, and records how far the run goes; the viewer's
// asks start the job that goes on past the run once the lead reaches its end.
//
// The film is 23 segments of 4 seconds, so the lead of 15 segments reaches its end
// from segment 8 on.
//
// Mutants the checks must fail, each a line of a right build: a job that stops
// without recording the run fails the record and the hand-over; one that walks the
// run in another generation's pieces fails the record; one that records pieces
// another row accounts for fails the three cases where one does, and one that
// records nothing where any other row exists, or counts a row that is neither
// live nor made anything, fails the cases that leave the run whole; a KeepAhead with no lead
// bound starts the job at the first ask; one that does not look at the store
// starts a job for a piece that is stored; one that is not asked does nothing
// fails the hand-over.

// storedRun puts pieces of the rig's spec in its store as an earlier play left them: first up to end, at a generation.
func (r *rig) storedRun(t *testing.T, generation, first, end int) {
	t.Helper()
	for n := first; n < end; n++ {
		putSized(t, r.segments, pieceKey(r.hash, generation, n), 1000)
	}
}

// queuedStarts are the segments the spec's queued jobs start at.
func (r *rig) queuedStarts(t *testing.T) (starts []int) {
	t.Helper()
	for _, row := range r.rowsOf(t, r.hash) {
		if row.State == "queued" {
			starts = append(starts, row.Start)
		}
	}
	return starts
}

// keepAhead is a viewer's ask for segment n that was answered, then the planning that follows it.
func (r *rig) keepAhead(t *testing.T, j *Jobs, psid string, n int) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	layout := playback.EncodedLayout(90 * ticksPerSecond)
	if err := j.Watch(ctx, r.viewer(psid), r.hash, n); err != nil {
		t.Fatal(err)
	}
	return j.KeepAhead(ctx, r.spec, r.hash, 0, playback.OutputVersion, r.viewer(psid), layout, n)
}

// otherRow is a row of another job of the rig's spec, from start to next.
func (r *rig) otherRow(t *testing.T, state, worker string, start, next int) {
	t.Helper()
	id := r.addJob(t, r.spec, state, worker, false, time.Minute)
	r.exec(t, "UPDATE transcode_jobs SET start_segment = $2, next_segment = $3, ended_at = CASE WHEN state = 'done' THEN now() END WHERE id = $1", id, start, next)
}

// A job stops at the stored piece it reaches. Its row says the run of stored pieces it stopped at that no other row
// accounts for, up to the first one missing: the fall-behind rule counts how far a film is made from rows. A piece
// another job made is in that job's row alone, so the rows never say a segment was made by two jobs.
func TestAJobThatReachesAStoredRunRecordsTheRunNoRowAccountsFor(t *testing.T) {
	for _, c := range []struct {
		name  string
		rows  func(t *testing.T, r *rig)
		after int // Where the job's row ends.
	}{
		{"no other row accounts for the run", func(t *testing.T, r *rig) {}, 9},
		{"a row covers the piece the job stops at", func(t *testing.T, r *rig) { r.otherRow(t, "done", "", 3, 6) }, 3},
		{"a row of a job that began inside the run", func(t *testing.T, r *rig) { r.otherRow(t, "done", "", 6, 8) }, 6},
		{"a live job that began inside the run and has made nothing yet", func(t *testing.T, r *rig) { r.otherRow(t, "running", "someone", 6, 6) }, 6},
		{"a row past the run's end leaves the run whole", func(t *testing.T, r *rig) { r.otherRow(t, "done", "", 20, 22) }, 9},
		{"an ended job that made nothing leaves the run whole", func(t *testing.T, r *rig) { r.otherRow(t, "done", "", 6, 6) }, 9},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.storedRun(t, 0, 3, 9)   // The run the job stops at.
			r.storedRun(t, 0, 10, 12) // Past the gap at 9: no part of the run.
			r.storedRun(t, 1, 9, 12)  // Another generation's pieces fill no gap of this one.
			c.rows(t, r)
			r.worker(t, nil)
			j := r.jobs(t)
			if _, err := r.fetch(t, j, psid(0), 0); err != nil {
				t.Fatal(err)
			}
			const own = "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND start_segment = 0 AND state = 'done'"
			waitFor(t, "the job to stop at the stored run", time.Minute, func() bool { return r.count(t, own, r.hash) == 1 })
			if next := r.count(t, "SELECT next_segment FROM transcode_jobs WHERE spec_hash = $1 AND start_segment = 0", r.hash); next != c.after {
				t.Errorf("the job's row ends at segment %d, want %d (rows %+v)", next, c.after, r.rowsOf(t, r.hash))
			}
			if c.after == 9 {
				if end, ok, err := j.MadeRun(context.Background(), r.hash, 0); err != nil || !ok || end != 9 {
					t.Errorf("the pieces made from segment 0 end at %d (made %v, error %v), want 9", end, ok, err)
				}
			}
		})
	}
}

// The viewer's ask starts the job past the run only when the lead of the segment it asks for reaches the run's end.
func TestKeepAheadStartsTheJobPastAStoredRunOnceTheLeadReachesIt(t *testing.T) {
	r := newRig(t, nil)
	j := r.jobs(t)
	r.storedRun(t, 0, 0, 22)
	done := r.addJob(t, r.spec, "done", "", false, time.Minute)
	r.exec(t, "UPDATE transcode_jobs SET next_segment = 22, ended_at = now() WHERE id = $1", done)

	for n := 0; n < 8; n++ {
		if err := r.keepAhead(t, j, psid(0), n); err != nil {
			t.Fatal(err)
		}
		if starts := r.queuedStarts(t); len(starts) != 0 {
			t.Fatalf("a job was queued at %v for the ask for segment %d, whose lead ends at segment 22, short of the film's end", starts, n)
		}
	}
	for n := 8; n < 12; n++ {
		if err := r.keepAhead(t, j, psid(0), n); err != nil {
			t.Fatal(err)
		}
		if starts := r.queuedStarts(t); len(starts) != 1 || starts[0] != 22 {
			t.Fatalf("the jobs queued after the ask for segment %d start at %v, want one at 22, past the stored run", n, starts)
		}
	}
}

// Nothing is started where nothing is missing within the lead, where a job already covers it, or for a viewer who is gone.
func TestKeepAheadStartsNothingWhereNothingIsMissing(t *testing.T) {
	t.Run("the piece is stored though no row says so", func(t *testing.T) {
		r := newRig(t, nil)
		j := r.jobs(t)
		r.storedRun(t, 0, 0, 23)
		if err := r.keepAhead(t, j, psid(0), 20); err != nil {
			t.Fatal(err)
		}
		if starts := r.queuedStarts(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v for pieces that are stored", starts)
		}
	})
	t.Run("a live job covers it", func(t *testing.T) {
		r := newRig(t, nil)
		j := r.jobs(t)
		r.storedRun(t, 0, 0, 22)
		done := r.addJob(t, r.spec, "done", "", false, time.Minute)
		r.exec(t, "UPDATE transcode_jobs SET next_segment = 22, ended_at = now() WHERE id = $1", done)
		running := r.addJob(t, r.spec, "running", "someone", false, 0)
		r.exec(t, "UPDATE transcode_jobs SET start_segment = 22, next_segment = 22 WHERE id = $1", running)
		if err := r.keepAhead(t, j, psid(0), 20); err != nil {
			t.Fatal(err)
		}
		if starts := r.queuedStarts(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v beside the running one that covers segment 22", starts)
		}
	})
	t.Run("the film is made to its end", func(t *testing.T) {
		r := newRig(t, nil)
		j := r.jobs(t)
		r.storedRun(t, 0, 0, 23)
		done := r.addJob(t, r.spec, "done", "", false, time.Minute)
		r.exec(t, "UPDATE transcode_jobs SET next_segment = 23, ended_at = now() WHERE id = $1", done)
		if err := r.keepAhead(t, j, psid(0), 20); err != nil {
			t.Fatal(err)
		}
		if starts := r.queuedStarts(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v for a film made to its end", starts)
		}
	})
	t.Run("the viewer is stopped", func(t *testing.T) {
		r := newRig(t, nil)
		j := r.jobs(t)
		r.storedRun(t, 0, 0, 22)
		done := r.addJob(t, r.spec, "done", "", false, time.Minute)
		r.exec(t, "UPDATE transcode_jobs SET next_segment = 22, ended_at = now() WHERE id = $1", done)
		r.exec(t, "INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, stopped) VALUES ($1, $2, $3, 'device', true)", psid(0), r.hash, r.user)
		ctx := context.Background()
		err := j.KeepAhead(ctx, r.spec, r.hash, 0, playback.OutputVersion, r.viewer(psid(0)), playback.EncodedLayout(90*ticksPerSecond), 20)
		if !errors.Is(err, ErrStopped) {
			t.Errorf("KeepAhead for a stopped viewer returned %v, want ErrStopped", err)
		}
		if starts := r.queuedStarts(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v for a stopped viewer", starts)
		}
	})
}

// The hand-over: the job stops at the stored run, and what the viewer's ask then starts makes the rest of the film
// before the viewer comes to it.
func TestTheJobPastAStoredRunMakesWhatTheViewerHasNotComeToYet(t *testing.T) {
	r := newRig(t, nil)
	r.storedRun(t, 0, 3, 9)
	r.worker(t, nil)
	j := r.jobs(t)
	if _, err := r.fetch(t, j, psid(0), 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to stop at the stored run", time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state IN ('queued', 'running')") == 0
	})
	// The viewer is at segment 2, the last it asked for, and reads on through the stored pieces.
	if err := r.keepAhead(t, j, psid(0), 2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the pieces past the stored run to be made", time.Minute, func() bool {
		return len(r.storedBetween(r.hash, 9, 23)) == 14
	})
}

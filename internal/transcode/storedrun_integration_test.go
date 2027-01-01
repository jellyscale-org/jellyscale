//go:build integration

package transcode

import (
	"context"
	"slices"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// A viewer can play on through pieces an earlier play of the spec left stored.
// The job that reaches them stops, and records how far the run goes; the viewer's
// asks queue the helper that goes on past the run once the lead reaches its end.
//
// The film is 23 segments of 4 seconds, so the lead of 15 segments reaches the end
// of a run to segment 22 from segment 8 on.
//
// Mutants the checks must fail, each a line of a right build: a job that stops
// without recording the run fails the record and the hand-over; one that walks the
// run in another generation's pieces, or in every generation's, fails the record;
// one that records the run in next_segment, whole or cut short where another row
// accounts for a piece of it, fails the cases that have such a row; a reader of the
// rows that leaves out the record fails the record; one that counts the record of a
// row whose job made nothing fails the two removals; a KeepAhead with no lead bound
// queues the helper at the first ask; one that does not look at the store queues for
// a piece that is stored; one that queues without the viewer being watched or without
// room for it fails the cases of no viewer and no room; one that plans a viewer's job
// in place of a helper fails the two helper checks; one that is not asked does nothing
// and fails the hand-over.

// storedRun puts pieces of the rig's spec in its store as an earlier play left them: first up to end, at a generation.
func (r *rig) storedRun(t *testing.T, generation, first, end int) {
	t.Helper()
	r.sweptElsewhere(t)
	for n := first; n < end; n++ {
		putSized(t, r.segments, pieceKey(r.hash, generation, n), 1000)
	}
}

// sweptElsewhere gives the turn to sweep the segments to another worker. Pieces a test stores itself may be named by no
// row yet, and a worker it starts must not remove them before the test does what names them.
func (r *rig) sweptElsewhere(t *testing.T) {
	t.Helper()
	r.exec(t, `INSERT INTO sweeps (name, at) VALUES ('segments', now() + interval '1 hour')
		ON CONFLICT (name) DO UPDATE SET at = excluded.at`)
}

// queued are the spec's queued rows.
func (r *rig) queued(t *testing.T) (queued []hrow) {
	t.Helper()
	for _, row := range r.rowsOf(t, r.hash) {
		if row.State == "queued" {
			queued = append(queued, row)
		}
	}
	return queued
}

// queuedAt is where the spec's queued jobs start, and whether each is a helper.
func (r *rig) queuedAt(t *testing.T) (starts []int, helpers bool) {
	t.Helper()
	helpers = true
	for _, row := range r.queued(t) {
		starts = append(starts, row.Start)
		helpers = helpers && row.Helper
	}
	return starts, helpers
}

// keepAhead is a viewer's ask for segment n that was answered, then the planning that follows it.
func (r *rig) keepAhead(t *testing.T, j *Jobs, psid string, n int) error {
	t.Helper()
	return r.keepAheadAt(t, j, psid, 0, n)
}

// keepAheadAt is keepAhead for a viewer who reads the spec's pieces at a generation.
func (r *rig) keepAheadAt(t *testing.T, j *Jobs, psid string, generation, n int) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := j.Watch(ctx, r.viewer(psid), r.hash, n); err != nil {
		t.Fatal(err)
	}
	return j.KeepAhead(ctx, r.spec, r.hash, generation, playback.OutputVersion, playback.EncodedLayout(90*ticksPerSecond), r.viewer(psid), n)
}

// otherRow is a row of another job of the rig's spec, from start to next.
func (r *rig) otherRow(t *testing.T, state, worker string, start, next int) int64 {
	t.Helper()
	id := r.addJob(t, r.spec, state, worker, false, time.Minute)
	r.exec(t, "UPDATE transcode_jobs SET start_segment = $2, next_segment = $3, ended_at = CASE WHEN state = 'done' THEN now() END WHERE id = $1", id, start, next)
	return id
}

// madeTo is what the job of the rig's spec that starts at segment start made and found stored.
func (r *rig) madeTo(t *testing.T, start int) (next, storedTo int) {
	t.Helper()
	if err := r.pool.QueryRow(context.Background(), "SELECT next_segment, stored_to FROM transcode_jobs WHERE spec_hash = $1 AND start_segment = $2",
		r.hash, start).Scan(&next, &storedTo); err != nil {
		t.Fatal(err)
	}
	return next, storedTo
}

// A job stops at the stored piece it reaches. The pieces up to the end of the run it stopped at are made, whatever the
// other rows of the spec say: the fall-behind rule counts how far a film is made from rows alone. Its own row says what it
// made and no more, so the rows never say a segment was made by two jobs.
func TestAJobThatReachesAStoredRunRecordsTheWholeRun(t *testing.T) {
	for _, c := range []struct {
		name string
		rows func(t *testing.T, r *rig)
	}{
		{"no other row accounts for the run", func(t *testing.T, r *rig) {}},
		{"the row of a helper cut short covers the piece the job stops at", func(t *testing.T, r *rig) { r.otherRow(t, "cancelled", "", 3, 6) }},
		{"a row inside the run", func(t *testing.T, r *rig) { r.otherRow(t, "done", "", 4, 6) }},
		{"the row of an older job that began inside the run", func(t *testing.T, r *rig) { r.otherRow(t, "done", "", 6, 8) }},
		{"a live job that began inside the run and has made nothing yet", func(t *testing.T, r *rig) { r.otherRow(t, "running", "someone", 6, 6) }},
		{"a row past the run's end leaves the gap where it is", func(t *testing.T, r *rig) { r.otherRow(t, "done", "", 20, 22) }},
		{"an ended job that made nothing", func(t *testing.T, r *rig) { r.otherRow(t, "done", "", 6, 6) }},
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
			if next, storedTo := r.madeTo(t, 0); next != 3 || storedTo != 9 {
				t.Errorf("the job's row says it made up to segment %d and found the run to %d, want 3 and 9 (rows %+v)", next, storedTo, r.rowsOf(t, r.hash))
			}
			if twice := madeTwice(r.rows(t)); len(twice) != 0 {
				t.Errorf("the rows say %v", twice)
			}
			if end, ok, err := j.MadeRun(context.Background(), r.hash, 0); err != nil || !ok || end != 9 {
				t.Errorf("the pieces made from segment 0 end at %d (made %v, error %v), want 9", end, ok, err)
			}
		})
	}
}

// A removal of the spec's pieces takes the run its rows recorded with them: pieces that are gone are not made.
func TestARemovalOfTheSpecTakesTheRunItsRowsRecordedWithIt(t *testing.T) {
	st := store.NewPosix(t.TempDir())
	r := newRig(t, st)
	r.seedSpec(t, st, r.hash, []int64{1000, 1000, 1000}, 3*time.Hour)
	done := r.addJob(t, r.spec, "done", "", false, time.Hour)
	r.exec(t, "UPDATE transcode_jobs SET next_segment = 3, stored_to = 9, ended_at = now() WHERE id = $1", done)
	j := r.jobs(t)
	if end, ok, err := j.MadeRun(context.Background(), r.hash, 0); err != nil || !ok || end != 9 {
		t.Fatalf("the pieces made from segment 0 end at %d (made %v, error %v) before the removal, want 9", end, ok, err)
	}
	log, _ := newLogs()
	if err := r.sweeper(st, 1, log).Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if left := keysUnder(t, st, "segments/"+r.hash); len(left) != 0 {
		t.Fatalf("the sweep left %v of the spec", left)
	}
	if end, ok, err := j.MadeRun(context.Background(), r.hash, 0); err != nil || ok {
		t.Errorf("the rows still say the pieces from segment 0 are made up to %d after their removal (error %v)", end, err)
	}
}

// A release from before the record removes a spec's pieces without knowing it: it moves the spec on a generation and
// resets next_segment, and leaves in the row the run a newer release recorded there. That run is gone with the pieces, and
// what the new generation makes is counted alone.
func TestARemovalByAnEarlierReleaseTakesTheRunItsRowsRecordedWithIt(t *testing.T) {
	r := newRig(t, nil)
	done := r.addJob(t, r.spec, "done", "", false, time.Hour)
	r.exec(t, "UPDATE transcode_jobs SET next_segment = 3, stored_to = 9, ended_at = now() WHERE id = $1", done)
	j := r.jobs(t)
	if end, ok, err := j.MadeRun(context.Background(), r.hash, 0); err != nil || !ok || end != 9 {
		t.Fatalf("the pieces made from segment 0 end at %d (made %v, error %v) before the removal, want 9", end, ok, err)
	}
	r.exec(t, `INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
		ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, r.hash)
	r.exec(t, `UPDATE transcode_jobs SET next_segment = start_segment
		WHERE spec_hash = $1 AND state NOT IN ('queued', 'running') AND next_segment > start_segment`, r.hash)
	if next, storedTo := r.madeTo(t, 0); next != 0 || storedTo != 9 {
		t.Fatalf("the row says it made up to %d and found the run to %d after the removal, want 0 and 9: the record is left in it", next, storedTo)
	}
	if end, ok, err := j.MadeRun(context.Background(), r.hash, 0); err != nil || ok {
		t.Errorf("the rows still say the pieces from segment 0 are made up to %d after their removal (error %v)", end, err)
	}
	r.otherRow(t, "done", "", 0, 2) // What the new generation makes.
	if end, ok, err := j.MadeRun(context.Background(), r.hash, 0); err != nil || !ok || end != 2 {
		t.Errorf("the pieces made from segment 0 end at %d (made %v, error %v), want 2: where the new generation's own job ends", end, ok, err)
	}
}

// The viewer's ask queues the helper past the run only when the lead of the segment it asks for reaches the run's end.
func TestKeepAheadQueuesTheHelperPastAStoredRunOnceTheLeadReachesIt(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", r.spec.Cost(), playback.OutputVersion)
	j := r.jobs(t)
	r.storedRun(t, 0, 0, 22)
	done := r.addJob(t, r.spec, "done", "", false, time.Minute)
	r.exec(t, "UPDATE transcode_jobs SET next_segment = 22, ended_at = now() WHERE id = $1", done)

	for n := 0; n < 8; n++ {
		if err := r.keepAhead(t, j, psid(0), n); err != nil {
			t.Fatal(err)
		}
		if starts, _ := r.queuedAt(t); len(starts) != 0 {
			t.Fatalf("a job was queued at %v for the ask for segment %d, whose lead ends at segment 22, short of the film's end", starts, n)
		}
	}
	for n := 8; n < 12; n++ {
		if err := r.keepAhead(t, j, psid(0), n); err != nil {
			t.Fatal(err)
		}
		if starts, helpers := r.queuedAt(t); len(starts) != 1 || starts[0] != 22 || !helpers {
			t.Fatalf("the jobs queued after the ask for segment %d start at %v (all helpers: %v), want one helper at 22, past the stored run", n, starts, helpers)
		}
	}
}

// Nothing is queued where nothing is missing within the lead, where a job already covers it, where no worker has the room and the viewer is
// far from the made film's end, or for a viewer who is gone.
func TestKeepAheadQueuesNothingWhereNothingIsMissing(t *testing.T) {
	// ahead is a rig whose stored pieces and made rows end at segment 22, with room for a helper on a worker.
	ahead := func(t *testing.T) *rig {
		r := newRig(t, nil)
		r.addNode(t, "a", r.spec.Cost(), playback.OutputVersion)
		r.storedRun(t, 0, 0, 22)
		done := r.addJob(t, r.spec, "done", "", false, time.Minute)
		r.exec(t, "UPDATE transcode_jobs SET next_segment = 22, ended_at = now() WHERE id = $1", done)
		return r
	}
	for _, c := range []struct {
		name string
		set  func(t *testing.T, r *rig)
	}{
		{"the piece is stored though no row says so", func(t *testing.T, r *rig) { r.storedRun(t, 0, 22, 23) }},
		{"a live job covers it", func(t *testing.T, r *rig) { r.otherRow(t, "running", "someone", 22, 22) }},
		{"the film is made to its end", func(t *testing.T, r *rig) {
			r.storedRun(t, 0, 22, 23)
			r.exec(t, "UPDATE transcode_jobs SET next_segment = 23")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := ahead(t)
			c.set(t, r)
			if err := r.keepAhead(t, r.jobs(t), psid(0), 20); err != nil {
				t.Fatal(err)
			}
			if starts, _ := r.queuedAt(t); len(starts) != 0 {
				t.Errorf("a job was queued at %v", starts)
			}
		})
	}
	t.Run("no worker has the room, and the made film ends beyond the window", func(t *testing.T) {
		r := ahead(t)
		r.exec(t, "DELETE FROM transcode_nodes")
		if err := r.keepAhead(t, r.jobs(t), psid(0), 8); err != nil {
			t.Fatal(err)
		}
		if starts, _ := r.queuedAt(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v", starts)
		}
	})
	t.Run("the piece is stored in the generation the viewer reads", func(t *testing.T) {
		r := ahead(t)
		r.storedRun(t, 1, 22, 23)
		if err := r.keepAheadAt(t, r.jobs(t), psid(0), 1, 20); err != nil {
			t.Fatal(err)
		}
		if starts, _ := r.queuedAt(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v for a piece stored in the generation the viewer reads", starts)
		}
	})
	t.Run("the viewer is stopped", func(t *testing.T) {
		r := ahead(t)
		r.exec(t, "INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, stopped) VALUES ($1, $2, $3, 'device', true)", psid(0), r.hash, r.user)
		// A stopped viewer's ask is refused before it gets here; a request already in flight may not be.
		if err := r.jobs(t).KeepAhead(context.Background(), r.spec, r.hash, 0, playback.OutputVersion, playback.EncodedLayout(90*ticksPerSecond), r.viewer(psid(0)), 20); err != nil {
			t.Fatal(err)
		}
		if starts, _ := r.queuedAt(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v for a stopped viewer", starts)
		}
	})
}

// Where no worker has the room for the helper and the viewer is inside the fall-behind window (5 segments) of the made
// film's end, the viewer's own job is queued there at once: the helper is not coming, and the ask for the missing piece
// is too late to start the job a conversion needs a warm-up for. A viewer further from the end is left to the helper room
// may yet come for, and room for the helper is always taken by the helper. Where no worker could take the viewer's job
// either, as every core is held by other plays' jobs, nothing is queued for it to expire unclaimed and be queued again.
//
// Mutants the checks must fail: no start at all; a start whatever the viewer's distance; a start whether or not the helper
// found room; a refusal returned and not left to the ask; a start whether or not a worker could take the job.
func TestKeepAheadQueuesTheViewersJobWhereNoHelperHasRoomAndTheMadeFilmIsNearlyOut(t *testing.T) {
	// How the rig's one worker is held: it has the cores free for a helper; it has cores free that no helper of the spec may
	// take, for another viewer of the spec plays on it (a worker that runs a viewer's job of the spec claims no helper of it);
	// or another play's job holds every core.
	const (
		free = iota
		barred
		full
	)
	// ahead is a rig whose film is made to segment 22, on the worker held as held says.
	ahead := func(t *testing.T, held int) *rig {
		r := newRig(t, nil)
		switch held {
		case full:
			other := r.costSpec(t, "sdr1080")
			r.addNode(t, "a", other.Cost(), playback.OutputVersion)
			r.addJob(t, other, "running", "a", false, time.Minute)
		case barred:
			r.addNode(t, "a", 2*r.spec.Cost(), playback.OutputVersion)
			r.addJob(t, r.spec, "running", "a", false, time.Minute)
		default:
			r.addNode(t, "a", r.spec.Cost(), playback.OutputVersion)
		}
		r.storedRun(t, 0, 0, 22)
		done := r.addJob(t, r.spec, "done", "", false, time.Minute)
		r.exec(t, "UPDATE transcode_jobs SET next_segment = 22, ended_at = now() WHERE id = $1", done)
		return r
	}
	// viewersJobs counts the spec's queued jobs that are the viewer's own, at segment 22.
	viewersJobs := func(t *testing.T, r *rig, session string) int {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state = 'queued' AND NOT helper AND start_segment = 22 AND owner = $2", r.hash, session)
	}
	t.Run("no helper may take the room and the made film ends within the window", func(t *testing.T) {
		r := ahead(t, barred)
		j := r.jobs(t)
		for _, n := range []int{18, 19} { // The second ask finds the job the first queued, and queues no other.
			if err := r.keepAhead(t, j, psid(0), n); err != nil {
				t.Fatal(err)
			}
			if got := viewersJobs(t, r, psid(0)); got != 1 {
				t.Fatalf("%d jobs of the viewer's own are queued at segment 22 after the ask for segment %d, want 1 (rows %+v)", got, n, r.rowsOf(t, r.hash))
			}
		}
		if starts, helpers := r.queuedAt(t); len(starts) != 1 || helpers {
			t.Errorf("the jobs queued start at %v (all helpers: %v), want the viewer's one", starts, helpers)
		}
	})
	t.Run("every core is held by other plays' jobs, and nothing is queued for a viewer within the window", func(t *testing.T) {
		r := ahead(t, full)
		j := r.jobs(t)
		for _, n := range []int{18, 19} {
			if err := r.keepAhead(t, j, psid(0), n); err != nil {
				t.Fatalf("KeepAhead returned %v: the viewer's own ask is told so where it is made", err)
			}
			if starts, _ := r.queuedAt(t); len(starts) != 0 {
				t.Fatalf("a job was queued at %v after the ask for segment %d, where no worker could take it", starts, n)
			}
		}
	})
	t.Run("no helper may take the room and the made film ends past the window", func(t *testing.T) {
		r := ahead(t, barred)
		if err := r.keepAhead(t, r.jobs(t), psid(0), 17); err != nil {
			t.Fatal(err)
		}
		if starts, _ := r.queuedAt(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v for a viewer with 5 segments made ahead, the window's edge", starts)
		}
	})
	t.Run("a worker has the room, and the helper takes it", func(t *testing.T) {
		r := ahead(t, free)
		if err := r.keepAhead(t, r.jobs(t), psid(0), 20); err != nil {
			t.Fatal(err)
		}
		starts, helpers := r.queuedAt(t)
		if len(starts) != 1 || starts[0] != 22 || !helpers {
			t.Fatalf("the jobs queued start at %v (all helpers: %v), want one helper at 22", starts, helpers)
		}
		if named := r.count(t, "SELECT count(*) FROM transcode_viewers WHERE job_id = $1", r.queued(t)[0].ID); named != 0 {
			t.Errorf("the viewer's row names the helper: a stop of the viewer would take the spec's helper with it")
		}
	})
	t.Run("the film's failure is remembered", func(t *testing.T) {
		r := ahead(t, barred)
		failed := r.addJob(t, r.spec, "failed", "", false, time.Minute)
		r.exec(t, "UPDATE transcode_jobs SET error = 'the file will not read', ended_at = now() WHERE id = $1", failed)
		if err := r.keepAhead(t, r.jobs(t), psid(0), 20); err != nil {
			t.Errorf("KeepAhead returned %v: the viewer's own ask is told of a failure the film remembers", err)
		}
		if starts, _ := r.queuedAt(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v beside a failure the film remembers", starts)
		}
	})
	t.Run("the viewer is stopped, and another is not", func(t *testing.T) {
		r := ahead(t, barred)
		j := r.jobs(t)
		if err := j.Watch(context.Background(), r.viewer(psid(1)), r.hash, 20); err != nil {
			t.Fatal(err)
		}
		r.exec(t, "INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, stopped) VALUES ($1, $2, $3, 'device', true)", psid(0), r.hash, r.user)
		if err := j.KeepAhead(context.Background(), r.spec, r.hash, 0, playback.OutputVersion, playback.EncodedLayout(90*ticksPerSecond), r.viewer(psid(0)), 20); err != nil {
			t.Errorf("KeepAhead returned %v for a viewer who stopped: its ask is refused where it is made", err)
		}
		if starts, _ := r.queuedAt(t); len(starts) != 0 {
			t.Errorf("a job was queued at %v for a viewer who stopped", starts)
		}
	})
}

// A viewer whose own job is live starts nothing early: that job makes the piece the viewer waits on, which a start
// past it would stop, and the ask for the piece would then stop the start in turn. It is so whether the job runs, waits
// for a worker, or is the reservation a Play made.
//
// Here the viewer's job makes segment 15 while a helper's chunk of 16 to 19 is stored beyond it, the viewer's ask for
// segment 16 finds 20 the first missing, and the one worker, whose cores the viewer's job holds, has no room for a helper.
//
// Mutants the checks must fail: a start that cancels the viewer's own job, as the ask for a piece does.
func TestKeepAheadLeavesTheViewersLiveJobBeAndQueuesNoOther(t *testing.T) {
	for _, c := range []struct {
		name, state string
		reserved    bool
	}{
		{"running", "running", false},
		{"queued", "queued", false},
		{"reserved", "queued", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.addNode(t, "a", r.spec.Cost(), playback.OutputVersion)
			r.storedRun(t, 0, 16, 20)
			r.otherRow(t, "done", "", 16, 20)
			worker := ""
			if c.state == "running" {
				worker = "a"
			}
			own := r.addJob(t, r.spec, c.state, worker, false, 0)
			r.exec(t, "UPDATE transcode_jobs SET owner = $2, start_segment = 15, next_segment = 15, reserved = $3 WHERE id = $1", own, psid(0), c.reserved)
			if err := r.keepAhead(t, r.jobs(t), psid(0), 16); err != nil {
				t.Fatal(err)
			}
			if state := r.state(t, own); state != c.state {
				t.Errorf("the viewer's own %s job making segment 15 is %s after the ask for segment 16: the start ahead of it stopped it (rows %+v)", c.name, state, r.rowsOf(t, r.hash))
			}
			if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND start_segment = 20", r.hash); got != 0 {
				t.Errorf("%d jobs start at segment 20 beside the viewer's own live job", got)
			}
		})
	}
}

// The job another viewer owns and the viewer joined is as little stopped by a start: it makes what the viewer comes
// to, and the start stops a job only where its worker's lease ran out.
//
// Mutants the checks must fail: a start that cancels a running job whatever its lease.
func TestKeepAheadLeavesTheJobAViewerJoinedBe(t *testing.T) {
	r := newRig(t, nil)
	r.addNode(t, "a", r.spec.Cost(), playback.OutputVersion)
	r.storedRun(t, 0, 16, 20)
	r.otherRow(t, "done", "", 16, 20)
	joined := r.addJob(t, r.spec, "running", "a", false, 0)
	r.exec(t, "UPDATE transcode_jobs SET owner = $2, start_segment = 15, next_segment = 15 WHERE id = $1", joined, psid(1))
	r.exec(t, "INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id) VALUES ($1, $2, $3, 'device', $4)", psid(0), r.hash, r.user, joined)
	if err := r.keepAhead(t, r.jobs(t), psid(0), 16); err != nil {
		t.Fatal(err)
	}
	if state := r.state(t, joined); state != "running" {
		t.Errorf("the running job another viewer owns and the viewer joined is %s after the ask for segment 16: the start ahead stopped it (rows %+v)", state, r.rowsOf(t, r.hash))
	}
}

// A start ahead is made after KeepAhead looked and found no job covering the piece, and a job can come to cover it
// before the start's own transaction: a helper another replica queued, or the job of another play. The viewer's ask for
// the piece joins such a job and stops the viewer's other jobs; a start ahead, which no ask waits on, joins none. It
// would stop the viewer's own job, which makes what the viewer waits on, make the viewer's row name the job of another
// play, and promote the reservation of another play.
//
// Mutants the checks must fail: a start ahead that joins the job it finds, as the ask for a piece does.
func TestAStartAheadLeavesBeAJobThatCameToCoverThePieceSinceKeepAheadLooked(t *testing.T) {
	for _, c := range []struct {
		name, state      string
		helper, reserved bool
	}{
		{"a helper", "queued", true, false},
		{"the running job of another play", "running", false, false},
		{"the reservation of another play", "queued", false, true},
	} {
		for _, viewer := range []struct {
			name   string
			hasJob bool
		}{{"the viewer has a job of its own", true}, {"the viewer has none", false}} {
			t.Run(c.name+", "+viewer.name, func(t *testing.T) {
				r := newRig(t, nil)
				r.addNode(t, "a", 2*r.spec.Cost(), playback.OutputVersion)
				var named int64 // The job the viewer's row names: none (0), or the viewer's own.
				if viewer.hasJob {
					own := r.addJob(t, r.spec, "running", "a", false, 0)
					r.exec(t, "UPDATE transcode_jobs SET owner = $2, start_segment = 15, next_segment = 15 WHERE id = $1", own, psid(0))
					named = own
				}
				r.exec(t, "INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id) VALUES ($1, $2, $3, 'device', $4)", psid(0), r.hash, r.user, named)
				worker := ""
				if c.state == "running" {
					worker = "a"
				}
				came := r.addJob(t, r.spec, c.state, worker, c.helper, 0)
				r.exec(t, "UPDATE transcode_jobs SET start_segment = 18, next_segment = 18, reserved = $2 WHERE id = $1", came, c.reserved)
				before := r.rowsOf(t, r.hash)
				if err := r.jobs(t).startAhead(context.Background(), r.spec, r.hash, playback.OutputVersion, r.viewer(psid(0)), 20); err != nil {
					t.Fatalf("the start ahead returned %v: KeepAhead is told nothing of what it finds", err)
				}
				if after := r.rowsOf(t, r.hash); !slices.Equal(before, after) {
					t.Errorf("a start ahead that found %s covering segment 20 changed the jobs from %+v to %+v", c.name, before, after)
				}
				if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE id = $1 AND reserved = $2", came, c.reserved); got != 1 {
					t.Errorf("a start ahead that found %s changed whether it is reserved", c.name)
				}
				if got := r.count(t, "SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND job_id = $2", psid(0), named); got != 1 {
					t.Errorf("a start ahead that found %s changed the job the viewer's row names: a stop of the viewer would take it along", c.name)
				}
			})
		}
	}
}

// The helper is the spec's, not the viewer's: the job of the viewer's own play is left running beside it, and it is
// stopped only when no viewer of the spec is left.
func TestTheHelperQueuedAheadOfAViewerIsNotTheViewersJob(t *testing.T) {
	t.Run("the viewer's own job runs on", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "a", r.spec.Cost(), playback.OutputVersion)
		j := r.jobs(t)
		r.storedRun(t, 0, 3, 8)
		r.otherRow(t, "done", "", 3, 8)
		own := r.otherRow(t, "running", "someone", 0, 2)
		r.exec(t, "UPDATE transcode_jobs SET owner = $2 WHERE id = $1", own, psid(0))
		if err := r.keepAhead(t, j, psid(0), 5); err != nil {
			t.Fatal(err)
		}
		if starts, helpers := r.queuedAt(t); len(starts) != 1 || starts[0] != 8 || !helpers {
			t.Errorf("the jobs queued start at %v (all helpers: %v), want one helper at 8", starts, helpers)
		}
		if state := r.state(t, own); state != "running" {
			t.Errorf("the viewer's own job is %s after the ask for a stored segment, want running", state)
		}
	})
	t.Run("it stays for the viewers that are left", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "a", r.spec.Cost(), playback.OutputVersion)
		j := r.jobs(t)
		r.storedRun(t, 0, 0, 22)
		done := r.addJob(t, r.spec, "done", "", false, time.Minute)
		r.exec(t, "UPDATE transcode_jobs SET next_segment = 22, ended_at = now() WHERE id = $1", done)
		for i := range 2 {
			if err := r.keepAhead(t, j, psid(i), 10); err != nil {
				t.Fatal(err)
			}
		}
		queued := r.queued(t)
		if len(queued) != 1 {
			t.Fatalf("%d jobs queued by two viewers asking, want one helper", len(queued))
		}
		for i, want := range []string{"queued", "cancelled"} {
			if err := j.Stop(context.Background(), r.user, psid(i), "device", ""); err != nil {
				t.Fatal(err)
			}
			if state := r.state(t, queued[0].ID); state != want {
				t.Errorf("after %d of the 2 viewers stopped the helper is %s, want %s", i+1, state, want)
			}
		}
	})
}

// The hand-over: the job stops at the stored run, and the helper the viewer's ask then queues makes what the viewer has
// not come to, as far as the lead of what the viewer asked for and no further, and goes on as the viewer does.
func TestTheHelperPastAStoredRunMakesWhatTheViewerHasNotComeToYet(t *testing.T) {
	r := newRig(t, nil)
	r.storedRun(t, 0, 3, 9)
	r.worker(t, func(w *Worker) { w.Lead = defaultLead })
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
	// The lead of segment 2 ends at segment 17: the helper makes 9 to 16 and stops there, ffmpeg held.
	waitFor(t, "the helper to make what the lead of segment 2 reaches", time.Minute, func() bool {
		return len(r.storedBetween(r.hash, 9, 17)) == 8 && r.ffmpegAt(9) == "T"
	})
	if made := r.storedBetween(r.hash, 17, 23); len(made) != 0 {
		t.Errorf("the helper made %v, past the lead of the segment the viewer asked for", made)
	}
	// The viewer reads on to segment 10, whose lead is the film's end.
	if err := j.Watch(context.Background(), r.viewer(psid(0)), r.hash, 10); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the helper to make the rest of the film", time.Minute, func() bool {
		return len(r.storedBetween(r.hash, 9, 23)) == 14
	})
}

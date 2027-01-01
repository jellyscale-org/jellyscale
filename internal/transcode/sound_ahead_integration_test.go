//go:build integration

package transcode

import (
	"context"
	"testing"

	playback "jellyscale/internal/spec"
)

// soundRig is a rig whose spec is a sound track made by itself, with its first stored pieces left by an earlier play.
func soundRig(t *testing.T, stored int) *rig {
	t.Helper()
	r := newRig(t, nil)
	r.spec.AudioOnly, r.spec.AudioEncode, r.spec.AudioEncodeChannels = true, "aac", 2
	r.spec.Width, r.spec.Height, r.spec.VideoBitrate = 0, 0, 0
	r.hash = r.spec.Hash()
	r.storedRun(t, 0, 0, stored)
	r.otherRow(t, "done", "", 0, stored)
	return r
}

// otherSound is another sound track, which costs what the rig's does.
func (r *rig) otherSound() playback.Spec {
	spec := r.spec
	spec.AudioBitrate += 1000
	return spec
}

// askStored is the ask for a stored piece of the sound, which looks ahead of it.
func (r *rig) askStored(t *testing.T, j *Jobs, psid string, n int) {
	t.Helper()
	if err := r.keepAhead(t, j, psid, n); err != nil {
		t.Fatal(err)
	}
}

// queuedFor are the starts of the playback's jobs of the rig's sound that wait for a worker, reserved or not.
func (r *rig) queuedFor(t *testing.T, psid string, reserved bool) int {
	t.Helper()
	return r.count(t, "SELECT COALESCE(max(start_segment), -1) FROM transcode_jobs WHERE spec_hash = $1 AND owner = $2 AND state = 'queued' AND reserved = $3", r.hash, psid, reserved)
}

// A play reads stored sound without asking a job for it, so the job it reserved would first be asked for the piece past
// the stored ones, and the sound would stop while that job starts. The ask for a stored piece starts it instead, where
// the stored sound ends, whether or not the reserved start's window reaches that far.
func TestStoredSoundQueuesTheNextBeforeItRunsOut(t *testing.T) {
	for _, c := range []struct {
		name   string
		stored int
	}{
		{"the stored sound ends near the reserved start", 2},
		{"the stored sound ends far past the reserved start", 10},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := soundRig(t, c.stored)
			r.addNode(t, "w", 64, playback.OutputVersion)
			j := r.jobs(t)
			r.reserve(t, j, psid(0), 0)
			reserved := r.queued(t)[0].ID
			r.askStored(t, j, psid(0), 0)
			r.askStored(t, j, psid(0), 1) // Queues no other.
			rows := r.queued(t)
			if len(rows) != 1 || rows[0].ID != reserved || r.queuedFor(t, psid(0), false) != c.stored {
				t.Fatalf("queued jobs = %+v, want the reserved job %d, promoted to start at segment %d", rows, reserved, c.stored)
			}
		})
	}
}

// Sound queued ahead is made in the room the playback's reservation holds, so another viewer's Play finds the same
// room it would have.
func TestSoundQueuedAheadTakesNoRoomFromAnotherViewersPlay(t *testing.T) {
	r := soundRig(t, 10)
	r.addNode(t, "w", 2*r.spec.Cost(), playback.OutputVersion)
	j := r.jobs(t)
	r.reserve(t, j, psid(0), 0)
	r.askStored(t, j, psid(0), 0)
	if got := r.queuedFor(t, psid(0), false); got != 10 {
		t.Fatalf("the sound queued ahead starts at %d, want 10", got)
	}
	other := r.otherSound()
	a, err := j.Reserve(context.Background(), Reservation{Spec: other, Segments: 30, Viewer: r.viewer(psid(1)), UserID: r.user}, nil)
	if err != nil || a.Reason != "" || a.JobID == 0 {
		t.Fatalf("another viewer's Play = %+v, %v; want admitted", a, err)
	}
}

// Once the reservation is gone, sound is queued ahead only where there is room at that moment.
func TestSoundWhoseReservationIsGoneIsQueuedAheadOnlyInFreeRoom(t *testing.T) {
	for _, c := range []struct {
		name  string
		taken bool
		want  int
	}{
		{"the room is free", false, 10},
		{"another viewer has taken the room", true, -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := soundRig(t, 10)
			r.addNode(t, "w", r.spec.Cost(), playback.OutputVersion)
			j := r.jobs(t)
			r.reserve(t, j, psid(0), 0)
			r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE owner = $1", psid(0))
			var other int64
			if c.taken {
				other = r.addJob(t, r.otherSound(), "running", "w", false, 0)
			}
			r.askStored(t, j, psid(0), 0)
			if got := r.queuedFor(t, psid(0), false); got != c.want {
				t.Errorf("the sound queued ahead starts at %d, want %d (-1: none) (rows %+v)", got, c.want, r.rowsOf(t, r.hash))
			}
			if c.taken && r.state(t, other) != "running" {
				t.Errorf("the other viewer's job is %s, want running", r.state(t, other))
			}
		})
	}
}

// A viewer who leaves takes the sound queued ahead along, and an ask still on its way queues no other.
func TestSoundQueuedAheadStopsWhenTheViewerLeaves(t *testing.T) {
	r := soundRig(t, 10)
	r.addNode(t, "w", 64, playback.OutputVersion)
	j := r.jobs(t)
	r.reserve(t, j, psid(0), 0)
	r.askStored(t, j, psid(0), 0)
	if got := r.queuedFor(t, psid(0), false); got != 10 {
		t.Fatalf("the sound queued ahead starts at %d, want 10", got)
	}
	if err := j.Stop(context.Background(), r.user, psid(0), "device", r.spec.Item); err != nil {
		t.Fatal(err)
	}
	if err := j.KeepAhead(context.Background(), r.spec, r.hash, 0, playback.OutputVersion, playback.EncodedLayout(90*ticksPerSecond), r.viewer(psid(0)), 1); err != nil {
		t.Fatal(err)
	}
	if rows := r.queued(t); len(rows) != 0 {
		t.Errorf("jobs still queued after the viewer left: %+v", rows)
	}
}

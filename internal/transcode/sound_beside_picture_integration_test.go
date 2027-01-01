//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A Play of separate picture and sound is admitted, and claimed, on what the picture costs in cores: the sound beside it
// costs next to nothing and must not lose the viewer a worker that holds the picture.

// besidePlay is one viewer's picture and sound.
type besidePlay struct {
	id, user       string
	picture, sound playback.Spec
}

func newBesidePlay(id, user, source string) besidePlay {
	return besidePlay{
		id:      id,
		user:    "00000000-0000-0000-0000-0000000000" + user,
		picture: playback.Spec{Item: "item1", Source: source, ETag: "etag", AudioIndex: -1, Level: 41, Width: 1280, Height: 720, VideoBitrate: 4_000_000},
		sound:   playback.Spec{Item: "item1", Source: source, ETag: "etag", AudioIndex: 1, AudioBitrate: 128_000, AudioEncode: "aac", AudioEncodeChannels: 2, AudioOnly: true},
	}
}

func (p besidePlay) requests(specs ...playback.Spec) (reqs []Reservation) {
	viewer := Viewer{PlaySessionID: p.id, UserID: p.user, DeviceID: p.id, Item: "item1"}
	for _, spec := range specs {
		reqs = append(reqs, Reservation{Spec: spec, Segments: 4, Viewer: viewer, UserID: p.user, GraceUntil: time.Now().Add(time.Second)})
	}
	return reqs
}

// admit asks for specs as one Play does, first looking and then reserving, and requires both to answer alike.
func (r *rig) admit(t *testing.T, p besidePlay, specs ...playback.Spec) []Admission {
	t.Helper()
	jobs := r.jobs(t)
	looked, err := jobs.LookAtBatch(context.Background(), p.requests(specs...))
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := jobs.ReserveBatch(context.Background(), p.requests(specs...), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range reserved {
		if looked[i].Reason != reserved[i].Reason {
			t.Fatalf("%s: look answers %q and reserve %q for request %d (%s)", p.id, looked[i].Reason, reserved[i].Reason, i, reserved[i].Text)
		}
	}
	return reserved
}

func (r *rig) admitted(t *testing.T, p besidePlay) (picture, sound int64) {
	t.Helper()
	got := r.admit(t, p, p.picture, p.sound)
	if got[0].Reason != "" || got[1].Reason != "" {
		t.Fatalf("%s refused: picture %q %s, sound %q %s", p.id, got[0].Reason, got[0].Text, got[1].Reason, got[1].Text)
	}
	return got[0].JobID, got[1].JobID
}

// ask is the playback's first media request for a reserved job.
func (r *rig) ask(t *testing.T, id int64) {
	t.Helper()
	r.exec(t, "UPDATE transcode_jobs SET reserved = false WHERE id = $1", id)
}

func (r *rig) claimer(t *testing.T, id string, cores float64) *Worker {
	t.Helper()
	r.addBudgetNode(t, id, cores, 8*playback.GiB, 8*playback.GiB)
	r.exec(t, "UPDATE transcode_nodes SET start_cores = cores WHERE id = $1", id)
	return &Worker{Pool: r.pool, ID: id, Cores: cores, Log: r.log}
}

// claimsNext requires w to take job next, or nothing where job is zero.
func claimsNext(t *testing.T, w *Worker, job int64) {
	t.Helper()
	got, ok, err := w.claim(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if job == 0 {
		if ok {
			t.Fatalf("%s claimed job %d, want none", w.ID, got.ID)
		}
		return
	}
	if !ok || got.ID != job {
		t.Fatalf("%s claimed (%d, %v), want job %d", w.ID, got.ID, ok, job)
	}
}

func TestAPicturesCoresAloneDecideAPlayOfPictureAndSound(t *testing.T) {
	first, second := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-second", "02", "src2")

	t.Run("a picture that fills the worker carries its sound, and no second Play", func(t *testing.T) {
		r := newRig(t, nil)
		r.claimer(t, "w1", first.picture.Cost())
		r.admitted(t, first)
		if got := r.admit(t, second, second.picture, second.sound); got[0].Reason != playback.NoWorkerWithFreeCores {
			t.Fatalf("second Play on a full worker = %+v, want %s", got[0], playback.NoWorkerWithFreeCores)
		}
	})
	t.Run("a picture another viewer's Play already has carries this viewer's sound", func(t *testing.T) {
		r := newRig(t, nil)
		w := r.claimer(t, "w1", first.picture.Cost())
		picture, sound := r.admitted(t, first)
		joiner := newBesidePlay("ps-joiner", "03", "src1")
		joiner.sound.AudioBitrate = 192_000
		_, joinedSound := r.admitted(t, joiner)
		r.ask(t, picture)
		claimsNext(t, w, picture)
		r.ask(t, joinedSound)
		claimsNext(t, w, joinedSound)
		r.ask(t, sound)
		claimsNext(t, w, sound)
	})
	t.Run("a sound asked alone is held to the cores", func(t *testing.T) {
		r := newRig(t, nil)
		r.claimer(t, "w1", first.picture.Cost())
		r.admitted(t, first)
		if got := r.admit(t, second, second.sound); got[0].Reason != playback.NoWorkerWithFreeCores {
			t.Fatalf("sound alone on a full worker = %+v, want %s", got[0], playback.NoWorkerWithFreeCores)
		}
	})
	t.Run("the sound still needs its memory", func(t *testing.T) {
		r := newRig(t, nil)
		memory, _, err := first.picture.Price()
		if err != nil {
			t.Fatal(err)
		}
		r.addBudgetNode(t, "w1", first.picture.Cost(), memory, 8*playback.GiB)
		got := r.admit(t, first, first.picture, first.sound)
		if got[0].Reason != "" || got[1].Reason != playback.NoWorkerWithFreeMemory {
			t.Fatalf("with memory for the picture alone: picture %q, sound %q, want the sound refused for %s", got[0].Reason, got[1].Reason, playback.NoWorkerWithFreeMemory)
		}
	})
}

func TestAPicturesWorkerClaimsItsSound(t *testing.T) {
	first := newBesidePlay("ps-first", "01", "src1")

	t.Run("picture first", func(t *testing.T) {
		r := newRig(t, nil)
		w := r.claimer(t, "w1", first.picture.Cost())
		picture, sound := r.admitted(t, first)
		r.ask(t, picture)
		claimsNext(t, w, picture)
		r.ask(t, sound)
		claimsNext(t, w, sound)
	})
	t.Run("sound first, and again after the picture restarts", func(t *testing.T) {
		r := newRig(t, nil)
		w := r.claimer(t, "w1", first.picture.Cost())
		picture, sound := r.admitted(t, first)
		r.ask(t, sound)
		claimsNext(t, w, sound)
		r.ask(t, picture)
		claimsNext(t, w, picture)
		r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = $1", picture)
		restarted, _, _, err := r.jobs(t).place(context.Background(), first.picture, first.picture.Hash(), 0, first.id, 1, 1, false, false)
		if err != nil {
			t.Fatal(err)
		}
		claimsNext(t, w, restarted)
	})
	t.Run("another viewer's older reservation does not hold it back", func(t *testing.T) {
		r := newRig(t, nil)
		second := newBesidePlay("ps-second", "02", "src2")
		w := r.claimer(t, "w1", first.picture.Cost()+first.sound.Cost()+second.picture.Cost())
		r.admitted(t, first)
		picture, sound := r.admitted(t, second)
		r.ask(t, picture)
		claimsNext(t, w, picture)
		r.ask(t, sound)
		claimsNext(t, w, sound)
	})
	t.Run("a full worker without the picture leaves it, and a free one takes it", func(t *testing.T) {
		r := newRig(t, nil)
		w1 := r.claimer(t, "w1", first.picture.Cost())
		picture, sound := r.admitted(t, first)
		r.ask(t, picture)
		claimsNext(t, w1, picture)
		full := r.claimer(t, "w2", first.picture.Cost())
		r.addPricedJob(t, newBesidePlay("ps-other", "09", "src9").picture, "w2", "ps-other", false, 0, 4)
		r.ask(t, sound)
		claimsNext(t, full, 0)
		claimsNext(t, r.claimer(t, "w3", 1), sound)
	})
	t.Run("another viewer's sound still counts against a picture", func(t *testing.T) {
		r := newRig(t, nil)
		w := r.claimer(t, "w1", first.picture.Cost())
		picture, _ := r.admitted(t, first)
		r.addPricedJob(t, newBesidePlay("ps-other", "09", "src9").sound, "w1", "ps-other", false, 0, 4)
		r.ask(t, picture)
		claimsNext(t, w, 0)
	})
}

func TestAPictureAndItsSoundMoveTogetherWhenTheirWorkerIsLost(t *testing.T) {
	first := newBesidePlay("ps-first", "01", "src1")
	for _, order := range []string{"picture asked first", "sound asked first"} {
		t.Run(order, func(t *testing.T) {
			r := newRig(t, nil)
			lost := r.claimer(t, "w1", first.picture.Cost())
			picture, sound := r.admitted(t, first)
			r.ask(t, picture)
			claimsNext(t, lost, picture)
			r.ask(t, sound)
			claimsNext(t, lost, sound)
			r.exec(t, "UPDATE transcode_jobs SET lease_expires_at = now() - interval '1 second' WHERE worker = 'w1'")
			r.exec(t, "DELETE FROM transcode_nodes WHERE id = 'w1'")
			w := r.claimer(t, "w2", first.picture.Cost())
			place := func(spec playback.Spec) int64 {
				t.Helper()
				id, _, _, err := r.jobs(t).place(context.Background(), spec, spec.Hash(), 0, first.id, 1, 1, false, false)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			if order == "sound asked first" {
				claimsNext(t, w, place(first.sound))
				claimsNext(t, w, place(first.picture))
				return
			}
			claimsNext(t, w, place(first.picture))
			claimsNext(t, w, place(first.sound))
		})
	}
}

// A helper speeds another viewer's playback up. The sound needs none stopped: its picture's worker takes it.
func TestNoHelperGivesWayForASoundItsPicturesWorkerTakes(t *testing.T) {
	first, other := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-other", "09", "src9")
	r := newRig(t, nil)
	w := r.claimer(t, "w1", first.picture.Cost())
	picture, sound := r.admitted(t, first)
	r.ask(t, picture)
	claimsNext(t, w, picture)
	r.claimer(t, "w2", other.picture.Cost())
	helper := r.addPricedJob(t, other.picture, "w2", "helper", true, 0, 4)
	if _, _, _, err := r.jobs(t).place(context.Background(), first.sound, first.sound.Hash(), 0, first.id, 0, 0, false, false); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := r.pool.QueryRow(context.Background(), "SELECT state FROM transcode_jobs WHERE id = $1", helper).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "running" {
		t.Fatalf("helper is %s after the sound %d was asked for, want running", state, sound)
	}
	claimsNext(t, w, sound)
}

func TestAPressedWorkerTakesOnlyTheSoundOfItsOwnPicture(t *testing.T) {
	t.Setenv(cpuRequestEnv, "8000") // With no bound on the kernel: a pod with a CPU request and no limit.
	first, second := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-second", "02", "src2")
	r := newRig(t, nil)
	kernel := &fakeKernel{cpus: 8, pressureOK: true}
	w := r.claimer(t, "w1", 8)
	w.Kernel = kernel
	picture, sound := r.admitted(t, first)
	r.ask(t, picture)
	claimsNext(t, w, picture)

	kernel.pressure = 50
	// Another viewer's picture and sound wait: both are new work, and the picture, which this worker leaves, does not
	// hold back the sound it does take.
	otherPicture, otherSound := r.admitted(t, second)
	r.ask(t, otherPicture)
	r.ask(t, otherSound)
	claimsNext(t, w, 0)
	r.ask(t, sound)
	claimsNext(t, w, sound)
	claimsNext(t, w, 0)
}

// place is a first media request for a job that is gone: a restart.
func (r *rig) place(t *testing.T, spec playback.Spec, playSession string) int64 {
	t.Helper()
	id, _, _, err := r.jobs(t).place(context.Background(), spec, spec.Hash(), 0, playSession, 0, 0, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (r *rig) cancel(t *testing.T, id int64) {
	t.Helper()
	r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = $1", id)
}

func TestAHelperGivesWayForAPictureWhoseSoundRuns(t *testing.T) {
	first, other := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-other", "09", "src9")
	for _, how := range []string{"restarted", "left waiting in the queue"} {
		t.Run(how, func(t *testing.T) {
			r := newRig(t, nil)
			w := r.claimer(t, "w1", first.picture.Cost())
			picture, sound := r.admitted(t, first)
			r.ask(t, sound)
			claimsNext(t, w, sound)
			helper := r.addPricedJob(t, other.picture, "w1", "helper", true, 0, 4)
			r.ask(t, picture)
			claimsNext(t, w, 0) // The helper holds the room.
			if how == "restarted" {
				r.cancel(t, picture)
				picture = r.place(t, first.picture, first.id)
			} else if err := r.jobs(t).makeRoom(context.Background(), picture); err != nil {
				t.Fatal(err)
			}
			if state := r.jobState(t, helper); state == "running" {
				t.Fatalf("the helper still runs beside the waiting picture")
			}
			claimsNext(t, w, picture)
		})
	}
}

// Two people start the same film: one picture and one sound, each heard by both.
func TestASharedSoundIsNoBurdenToItsSharedPicture(t *testing.T) {
	first, joiner := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-joiner", "03", "src1")
	for _, how := range []string{"sound asked first", "picture restarted by the joiner"} {
		t.Run(how, func(t *testing.T) {
			r := newRig(t, nil)
			w := r.claimer(t, "w1", first.picture.Cost())
			picture, sound := r.admitted(t, first)
			if p, s := r.admitted(t, joiner); p != picture || s != sound {
				t.Fatalf("the joiner got jobs %d and %d, want %d and %d", p, s, picture, sound)
			}
			r.ask(t, sound)
			claimsNext(t, w, sound)
			r.ask(t, picture)
			if how != "sound asked first" {
				r.cancel(t, picture)
				picture = r.place(t, first.picture, joiner.id)
			}
			claimsNext(t, w, picture)
		})
	}
}

// Only a helper makes the picture: no worker would take the sound as beside it, so it is held to the cores.
func TestAPictureOnlyAHelperMakesCarriesNoSound(t *testing.T) {
	first, other := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-other", "09", "src9")
	r := newRig(t, nil)
	r.claimer(t, "w1", first.picture.Cost())
	r.addPricedJob(t, other.picture, "w1", "ps-other", false, 0, 4)
	r.addPricedJob(t, first.picture, "w1", "helper", true, 0, 4)
	if got := r.admit(t, first, first.picture, first.sound); got[1].Reason != playback.NoWorkerWithFreeCores {
		t.Fatalf("sound beside a helper on a full worker = %+v, want %s", got[1], playback.NoWorkerWithFreeCores)
	}
}

// Play let the sound in on a worker that has no cores for it, so where the picture's worker cannot hold it, that one takes it.
func TestASoundItsPicturesWorkerCannotHoldIsTakenElsewhere(t *testing.T) {
	first, other := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-other", "09", "src9")
	memory, _, err := first.picture.Price()
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, nil)
	w1 := r.claimer(t, "w1", first.picture.Cost())
	r.exec(t, "UPDATE transcode_nodes SET memory_budget = $1 WHERE id = 'w1'", memory)
	w2 := r.claimer(t, "w2", first.picture.Cost())
	r.addPricedJob(t, other.picture, "w2", "ps-other", false, 0, 4)
	picture, sound := r.admitted(t, first)
	r.ask(t, picture)
	claimsNext(t, w1, picture)
	r.ask(t, sound)
	claimsNext(t, w1, 0)
	claimsNext(t, w2, sound)
}

// Only one worker can hold the picture, and its sound is asked for first: what was reserved there stays the picture's.
func TestASoundTakesNoMemoryItsPictureWasPromised(t *testing.T) {
	first := newBesidePlay("ps-first", "01", "src1")
	pictureMemory, _, err := first.picture.Price()
	if err != nil {
		t.Fatal(err)
	}
	soundMemory, _, err := first.sound.Price()
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, nil)
	w1 := r.claimer(t, "w1", first.picture.Cost())
	r.exec(t, "UPDATE transcode_nodes SET memory_budget = $1 WHERE id = 'w1'", pictureMemory)
	w2 := r.claimer(t, "w2", first.picture.Cost())
	r.exec(t, "UPDATE transcode_nodes SET memory_budget = $1 WHERE id = 'w2'", soundMemory)
	picture, sound := r.admitted(t, first)
	r.ask(t, sound)
	claimsNext(t, w1, 0)
	claimsNext(t, w2, sound)
	r.ask(t, picture)
	claimsNext(t, w1, picture)
}

// Two pictures share a sound, and one of their workers can hold it: no full third worker takes it.
func TestAFullWorkerLeavesASharedSoundOnePicturesWorkerCanHold(t *testing.T) {
	first, joiner, other := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-joiner", "03", "src1"), newBesidePlay("ps-other", "09", "src9")
	joiner.picture.VideoBitrate = 3_000_000 // A picture of its own beside the same sound.
	memory, _, err := first.picture.Price()
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, nil)
	w1 := r.claimer(t, "w1", first.picture.Cost())
	picture, sound := r.admitted(t, first)
	r.ask(t, picture)
	claimsNext(t, w1, picture)
	r.exec(t, "UPDATE transcode_nodes SET memory_budget = $1 WHERE id = 'w1'", memory) // No room left for the sound.
	w2 := r.claimer(t, "w2", 2*joiner.picture.Cost())
	joined, shared := r.admitted(t, joiner)
	if shared != sound {
		t.Fatalf("the joiner got sound %d, want %d", shared, sound)
	}
	r.ask(t, joined)
	claimsNext(t, w2, joined)
	full := r.claimer(t, "w3", first.picture.Cost())
	r.addPricedJob(t, other.picture, "w3", "ps-other", false, 0, 4)
	r.ask(t, sound)
	claimsNext(t, full, 0)
	claimsNext(t, w2, sound)
}

// A joiner's first request promotes the picture another viewer reserved: that viewer's sound still does not count.
func TestAJoinersPromotionCountsNoSoundAgainstThePicture(t *testing.T) {
	first, other := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-other", "09", "src9")
	r := newRig(t, nil)
	w := r.claimer(t, "w1", 2*first.picture.Cost())
	picture, sound := r.admitted(t, first)
	r.ask(t, sound)
	claimsNext(t, w, sound)
	helper := r.addPricedJob(t, other.picture, "w1", "helper", true, 0, 4)
	if got := r.place(t, first.picture, "ps-joiner"); got != picture {
		t.Fatalf("the joiner got job %d, want %d", got, picture)
	}
	if state := r.jobState(t, helper); state != "running" {
		t.Fatalf("helper is %s, stopped for a sound beside the picture; want running", state)
	}
	claimsNext(t, w, picture)
}

// Another viewer's Play was let in before this one: a sound let in without cores, wherever its picture runs, does not
// keep that viewer's picture from starting, and lets no further picture in.
func TestNoSoundBesideAPictureKeepsAnotherViewersPictureFromStarting(t *testing.T) {
	first, other, third := newBesidePlay("ps-first", "01", "src1"), newBesidePlay("ps-other", "09", "src9"), newBesidePlay("ps-third", "07", "src7")
	cost := first.picture.Cost()
	memory, _, err := first.picture.Price()
	if err != nil {
		t.Fatal(err)
	}
	for _, where := range []string{"on that worker", "on another worker"} {
		t.Run("its picture "+where, func(t *testing.T) {
			r := newRig(t, nil)
			// w takes both the sound and the other viewer's picture; the picture beside the sound runs on host.
			w := r.claimer(t, "w1", cost)
			if where == "on that worker" {
				r.exec(t, "UPDATE transcode_nodes SET cores = $1, start_cores = $1 WHERE id = 'w1'", 2*cost)
				w.Cores = 2 * cost
			}
			waiting := r.admit(t, other, other.picture)[0].JobID
			host := w
			if where == "on another worker" {
				host = r.claimer(t, "w2", cost)
			}
			picture, sound := r.admitted(t, first)
			r.ask(t, picture)
			claimsNext(t, host, picture)
			if host != w {
				r.exec(t, "UPDATE transcode_nodes SET memory_budget = $1 WHERE id = 'w2'", memory) // No room for the sound.
			}
			r.ask(t, sound)
			claimsNext(t, w, sound)
			r.ask(t, waiting)
			claimsNext(t, w, waiting)

			// Admission still counts the sound: room for one more picture less the sound is no room for it.
			r.exec(t, "UPDATE transcode_nodes SET cores = cores + $1, start_cores = cores + $1 WHERE id = 'w1'", cost)
			if got := r.admit(t, third, third.picture)[0]; got.Reason == "" {
				t.Fatalf("a further picture was let in: job %d", got.JobID)
			}
		})
	}
}

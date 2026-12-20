//go:build integration

package transcode

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// Helper capacity goes to the viewer with the least film made ahead of it. Where a cluster has room for fewer
// helpers than viewers ask for, the neediest has it whichever asked first; a helper, queued or running, gives way
// to a viewer only while that viewer has a chunk (4 segments, 16 s) less film ahead than the viewer it serves, and
// never where a viewer near the end of its made film depends on it; and a new viewer's job stops the helper of the
// viewer with the most film ahead first. A viewer's film ahead is what the rows say: from the segment it asked for
// last to the end of the made run from there, or none where that segment is the one a run ends at or a live job
// begins at, that is, where the viewer waits on film.
//
// Mutants each must fail: the first asker keeps the room (no stop at all); a stop with no margin, or with a
// margin of one, two or three segments, or one that takes a margin of exactly four to be too little (the margin and
// handover checks); a helper that has made a segment held back (the hot-helper check); a helper a near-end viewer
// depends on stopped; a gap, a viewer who stopped asking, a second viewer's film or a lost worker's film mis-counted
// (the film-ahead checks); a viewer whose film is not in the rows counted as having none (the cached-film checks); a
// viewer who waits on the next segment counted as unknown or as having a segment ahead, a stopped job, a swept run or
// a prepared rendition's job taken to show it (the frontier checks); a play slowed by its store taking a helper; the
// stopped helper's worker named slow; a stop of more helpers than the asker needs, or of the shallowest first; a new
// viewer's job stopping the furthest-started helper, or one a near-end viewer depends on, or, where two workers share
// the job, the helper of the viewer with the least film ahead.

// play is a viewer's play: its job, on the worker that asks for its helpers, and the viewer.
type play struct {
	spec    playback.Spec
	job     int64
	session string
	worker  *Worker
}

// playing is a viewer at segment at of a film whose own job, on worker, has made ahead segments from there. The
// job fills a worker of costFree cores, which then has no room for a helper of its film (a helper never runs
// beside its own job).
func (r *rig) playing(t *testing.T, worker string, at, ahead int) play {
	t.Helper()
	spec, job := r.running(t, "sdr1080", worker)
	p := play{spec: spec, job: job, session: r.watchedBy(t, spec, "device"), worker: &Worker{Pool: r.pool, ID: worker, Cores: costFree}}
	r.moveTo(t, p, at, ahead)
	return p
}

// moveTo is where the play stands after the viewer's asks and its job's segments: at segment at, with ahead made
// from there.
func (r *rig) moveTo(t *testing.T, p play, at, ahead int) {
	t.Helper()
	r.exec(t, "UPDATE transcode_jobs SET next_segment = $2 WHERE id = $1", p.job, at+ahead)
	r.standAt(t, p, at)
}

func (r *rig) standAt(t *testing.T, p play, at int) {
	t.Helper()
	r.exec(t, "UPDATE transcode_viewers SET segment = $2 WHERE play_session_id = $1", p.session, at)
}

// alsoWatching is another viewer of the play's film, at segment at.
func (r *rig) alsoWatching(t *testing.T, p play, device string, at int) string {
	t.Helper()
	session := r.watchedBy(t, p.spec, device)
	r.exec(t, "UPDATE transcode_viewers SET segment = $2 WHERE play_session_id = $1", session, at)
	return session
}

// madeAt is segments [start, next) of the spec made by a helper that has since ended.
func (r *rig) madeAt(t *testing.T, spec playback.Spec, start, next int) {
	t.Helper()
	r.helperAt(t, spec, "done", "", start, next, 0)
}

// helperAt is a helper row of the spec as a worker leaves it: over segments [start, next), of which none is made
// while next is start.
func (r *rig) helperAt(t *testing.T, spec playback.Spec, state, worker string, start, next int, age time.Duration) int64 {
	t.Helper()
	id := r.addJob(t, spec, state, worker, true, age)
	r.exec(t, "UPDATE transcode_jobs SET start_segment = $2, next_segment = $3 WHERE id = $1", id, start, next)
	return id
}

// ask is what the play's worker does on a heartbeat: ask for a helper for the chunk at segment 12.
func (p play) ask() error {
	_, err := p.worker.insertHelper(context.Background(), claimed{ID: p.job, Hash: p.spec.Hash(), Spec: p.spec}, 3, 12)
	return err
}

func (p play) asks(t *testing.T) {
	t.Helper()
	if err := p.ask(); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) helpersOfPlay(t *testing.T, p play) int {
	t.Helper()
	return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND helper AND state IN ('queued', 'running')", p.spec.Hash())
}

func (r *rig) stoppedHelpers(t *testing.T) int {
	t.Helper()
	return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE helper AND state = 'cancelled'")
}

// wantHelperOf says the play has the helper and the other none: the cluster has room for one.
func (r *rig) wantHelperOf(t *testing.T, has, not play) {
	t.Helper()
	if n := r.helpersOfPlay(t, has); n != 1 {
		t.Errorf("the play that should have the one helper has %d", n)
	}
	if n := r.helpersOfPlay(t, not); n != 0 {
		t.Errorf("the other play has %d helpers beside the one the room is for", n)
	}
	if n := r.helperRowsAll(t); n != 1 {
		t.Errorf("%d helpers are queued or running with the room of one", n)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE NOT helper AND state = 'cancelled'"); n != 0 {
		t.Errorf("%d of the viewers' own jobs were stopped for a helper", n)
	}
}

// scarce is a cluster with room for one helper in all: workers a and b run the viewers' jobs and have no core left,
// and c has exactly one helper's cost free. The deep viewer has 8 segments made ahead, the shallow one 3.
func scarce(t *testing.T) (r *rig, deep, shallow play) {
	t.Helper()
	r = newRig(t, nil)
	for _, id := range []string{"a", "b", "c"} {
		r.addNode(t, id, costFree, playback.OutputVersion)
	}
	return r, r.playing(t, "a", 0, 8), r.playing(t, "b", 0, 3)
}

// The one helper goes to the viewer with the least film ahead, whichever of the two asked first. Today the first
// asker keeps it.
func TestTheOneHelperGoesToTheViewerWithTheLeastFilmAheadWhicheverAsksFirst(t *testing.T) {
	for _, deepFirst := range []bool{true, false} {
		t.Run("the deeper viewer asks first: "+strconv.FormatBool(deepFirst), func(t *testing.T) {
			r, deep, shallow := scarce(t)
			asks := []play{shallow, deep}
			if deepFirst {
				asks = []play{deep, shallow}
			}
			for _, p := range asks {
				p.asks(t)
			}
			r.wantHelperOf(t, shallow, deep)
		})
	}
}

// A helper gives way to a viewer with less film ahead whatever it has done: a queued one, one warming up, and one that
// has made segments and goes on into its chunk, which may hold its room as long as the viewer plays. Only a helper a
// viewer near the end of its made film depends on stays: that viewer has 8 segments ahead where the first plays, and a
// second viewer of the film is at the end of the made film, where the helper's next segment is.
func TestAHelperGivesWayToAViewerWithLessFilmAheadUnlessANearEndViewerDependsOnIt(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		next        int
		second      bool
		stops       bool
	}{
		{"queued", "queued", 12, false, true},
		{"running and warming up", "running", 12, false, true},
		{"running and a segment made", "running", 13, false, true},
		{"running, with a viewer at the end of the made film it makes next", "running", 41, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, deep, shallow := scarce(t)
			worker := ""
			if tc.state == "running" {
				worker = "c"
			}
			start := 12
			if tc.second {
				r.alsoWatching(t, deep, "second", 40)
				start = tc.next
			}
			held := r.helperAt(t, deep.spec, tc.state, worker, start, tc.next, 2*time.Second)
			shallow.asks(t)
			if !tc.stops {
				if got := r.state(t, held); got != tc.state {
					t.Errorf("the deeper viewer's helper is %s, want it left %s", got, tc.state)
				}
				if n := r.helpersOfPlay(t, shallow); n != 0 {
					t.Errorf("the shallower viewer has %d helpers where the room is held", n)
				}
				return
			}
			if got := r.state(t, held); got != "cancelled" {
				t.Errorf("the deeper viewer's helper is %s, want cancelled", got)
			}
			r.wantHelperOf(t, shallow, deep)
		})
	}
}

// The margin: a viewer takes another's helper only with a chunk, 4 segments, less film ahead than it (the holder has 8).
func TestAHelperStopsForAShallowerViewerOnlyFromTheMarginOn(t *testing.T) {
	for _, tc := range []struct {
		asker int
		stops bool
	}{{8, false}, {7, false}, {6, false}, {5, false}, {4, true}, {3, true}, {1, true}} {
		t.Run(strconv.Itoa(tc.asker)+" segments ahead against 8", func(t *testing.T) {
			r, deep, asker := scarce(t)
			r.moveTo(t, asker, 0, tc.asker)
			held := r.helperAt(t, deep.spec, "running", "c", 12, 12, 0)
			asker.asks(t)
			want := "running"
			if tc.stops {
				want = "cancelled"
			}
			if got := r.state(t, held); got != want {
				t.Errorf("the helper is %s, want %s", got, want)
			}
		})
	}
}

// Film ahead that wavers by up to three segments between two viewers never moves a helper from one to the other: over
// many rounds the same helper holds the room, and none is stopped, whichever of the two is deeper in a round.
func TestAHelperStaysWhereItIsWhileTheFilmAheadWaversWithinTheMargin(t *testing.T) {
	r, a, b := scarce(t)
	held := r.helperAt(t, a.spec, "running", "c", 12, 12, 0)
	for round := range 20 {
		// The holder's viewer is three segments deeper than the other's, and every other round the other way about.
		deeper, shallower := 8, 5
		if round%2 == 1 {
			deeper, shallower = 5, 8
		}
		r.moveTo(t, a, 0, deeper)
		r.moveTo(t, b, 0, shallower)
		b.asks(t)
		if got := r.state(t, held); got != "running" {
			t.Fatalf("round %d: the helper is %s, want it where it was", round, got)
		}
	}
	if n := r.stoppedHelpers(t); n != 0 {
		t.Errorf("%d helpers were stopped while the film ahead wavered within the margin", n)
	}
	if n := r.helpersOfPlay(t, b); n != 0 {
		t.Errorf("the other viewer has %d helpers", n)
	}
}

func (r *rig) liveHelperID(t *testing.T, p play) int64 {
	t.Helper()
	var id int64
	if err := r.pool.QueryRow(context.Background(), "SELECT COALESCE(max(id), 0) FROM transcode_jobs WHERE spec_hash = $1 AND helper AND state IN ('queued', 'running')", p.spec.Hash()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The bound on how long a viewer with a deep buffer waits: it is passed over while it has more film ahead than the
// holder's viewer, and for as long as it has less by no more than a chunk; its asks stop nothing meanwhile. Once its
// film ahead has run down to a chunk less than the holder's, the helper is its own.
func TestAViewerPassedOverIsServedOnceItsFilmAheadIsAChunkLessThanTheHoldersAndNotBefore(t *testing.T) {
	r, deep, shallow := scarce(t)
	deep.asks(t)
	shallow.asks(t)
	r.wantHelperOf(t, shallow, deep)
	served := r.liveHelperID(t, shallow)
	for range 5 {
		deep.asks(t)
	}
	r.wantHelperOf(t, shallow, deep)
	if got := r.liveHelperID(t, shallow); got != served {
		t.Errorf("the served viewer's helper is %d, was %d: it was handed over again", got, served)
	}
	if n := r.stoppedHelpers(t); n != 1 {
		t.Errorf("%d helpers were stopped, want the one that gave way", n)
	}

	// The helper made its chunk: with it the film ahead of the viewer it served has grown to 8, and without one the other's
	// has run down to 5. The served viewer asks again and has a new helper; the other, 3 segments behind it, is passed over.
	r.exec(t, "UPDATE transcode_jobs SET state = 'done', ended_at = now() WHERE id = $1", served)
	r.moveTo(t, shallow, 0, 8)
	r.moveTo(t, deep, 0, 5)
	shallow.asks(t)
	deep.asks(t)
	r.wantHelperOf(t, shallow, deep)
	if n := r.stoppedHelpers(t); n != 1 {
		t.Errorf("%d helpers were stopped, want the one of before: a viewer within a chunk of the holder's film ahead waits", n)
	}

	// A segment more run down, it is a chunk less, and the helper is its own.
	r.moveTo(t, deep, 0, 4)
	deep.asks(t)
	r.wantHelperOf(t, deep, shallow)
	if n := r.stoppedHelpers(t); n != 2 {
		t.Errorf("%d helpers were stopped, want the second given way", n)
	}
}

// A viewer takes only as many helpers as it needs, the one of the viewer with the most film ahead first.
func TestAViewerWithLittleFilmAheadStopsOnlyAsManyHelpersAsItNeedsTheDeepestFirst(t *testing.T) {
	r := newRig(t, nil)
	for _, id := range []string{"a", "b", "d"} {
		r.addNode(t, id, costFree, playback.OutputVersion)
	}
	r.addNode(t, "c", 2*costFree, playback.OutputVersion)
	deepest, deeper, shallow := r.playing(t, "a", 0, 9), r.playing(t, "b", 0, 7), r.playing(t, "d", 0, 3)
	// The helper of the viewer with less ahead of the two holders was queued first, so that no order of arrival answers.
	second := r.helperAt(t, deeper.spec, "running", "c", 12, 12, 0)
	first := r.helperAt(t, deepest.spec, "running", "c", 12, 12, 0)
	shallow.asks(t)
	if got := r.state(t, first); got != "cancelled" {
		t.Errorf("the helper of the viewer with 9 segments ahead is %s, want cancelled", got)
	}
	if got := r.state(t, second); got != "running" {
		t.Errorf("the helper of the viewer with 7 segments ahead is %s, want it left: one stop makes the room", got)
	}
	if n := r.helpersOfPlay(t, shallow); n != 1 {
		t.Errorf("the shallower viewer has %d helpers, want 1", n)
	}
}

// What a viewer has made ahead is read from rows alone: the made run from the segment it asked for last, over live
// viewers. A holder deep enough by this reading (8 segments, a warming helper) gives way to an asker who shows 3
// and not to one who shows 10; each case below changes the asker or the holder so as to move that reading.
func TestFilmAheadIsTheMadeRunOfTheLiveViewersWhoseFilmTheRowsShow(t *testing.T) {
	// stoppedBy asks as the shallow viewer after change, against a deep viewer's helper that is warming up.
	stoppedBy := func(t *testing.T, change func(r *rig, deep, shallow play)) bool {
		t.Helper()
		r, deep, shallow := scarce(t)
		change(r, deep, shallow)
		held := r.helperAt(t, deep.spec, "running", "c", 12, 12, 0)
		shallow.asks(t)
		return r.state(t, held) == "cancelled"
	}
	t.Run("the shallow viewer as it is: the helper stops", func(t *testing.T) {
		if !stoppedBy(t, func(*rig, play, play) {}) {
			t.Error("the helper did not stop")
		}
	})
	t.Run("a gap before a made chunk ends the film ahead: the chunk past it is not film the viewer can play", func(t *testing.T) {
		if !stoppedBy(t, func(r *rig, _, shallow play) { r.madeAt(t, shallow.spec, 8, 12) }) {
			t.Error("the helper did not stop: the chunk past the gap was counted as film ahead")
		}
	})
	t.Run("no gap: a made chunk that joins the run is film ahead", func(t *testing.T) {
		if stoppedBy(t, func(r *rig, _, shallow play) { r.madeAt(t, shallow.spec, 3, 10) }) {
			t.Error("the helper stopped for a viewer with 10 segments ahead")
		}
	})
	t.Run("two viewers at different places: the one with less film ahead counts", func(t *testing.T) {
		if !stoppedBy(t, func(r *rig, _, shallow play) {
			r.moveTo(t, shallow, 0, 10)
			r.alsoWatching(t, shallow, "second", 20)
			r.madeAt(t, shallow.spec, 20, 22)
		}) {
			t.Error("the helper did not stop for a play whose second viewer has 2 segments ahead")
		}
	})
	t.Run("a viewer who asked nothing for five minutes, paused, does not count", func(t *testing.T) {
		if stoppedBy(t, func(r *rig, _, shallow play) {
			r.moveTo(t, shallow, 0, 10)
			session := r.alsoWatching(t, shallow, "second", 20)
			r.madeAt(t, shallow.spec, 20, 22)
			r.exec(t, "UPDATE transcode_viewers SET last_seen_at = now() - interval '5 minutes' WHERE play_session_id = $1", session)
		}) {
			t.Error("the helper stopped for the film ahead of a viewer who asked nothing for five minutes")
		}
	})
	t.Run("a holder with a second viewer who has little ahead does not give way: that viewer's film ahead counts", func(t *testing.T) {
		r, deep, shallow := scarce(t)
		r.moveTo(t, shallow, 0, 4) // 4 against the holder's 8 would stop it; its second viewer has 3.
		r.alsoWatching(t, deep, "second", 20)
		r.madeAt(t, deep.spec, 20, 23)
		held := r.helperAt(t, deep.spec, "running", "c", 12, 12, 0)
		shallow.asks(t)
		if got := r.state(t, held); got != "running" {
			t.Errorf("the helper is %s, want it left for the viewer of its play with 3 ahead", got)
		}
	})
	t.Run("a holder whose viewer no row covers has no film ahead the rows show: it gives way", func(t *testing.T) {
		if !stoppedBy(t, func(r *rig, deep, _ play) { r.standAt(t, deep, 40) }) {
			t.Error("the helper did not stop though its viewer's film ahead is not known")
		}
	})
	t.Run("an asker whose place no row covers, cached film whose rows are gone, takes nothing; back where the rows are, it takes the helper", func(t *testing.T) {
		r, deep, shallow := scarce(t)
		held := r.helperAt(t, deep.spec, "running", "c", 12, 12, 0)
		r.standAt(t, shallow, 30)
		shallow.asks(t)
		if got := r.state(t, held); got != "running" {
			t.Fatalf("the helper is %s, want it left for a viewer whose film ahead is not known", got)
		}
		r.standAt(t, shallow, 0)
		shallow.asks(t)
		if got := r.state(t, held); got != "cancelled" {
			t.Errorf("the helper is %s, want cancelled for the viewer who seeked back to made film", got)
		}
	})
	t.Run("an asker at a place only a stopped job, a swept run and a prepared rendition's job reach takes nothing: none will make that segment next", func(t *testing.T) {
		if stoppedBy(t, func(r *rig, _, shallow play) {
			r.standAt(t, shallow, 30)
			r.helperAt(t, shallow.spec, "cancelled", "", 30, 30, 0) // Begun at the place and stopped with nothing made.
			swept := r.helperAt(t, shallow.spec, "cancelled", "", 20, 20, 0)
			r.exec(t, "UPDATE transcode_jobs SET stored_to = 30 WHERE id = $1", swept) // Made to 30 once, and swept since.
			prepared := r.helperAt(t, shallow.spec, "queued", "", 30, 30, 0)
			r.exec(t, "UPDATE transcode_jobs SET prepare = true WHERE id = $1", prepared)
		}) {
			t.Error("the helper stopped for a viewer whose film the rows do not show")
		}
	})
	t.Run("a play whose own job the store slows takes nothing: more conversion does not help it", func(t *testing.T) {
		if stoppedBy(t, func(r *rig, _, shallow play) {
			r.exec(t, "UPDATE transcode_jobs SET slow_cause = 'store' WHERE id = $1", shallow.job)
		}) {
			t.Error("the helper stopped for a viewer whose film is slowed by its store")
		}
	})
}

// A helper of a worker that is gone holds no room and is nobody's to stop, but the film it made before it was
// lost is made: it stays in its viewer's film ahead, so the viewer does not look needier than it is, and the helper
// that does hold the room stops for the shallower viewer.
func TestFilmMadeByALostWorkersHelperStillCountsAsFilmAhead(t *testing.T) {
	r, deep, shallow := scarce(t)
	r.moveTo(t, deep, 0, 3) // Its own job made 3 segments; the lost worker's helper made 5 more.
	r.addDeadNode(t, "lost", costFree)
	lost := r.helperAt(t, deep.spec, "running", "lost", 3, 8, 0)
	held := r.helperAt(t, deep.spec, "running", "c", 16, 16, 0)
	shallow.asks(t)
	if got := r.state(t, held); got != "cancelled" {
		t.Errorf("the helper that holds the room is %s, want cancelled: its viewer has 8 segments ahead, 5 of them made by a lost worker", got)
	}
	if got := r.state(t, lost); got != "running" {
		t.Errorf("the lost worker's helper is %s, want it left to the sweep", got)
	}
	if n := r.helpersOfPlay(t, shallow); n != 1 {
		t.Errorf("the shallower viewer has %d helpers, want 1", n)
	}
}

// A viewer who waits on the segment that is made next has none ahead and is the neediest there is, not a viewer the
// rows say nothing of: the segment it asked for is where its job's or a helper's made run ends, or where a job that
// has made nothing yet begins. Its helper is claimed before one of a viewer with film ahead, it takes the helper of a
// viewer with a chunk more, and a viewer with more takes none of its own.
func TestAViewerWaitingOnTheNextSegmentHasNoneAheadAndHelpGoesToItFirst(t *testing.T) {
	for _, tc := range []struct {
		name  string
		waits func(t *testing.T, r *rig, p play) // Puts the play's viewer where the rows show it waiting.
	}{
		{"at the end of its job's made film", func(t *testing.T, r *rig, p play) { r.moveTo(t, p, 3, 0) }},
		{"at the end of a run a helper's chunk made after its job's", func(t *testing.T, r *rig, p play) {
			r.madeAt(t, p.spec, 3, 6)
			r.standAt(t, p, 6)
		}},
		{"at the end of a run that stored_to lengthens", func(t *testing.T, r *rig, p play) {
			r.exec(t, "UPDATE transcode_jobs SET stored_to = 6 WHERE id = $1", r.helperAt(t, p.spec, "done", "", 3, 5, 0))
			r.standAt(t, p, 6)
		}},
		{"at the start of a job that has made nothing", func(t *testing.T, r *rig, p play) { r.moveTo(t, p, 0, 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("it takes the helper of a viewer with a chunk of film ahead", func(t *testing.T) {
				r, deep, waiting := scarce(t)
				tc.waits(t, r, waiting)
				// A segment short of the margin, as a viewer with one segment ahead would find it.
				r.moveTo(t, deep, 0, helperMargin)
				held := r.helperAt(t, deep.spec, "running", "c", 12, 12, 0)
				waiting.asks(t)
				if got := r.state(t, held); got != "cancelled" {
					t.Errorf("the helper of the viewer with %d segments ahead is %s, want cancelled for the viewer with none", helperMargin, got)
				}
				r.wantHelperOf(t, waiting, deep)
			})
			t.Run("its queued helper is claimed before one of a viewer with film ahead", func(t *testing.T) {
				r, deep, waiting := scarce(t)
				tc.waits(t, r, waiting)
				r.helperAt(t, deep.spec, "queued", "", 12, 12, 4*time.Second)
				wanted := r.helperAt(t, waiting.spec, "queued", "", 12, 12, time.Second)
				if id, ok := r.claimBy(t, "c", costFree); !ok || id != wanted {
					t.Fatalf("claimed %d, %v; want the helper %d of the viewer with none ahead", id, ok, wanted)
				}
			})
			t.Run("a viewer with film ahead takes none of its running helpers", func(t *testing.T) {
				r, deep, waiting := scarce(t)
				tc.waits(t, r, waiting)
				held := r.helperAt(t, waiting.spec, "running", "c", 12, 12, 0)
				deep.asks(t)
				if got := r.state(t, held); got != "running" {
					t.Errorf("the helper of the viewer with none ahead is %s, want it left", got)
				}
				if n := r.helpersOfPlay(t, deep); n != 0 {
					t.Errorf("the viewer with film ahead has %d helpers where the room is held", n)
				}
			})
		})
	}
}

// A helper stopped for another viewer leaves its worker out of the spec's record of slow machines, as one stopped
// for a new viewer does: the film was not slow there, the room was taken.
func TestTheWorkerOfAHelperStoppedForANeedierViewerIsNotNamedSlow(t *testing.T) {
	r, deep, shallow := scarce(t)
	// A helper of the spec made a chunk on c and ended, so that c is a worker that ran the film.
	r.helperAt(t, deep.spec, "done", "c", 8, 12, 0)
	r.exec(t, "UPDATE transcode_jobs SET ended_at = now() WHERE spec_hash = $1 AND helper AND state = 'done'", deep.spec.Hash())
	held := r.helperAt(t, deep.spec, "running", "c", 12, 12, 0)
	shallow.asks(t)
	if got := r.state(t, held); got != "cancelled" {
		t.Fatalf("the helper is %s, want cancelled for the shallower viewer", got)
	}
	cause, workers, err := r.jobs(t).MakeSlow(context.Background(), deep.spec.Hash(), "")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(workers, "c") {
		t.Errorf("worker c is named slow (%s: %v), though its helper stopped for another viewer", cause, workers)
	}
	if !slices.Contains(workers, "a") {
		t.Errorf("worker a, which runs the viewer's own job, is not named (%s: %v)", cause, workers)
	}
}

// Two viewers' workers decide at the same moment with room for one helper: the one that goes second finds the first's
// helper queued and stops it, or finds the room held, so whichever goes first, the viewer with the least film ahead
// has the helper in each of 10 rounds. The interleaving is forced: the test holds the helpers lock, so both
// decisions wait for it and go one after the other.
func TestTwoDecisionsAtOnceLeaveTheHelperToTheViewerWithTheLeastFilmAhead(t *testing.T) {
	r, deep, shallow := scarce(t)
	ctx := context.Background()
	for round := range 10 {
		r.exec(t, "DELETE FROM transcode_jobs WHERE helper")
		holder, err := r.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := holder.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended('helpers', 0))"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, p := range []play{deep, shallow} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := p.ask(); err != nil {
					t.Error(err)
				}
			}()
		}
		waitFor(t, "round "+strconv.Itoa(round)+": both decisions to wait for the helpers lock", 30*time.Second, func() bool { return r.lockWaiters(t) >= 2 })
		if _, err := holder.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended('helpers', 0))"); err != nil {
			t.Fatal(err)
		}
		holder.Release()
		wg.Wait()
		if n, all := r.helpersOfPlay(t, shallow), r.helperRowsAll(t); n != 1 || all != 1 {
			t.Fatalf("round %d: the shallower viewer has %d helpers of %d, want the one there is room for", round, n, all)
		}
	}
}

// A queued helper is claimed by the worker with room in the order of need: the viewer with the least film ahead
// first, not the one queued first. Today the oldest.
func TestAWorkerWithRoomForOneClaimsTheHelperOfTheViewerWithTheLeastFilmAheadFirst(t *testing.T) {
	r, deep, shallow := scarce(t)
	r.helperAt(t, deep.spec, "queued", "", 12, 12, 4*time.Second)
	wanted := r.helperAt(t, shallow.spec, "queued", "", 12, 12, time.Second)
	if id, ok := r.claimBy(t, "c", costFree); !ok || id != wanted {
		t.Fatalf("claimed %d, %v; want the shallower viewer's helper %d", id, ok, wanted)
	}
}

// A new viewer's job stops the helper of the viewer with the most film ahead first, and never one a viewer near the
// end of its made film depends on. Today the one that starts furthest into the film.
func TestANewViewerStopsTheHelperOfTheViewerWithTheMostFilmAheadFirst(t *testing.T) {
	// newViewer asks for a job of its own, of the kind, where the cluster is full but for helpers.
	newViewer := func(t *testing.T, r *rig, kind string) {
		t.Helper()
		newcomer := r.costSpec(t, kind)
		r.wantOffered(t, newcomer)
		if _, _, err := r.jobs(t).ensure(context.Background(), newcomer, newcomer.Hash(), psid(10), 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("on one worker", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "v", 2*costFree, playback.OutputVersion)
		r.addNode(t, "w", 2*costFree, playback.OutputVersion)
		deep, shallow := r.playing(t, "v", 0, 8), r.playing(t, "v", 0, 3)
		// The shallower viewer's helper starts further into the film.
		spared := r.helperAt(t, shallow.spec, "running", "w", 20, 20, 0)
		stopped := r.helperAt(t, deep.spec, "running", "w", 12, 12, 0)
		newViewer(t, r, "sdr1080")
		if got := r.state(t, stopped); got != "cancelled" {
			t.Errorf("the helper of the viewer with 8 segments ahead is %s, want cancelled", got)
		}
		if got := r.state(t, spared); got != "running" {
			t.Errorf("the helper of the viewer with 3 segments ahead is %s, want it running", got)
		}
	})
	t.Run("on two workers, one stop either way", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "v", 2*costFree, playback.OutputVersion)
		r.addNode(t, "w1", costFree, playback.OutputVersion)
		r.addNode(t, "w2", costFree, playback.OutputVersion)
		deep, shallow := r.playing(t, "v", 0, 8), r.playing(t, "v", 0, 3)
		spared := r.helperAt(t, shallow.spec, "running", "w1", 12, 12, 0)
		stopped := r.helperAt(t, deep.spec, "running", "w2", 12, 12, 0)
		newViewer(t, r, "sdr1080")
		if got := r.state(t, stopped); got != "cancelled" {
			t.Errorf("the helper of the viewer with 8 segments ahead is %s, want cancelled", got)
		}
		if got := r.state(t, spared); got != "running" {
			t.Errorf("the helper of the viewer with 3 segments ahead is %s, want it running", got)
		}
	})
	t.Run("a helper a viewer near the end of its made film depends on is not stopped, though that viewer has the most ahead of the two", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "v", 2*costFree, playback.OutputVersion)
		r.addNode(t, "w", 2*costFree, playback.OutputVersion)
		// 4 segments made ahead, and the helper starts where they end: it makes what the viewer plays next.
		near, far := r.playing(t, "v", 0, 4), r.playing(t, "v", 0, 2)
		depended := r.helperAt(t, near.spec, "running", "w", 4, 4, 0)
		stopped := r.helperAt(t, far.spec, "running", "w", 20, 20, 0)
		newViewer(t, r, "sdr1080")
		if got := r.state(t, depended); got != "running" {
			t.Errorf("the helper the viewer's next window depends on is %s, want it running", got)
		}
		if got := r.state(t, stopped); got != "cancelled" {
			t.Errorf("the other helper is %s, want cancelled", got)
		}
	})
	// A 4K play that no worker holds alone is shared by two, each with 0.65 of its cost free. Here every worker that could
	// take a share has a helper to give up first, so two helpers stop: those of the viewers with the most film ahead.
	t.Run("on a pair of workers that each give up a helper, the two of the viewers with the most film ahead", func(t *testing.T) {
		// The viewers' own jobs are on v. The film ahead of the helper on each of p0, p1 and p2 is as listed, in both orders
		// of workers, so that no order the workers are looked at in answers.
		for _, ahead := range [][]int{{5, 15, 20}, {20, 15, 5}} {
			t.Run(fmt.Sprint(ahead), func(t *testing.T) {
				r := newRig(t, nil)
				r.addNode(t, "v", 3*costFree, playback.OutputVersion)
				var helpers []int64
				for i, film := range ahead {
					worker := "p" + strconv.Itoa(i)
					r.addNode(t, worker, sharedCapacity, playback.OutputVersion)
					helpers = append(helpers, r.helperAt(t, r.playing(t, "v", 0, film).spec, "running", worker, 12, 12, 0))
				}
				newViewer(t, r, "hdr4k")
				for i, film := range ahead {
					want := "cancelled"
					if film == 5 {
						want = "running"
					}
					if got := r.state(t, helpers[i]); got != want {
						t.Errorf("the helper of the viewer with %d segments ahead is %s, want %s", film, got, want)
					}
				}
			})
		}
	})
	// Only worker a can host the play (the others ask for no helpers, so cannot host a shared play), and it has a share
	// free: the partner is one of the other two, each with a helper to give up, and the one with the most film ahead goes.
	t.Run("a worker with a share free and two that must each give up a helper, the one of the viewer with more film ahead", func(t *testing.T) {
		for _, ahead := range [][2]int{{15, 20}, {20, 15}} {
			t.Run(fmt.Sprint(ahead), func(t *testing.T) {
				r := newRig(t, nil)
				r.addNode(t, "v", 2*costFree, playback.OutputVersion)
				r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
				var helpers []int64
				for i, film := range ahead {
					worker := "q" + strconv.Itoa(i)
					r.addHelperlessNode(t, worker, sharedCapacity)
					helpers = append(helpers, r.helperAt(t, r.playing(t, "v", 0, film).spec, "running", worker, 12, 12, 0))
				}
				newViewer(t, r, "hdr4k")
				for i, film := range ahead {
					want := "running"
					if film == 20 {
						want = "cancelled"
					}
					if got := r.state(t, helpers[i]); got != want {
						t.Errorf("the helper of the viewer with %d segments ahead is %s, want %s", film, got, want)
					}
				}
			})
		}
	})
}

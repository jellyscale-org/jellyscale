//go:build integration

package playback_test

import (
	"net/http"
	"testing"
	"time"

	"jellyscale/internal/spec"
)

// joinClock is a Play decision's injected clock: each reading is one poll,
// joinPoll later than the one before, and the test decides how many there are.
func joinClock(polls int) chan time.Time {
	ticks := make(chan time.Time, polls)
	for poll := 1; poll <= polls; poll++ {
		ticks <- time.Time{}.Add(time.Duration(poll) * 250 * time.Millisecond)
	}
	return ticks
}

// A Play whose conversion has no placement waits for capacity known to be
// joining, then answers machines-busy with Retry-After rather than starting a
// playback a later report would end. With no join the truth is
// cannot-convert-now; when the worker publishes its capacity the same Play
// starts. The refused Play leaves nothing behind.
func TestAPlayAnswersRetryAfterWhileCapacityIsJoining(t *testing.T) {
	deploy := started(t, map[string][]byte{"Joining Tide (2004).mkv": surround(t, ".mkv", "maroon", 6)})
	request := map[string]any{"titleId": deploy.filmID("Joining Tide"), "device": mp4Browser()}
	deploy.worker.Terminate()
	deploy.waitForNoWorker()

	wantRefused(t, "no worker and no capacity joining", deploy.play(deploy.credential, request),
		http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")

	// A worker that has registered but has not published its capacity is a real
	// join in progress, and the only capacity of this output version in sight.
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)
	joining := deploy.play(deploy.credential, request)
	wantRefused(t, "capacity joining", joining, http.StatusServiceUnavailable, "machines-busy", "retry")
	if got := joining.header.Get("Retry-After"); got == "" {
		t.Errorf("a Play refused while capacity joins has no Retry-After")
	}
	if playbacks := deploy.count(`SELECT count(*) FROM playbacks`); playbacks != 0 {
		t.Errorf("%d playbacks were started by a refused Play, want none", playbacks)
	}
	if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Errorf("%d jobs were started for a refused Play, want none", jobs)
	}

	// The join resolves into usable capacity: Play is admitted, not doomed.
	deploy.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4 WHERE id = 'joining'`)
	deploy.playedConverted(request)
}

// A Play has one bounded wait for joining capacity for the whole decision: a
// dead worker row that makes AdmitAt look again, and several versions of the
// title, never start another. The clock is injected, so the polls left prove
// the bound without measuring the host's speed.
func TestAPlayRefusesRetryAfterWithinOneBoundedWaitForADeadWorkerRow(t *testing.T) {
	const polls = 8 // 2 s at 250 ms a poll
	clock := joinClock(2 * polls)
	deploy := started(t, map[string][]byte{
		"Bound Tide (2004) - 360p.mkv": clip(t, ".mkv", "maroon", 360),
		"Bound Tide (2004) - 180p.mkv": clip(t, ".mkv", "teal", 180),
	}, withOptions(rigOptions{joinWait: 2 * time.Second, joinTicks: clock}))
	request := map[string]any{"titleId": deploy.filmID("Bound Tide"), "device": mp4Browser()}
	deploy.worker.Terminate()
	deploy.waitForNoWorker()

	// A worker whose lock is gone makes AdmitAt's first look wait out its grace;
	// no later look may start that grace again. Only the pre-publish worker below
	// is a genuine join, so the wait answers machines-busy with Retry-After.
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, slots, cores, locked, output_version)
		VALUES (1099511627776, 1099511627776, 'dead', 'worker', '', 2, 2, true, $1)`, spec.OutputVersion)
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)

	got := deploy.play(deploy.credential, request)
	wantRefused(t, "a dead worker row and a genuine join, two versions asked", got,
		http.StatusServiceUnavailable, "machines-busy", "retry")
	if got.header.Get("Retry-After") == "" {
		t.Error("a Play refused while capacity joins has no Retry-After")
	}
	if playbacks := deploy.count(`SELECT count(*) FROM playbacks`); playbacks != 0 {
		t.Errorf("%d playbacks were started by a refused Play, want none", playbacks)
	}
	if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`); jobs != 0 {
		t.Errorf("%d jobs were started for a refused Play, want none", jobs)
	}
	if left := len(clock); left != polls {
		t.Errorf("%d polls left of %d, want %d: one wait for the whole Play decision", left, 2*polls, polls)
	}
}

// A budget no current worker has is temporary while real capacity joins: Play
// answers machines-busy with Retry-After, not cannot-convert-now, and the
// operator's line names the join rather than a permanent lack of memory.
func TestAPlayAnswersRetryAfterWhenABudgetShortRefusalJoins(t *testing.T) {
	deploy := started(t, map[string][]byte{"Budget Tide (2004).mkv": surround(t, ".mkv", "maroon", 6)})
	request := map[string]any{"titleId": deploy.filmID("Budget Tide"), "device": mp4Browser()}
	deploy.worker.Terminate()
	deploy.waitForNoWorker()
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, slots, cores, output_version)
		VALUES (1, 1099511627776, 'too-small', 'worker', '', 4, 4, $1)`, spec.OutputVersion)
	wantRefused(t, "no worker's memory holds it, none joining", deploy.play(deploy.credential, request),
		http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")

	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)
	got := deploy.play(deploy.credential, request)
	wantRefused(t, "no worker's memory holds it while a worker joins", got,
		http.StatusServiceUnavailable, "machines-busy", "retry")
	if got.header.Get("Retry-After") == "" {
		t.Error("a Play refused while capacity joins has no Retry-After")
	}
	deploy.wantLogged("a Play was refused", map[string]any{"reason": "machines-busy", "cause": "the conversion's capacity is still joining"})
}

// A report that would end a fallen-behind playback holds its end while real
// capacity joins, and is spared for one report when that join resolves. The
// guard is wired into fallBehind, not only joiningEnd: taking its call out ends
// the playback on this very report.
func TestAFallingBehindReportWaitsForJoiningCapacity(t *testing.T) {
	clock := make(chan time.Time)
	deploy := started(t, map[string][]byte{
		"Joining End (2004).mp4": sdr360(t, "plum", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4, joinTicks: clock}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Joining End"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 15_000)

	// A worker that registered but has not published its capacity is a real
	// join: the end guard must read it through the plan's output version.
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case clock <- time.Time{}.Add(250 * time.Millisecond):
		case <-stop:
			return
		}
		deploy.sql(`UPDATE transcode_nodes SET cores = 4, slots = 4 WHERE id = 'joining'`)
		select {
		case clock <- time.Time{}.Add(500 * time.Millisecond):
		case <-stop:
		}
	}()
	got := deploy.report(deploy.credential, playing.ID, position)
	close(stop)
	<-done
	if got.status != http.StatusNoContent {
		t.Fatalf("report while the join resolved: %d %s, want the playback spared for one report", got.status, got.body)
	}

	// With no join in progress, the next spanned report ends on its own sample.
	deploy.sql(`UPDATE playbacks SET made_at = made_at - interval '10 seconds' WHERE id = $1::uuid`, playing.ID)
	wantRefused(t, "report after the join resolved", deploy.report(deploy.credential, playing.ID, position+1000),
		http.StatusGone, "conversion-stopped", "play-again")
}

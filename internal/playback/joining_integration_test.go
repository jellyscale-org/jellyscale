//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/finding"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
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
// dead worker row that makes Reserve look again, and several versions of the
// title, or the sizes a size limit tries, never start another. The clock is
// injected, so the polls left prove the bound without measuring the host's
// speed.
func TestAPlayRefusesRetryAfterWithinOneBoundedWaitForADeadWorkerRow(t *testing.T) {
	for name, asked := range map[string]struct {
		height int            // of the larger version
		limit  map[string]any // maxPicture, when sent
	}{
		"as asked": {height: 360},
		// A 1080p film in this box has several sizes to try.
		"under a size limit": {height: 1080, limit: map[string]any{"width": 1280, "height": 720}},
	} {
		t.Run(name, func(t *testing.T) {
			const polls = 8 // 2 s at 250 ms a poll
			clock := joinClock(2 * polls)
			deploy := started(t, map[string][]byte{
				"Bound Tide (2004)/Bound Tide (2004) - " + strconv.Itoa(asked.height) + "p.mkv": clip(t, ".mkv", "maroon", asked.height),
				"Bound Tide (2004)/Bound Tide (2004) - 180p.mkv":                                clip(t, ".mkv", "teal", 180),
			}, withOptions(rigOptions{joinWait: 2 * time.Second, joinTicks: clock}))
			request := map[string]any{"titleId": deploy.filmID("Bound Tide"), "device": mp4Browser()}
			if asked.limit != nil {
				request["maxPicture"] = asked.limit
			}
			deploy.worker.Terminate()
			deploy.waitForNoWorker()

			// A worker whose lock is gone makes Reserve's first look wait out its grace;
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
		})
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
// spared report keeps the span it was judged on, so the next spanned report
// ends the playback unless the new capacity saved the film.
func TestAFallingBehindReportWaitsForJoiningCapacity(t *testing.T) {
	clock := make(chan time.Time)
	deploy := started(t, map[string][]byte{
		"Joining End (2004).mp4": sdr360(t, "plum", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4, joinTicks: clock}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Joining End"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 2_000) // Under a piece ahead: the film is spent.
	// The report that finds the film spent leaves the playback live; the one a
	// piece's time on is the one that would end it.
	deploy.stillLive(playing.ID, position)
	deploy.ageSpan(playing.ID)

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
	deploy.ageSpan(playing.ID)
	wantRefused(t, "report after the join resolved", deploy.report(deploy.credential, playing.ID, position+1000),
		http.StatusGone, "conversion-stopped", "play-again")
}

// A whole prepared rendition bypasses Making entirely: a worker row with
// figures still coming neither makes it wait nor starts a viewer job.
func TestAPreparedPlayIgnoresAJoiningWorker(t *testing.T) {
	clock := joinClock(2)
	deploy := started(t, map[string][]byte{
		"Prepared Join (2004).mp4": uhd(t, "teal", 9, false),
	}, withOptions(rigOptions{workerCores: 2, sweepEvery: 500 * time.Millisecond, joinTicks: clock}), preparing)
	deploy.waitForPrepared(2)
	deploy.worker.Terminate()
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)
	deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Prepared Join"), "device": separate(mp4Browser())})
	if jobs := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare"); jobs != 0 {
		t.Errorf("%d viewer jobs for a prepared Play, want none", jobs)
	}
	if left := len(clock); left != 2 {
		t.Errorf("%d join ticks left of two: the prepared Play consumed %d", left, 2-left)
	}
}

// A fall-behind report whose joining wait runs out on a cancelled context
// returns the error rather than ending on a poisoned transaction: leaving the
// first transaction never by itself ends the playback.
func TestAFallingBehindJoiningWaitEndsOnAnExpiredContext(t *testing.T) {
	clock := make(chan time.Time)
	deploy := started(t, map[string][]byte{
		"Joining End (2004).mp4": sdr360(t, "plum", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4, joinTicks: clock}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Joining End"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 2_000)
	deploy.stillLive(playing.ID, position) // Finds the film spent; the next report is the one that would end the playback.
	deploy.ageSpan(playing.ID)
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)

	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	var deviceID string
	if err := conn.QueryRow(context.Background(), `SELECT device_id::text FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		clock <- time.Time{}.Add(250 * time.Millisecond)
		cancel()
	}()
	if _, err := deploy.apiService.Report(ctx, deviceID, playing.ID, position, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("report on an expired context: %v, want context.Canceled", err)
	}
	if live := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, playing.ID); live != 1 {
		t.Errorf("%d live playbacks after the expired wait, want 1", live)
	}
}

// With two convertible versions, an expired context during the first one's
// joining wait keeps the truthful machines-busy answer instead of trying the
// second version on a dead context and answering unavailable.
func TestMultiVersionPlayKeepsMachinesBusyWhenItsContextExpiresDuringTheWait(t *testing.T) {
	clock := make(chan time.Time)
	deploy := started(t, map[string][]byte{
		"Bound Tide (2004)/Bound Tide (2004) - 360p.mkv": clip(t, ".mkv", "maroon", 360),
		"Bound Tide (2004)/Bound Tide (2004) - 180p.mkv": clip(t, ".mkv", "teal", 180),
	}, withOptions(rigOptions{joinWait: 2 * time.Second, joinTicks: clock}))
	deploy.worker.Terminate()
	deploy.waitForNoWorker()
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)

	titleID := deploy.filmID("Bound Tide")
	viewer := finding.Viewer{DeviceID: whoOf(t, deploy, deploy.credential).DeviceID}
	details, err := finding.Title(context.Background(), deploy.apiService.Pool, viewer, titleID)
	if err != nil {
		t.Fatal(err)
	}
	if details.Film == nil || len(details.Film.Versions) != 2 {
		t.Fatalf("the title has no two versions: %+v", details.Film)
	}
	raw, err := json.Marshal(mp4Browser())
	if err != nil {
		t.Fatal(err)
	}
	var device playbacks.Device
	if err := json.Unmarshal(raw, &device); err != nil {
		t.Fatal(err)
	}
	startMs := int64(0)
	request := playbacks.Request{TitleID: titleID, Versions: details.Film.Versions, Device: device, StartMs: &startMs}
	who := playbacks.Who{DeviceID: uuid.NewString(), ProfileID: uuid.NewString()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		clock <- time.Time{}.Add(250 * time.Millisecond)
		cancel()
	}()
	if _, err := deploy.apiService.Start(ctx, who, request); err != playbacks.MachinesBusy {
		t.Fatalf("Play with an expired context during the wait: %v, want %s", err, playbacks.MachinesBusy)
	}
}

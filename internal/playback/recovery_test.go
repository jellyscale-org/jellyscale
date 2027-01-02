package playback

import (
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/metrics"
)

// clockAt is the clock in seconds of a playback that began at a fixed instant.
func clockAt(seconds float64) time.Time {
	return time.Unix(1_000, 0).Add(time.Duration(math.Round(seconds*1000)) * time.Millisecond)
}

const (
	testBudget = 20 * time.Second
	testHold   = 7 * time.Second
)

// refused charges an ask refused at the clock, which waited so long and is held
// the rest of its hold.
func refused(row incident, clock float64, waited time.Duration) (incident, bool, bool) {
	return row.refuse(clockAt(clock), waited, testHold-waited, testBudget)
}

// A refusal charges the wait the viewer is given, the whole hold its ask is
// answered after, however soon the refusal came. The next, while the viewer keeps
// asking, charges the time since that wait ended, the retry included. The ask whose
// wait the budget cannot pay is not given it: it ends the playback, charged what
// the viewer has waited so far.
func TestRefusalsSpendTheBudgetByTheWaitTheViewerIsGiven(t *testing.T) {
	var row incident
	for _, each := range []struct {
		name         string
		clock        float64
		used         time.Duration
		began, spent bool
	}{
		{"a refusal at once charges its whole hold", 0.005, 7 * time.Second, true, false},
		{"the next charges the retry and its hold", 8.005, 15 * time.Second, false, false},
		{"the one whose hold the budget cannot pay is charged what was waited", 16.005, 16*time.Second + 5*time.Millisecond, false, true},
	} {
		var began, spent bool
		row, began, spent = refused(row, each.clock, 5*time.Millisecond)
		if row.used != each.used || began != each.began || spent != each.spent {
			t.Errorf("%s: used %v began %v spent %v, want %v %v %v", each.name, row.used, began, spent, each.used, each.began, each.spent)
		}
	}
}

// Refusals a report interval or more apart are each an incident that begins, and
// each charges its whole hold, so stalls spread over a playback add up to what the
// viewer waited and not to the few milliseconds the server took to refuse them.
func TestRefusalsFarApartEachChargeTheirWholeHold(t *testing.T) {
	var row incident
	for _, each := range []struct {
		clock float64
		used  time.Duration
		spent bool
	}{
		{0, 7 * time.Second, false},
		{25, 14 * time.Second, false},
		{50, 14 * time.Second, true}, // A third hold of 7 s is more than the budget has left; the ask waited none of it.
	} {
		var began, spent bool
		row, began, spent = refused(row, each.clock, 0)
		if row.used != each.used || !began || spent != each.spent {
			t.Errorf("a refusal at %vs: used %v began %v spent %v, want %v true %v", each.clock, row.used, began, spent, each.used, each.spent)
		}
	}
}

// An ask refused after its hold ran out is held no longer, and charges the hold it
// waited.
func TestARefusalAfterItsHoldRanOutChargesTheHold(t *testing.T) {
	row, _, spent := refused(incident{}, 9, testHold)
	if row.used != testHold || spent {
		t.Errorf("used %v spent %v, want %v false", row.used, spent, testHold)
	}
}

// The picture and the sound of a playback are asked for side by side: a second
// refusal an instant after the first is the same wait, charged for the little of
// it that is later.
func TestRefusalsAtTheSameTimeAreChargedOnce(t *testing.T) {
	row, _, _ := refused(incident{}, 0, 0)
	row, began, spent := refused(row, 0.2, 0)
	if row.used != 7200*time.Millisecond || began || spent {
		t.Errorf("used %v began %v spent %v, want 7.2s false false", row.used, began, spent)
	}
	if want := clockAt(7.2); !row.at.Equal(want) {
		t.Errorf("the wait ends at %v, want %v", row.at, want)
	}
}

// An ask refused while an earlier wait still holds the viewer longer cannot end it sooner.
func TestARefusalNeverShortensTheWaitBefore(t *testing.T) {
	row, _, _ := refused(incident{}, 0, 0)
	row, _, _ = row.refuse(clockAt(1), 6*time.Second, time.Second, testBudget)
	if want := clockAt(7); !row.at.Equal(want) || row.used != testHold {
		t.Errorf("the wait ends at %v after %v charged, want %v after %v", row.at, row.used, want, testHold)
	}
}

// An incident is open while the viewer's wait lasts and a report interval after
// it, for the player's next ask to come.
func TestAnIncidentIsOpenForAReportIntervalAfterItsLastWait(t *testing.T) {
	row, _, _ := refused(incident{}, 0, 0)
	for _, each := range []struct {
		name  string
		clock float64
		open  bool
	}{
		{"just refused", 0, true},
		{"as the wait ends", 7, true},
		{"at the report interval after it", 7 + ReportEvery.Seconds(), true},
		{"past it", 7 + ReportEvery.Seconds() + 0.001, false},
	} {
		if got := row.open(clockAt(each.clock)); got != each.open {
			t.Errorf("%s: open %v, want %v", each.name, got, each.open)
		}
	}
	if (incident{}).open(clockAt(6)) {
		t.Error("a playback never refused has an incident open")
	}
}

// Only a report that played on at real time counts toward a healthy stretch: a
// pause, a rebuffer, a seek either way, a silence, a position that stood still or
// a clock that ran backwards earn nothing, and neither does a player at another
// speed than 1x, which moves the position by more or less than the clock's time.
func TestAReportIntervalIsHealthyOnlyWhenTheViewerPlayedOnAtRealTime(t *testing.T) {
	for _, each := range []struct {
		name     string
		interval reportInterval
		healthy  bool
	}{
		{"plays at real time", reportInterval{elapsed: 10 * time.Second, advance: 10 * time.Second}, true},
		{"a report a little late", reportInterval{elapsed: 11 * time.Second, advance: 10 * time.Second}, true},
		{"a position a little ahead", reportInterval{elapsed: 10 * time.Second, advance: 12 * time.Second}, true},
		{"a position well ahead", reportInterval{elapsed: 10 * time.Second, advance: 13 * time.Second}, false},
		{"a short interval at real time", reportInterval{elapsed: 3 * time.Second, advance: 3 * time.Second}, true},
		{"a very short interval at real time", reportInterval{elapsed: time.Second, advance: time.Second}, true},
		{"paused", reportInterval{elapsed: 10 * time.Second, paused: true}, false},
		{"resumed from a pause with the position moving", reportInterval{elapsed: 10 * time.Second, advance: 10 * time.Second, paused: true}, false},
		{"stalled while not paused", reportInterval{elapsed: 10 * time.Second, advance: 2 * time.Second}, false},
		{"a position that stood still in short intervals", reportInterval{elapsed: 3 * time.Second}, false},
		{"a position that stood still in very short intervals", reportInterval{elapsed: time.Second}, false},
		{"rebuffering four seconds in ten, or 0.6x", reportInterval{elapsed: 10 * time.Second, advance: 6 * time.Second}, false},
		{"half speed", reportInterval{elapsed: 10 * time.Second, advance: 5 * time.Second}, false},
		{"1.4x", reportInterval{elapsed: 10 * time.Second, advance: 14 * time.Second}, false},
		{"double speed", reportInterval{elapsed: 10 * time.Second, advance: 20 * time.Second}, false},
		{"a seek forward", reportInterval{elapsed: 10 * time.Second, advance: 40 * time.Second}, false},
		{"a seek back", reportInterval{elapsed: 10 * time.Second, advance: -30 * time.Second}, false},
		{"a report after a long silence", reportInterval{elapsed: 25 * time.Second, advance: 25 * time.Second}, false},
		{"no time between the reports", reportInterval{advance: 500 * time.Millisecond}, false},
		{"a clock that ran backwards", reportInterval{elapsed: -500 * time.Millisecond, advance: 400 * time.Millisecond}, false},
		{"a clock and a position that both ran backwards", reportInterval{elapsed: -time.Second, advance: -time.Second}, false},
	} {
		if got := each.interval.healthy(); got != each.healthy {
			t.Errorf("%s: healthy %v, want %v", each.name, got, each.healthy)
		}
	}
}

// A refusal ends the healthy stretch: film that is refused is not healthy.
func TestARefusalBreaksTheHealthyStretch(t *testing.T) {
	row := incident{healthy: clockAt(1), from: 5000}
	row, _, _ = refused(row, 6, 0)
	if !row.healthy.IsZero() || row.from != 0 {
		t.Errorf("a refusal left the stretch begun at %v from %d", row.healthy, row.from)
	}
}

// playedAtSpeed is the incident after a viewer who plays at speed times real time, the
// film position following the clock from zero, reports every ten seconds at each
// of the clocks, in seconds, and the clocks at which a report forgave it.
func playedAtSpeed(row incident, speed float64, clocks ...float64) (incident, []float64) {
	var resets []float64
	for _, clock := range clocks {
		var reset bool
		row, reset = row.reported(clockAt(clock), int64(math.Round(clock*speed*1000)), reportInterval{
			elapsed: 10 * time.Second,
			advance: time.Duration(math.Round(10*speed*1000)) * time.Millisecond,
		})
		if reset {
			resets = append(resets, clock)
		}
	}
	return row, resets
}

// every is the clocks from first to last, in seconds, every step.
func every(first, last, step float64) []float64 {
	var clocks []float64
	for clock := first; clock <= last; clock += step {
		clocks = append(clocks, clock)
	}
	return clocks
}

// The recovery window of healthy playback forgives what the incidents cost:
// the first healthy report begins the stretch, and the report a window after it
// ends it.
func TestAHealthyRecoveryWindowForgivesTheIncident(t *testing.T) {
	spent := incident{used: 14 * time.Second, at: clockAt(14)}
	row, resets := playedAtSpeed(spent, 1, 20, 30, 40, 50)
	if len(resets) != 0 || row.used != 14*time.Second {
		t.Fatalf("a window not yet over: resets at %v, used %v", resets, row.used)
	}
	row, resets = playedAtSpeed(row, 1, 60)
	if len(resets) != 1 || row != (incident{}) {
		t.Errorf("resets at %v, left %+v, want the incident forgotten at 60", resets, row)
	}
}

// A pause is no part of the window, however long: it ends the stretch, and a
// stretch begun after it is counted from its own start.
func TestAPauseEarnsNoRecoveryCredit(t *testing.T) {
	spent := incident{used: 14 * time.Second, at: clockAt(14)}
	row, _ := playedAtSpeed(spent, 1, 20, 30, 40)
	for _, clock := range every(50, 650, 10) {
		var reset bool
		row, reset = row.reported(clockAt(clock), 40_000, reportInterval{elapsed: 10 * time.Second, paused: true})
		if reset {
			t.Fatalf("a paused viewer was forgiven at %v", clock)
		}
	}
	if row.used != 14*time.Second || !row.healthy.IsZero() || row.from != 0 {
		t.Fatalf("a pause left %+v, want the budget as it was and no stretch", row)
	}
	row, resets := playedAtSpeed(row, 1, 660, 670, 680, 690)
	if len(resets) != 0 {
		t.Fatalf("a stretch of 30 s after the pause was forgiven at %v", resets)
	}
	_, resets = playedAtSpeed(row, 1, 700)
	if len(resets) != 1 {
		t.Errorf("a full window after the pause did not forgive: resets at %v", resets)
	}
}

// A seek is no part of the window either, so jumping about never rewinds it.
func TestASeekRestartsTheRecoveryWindow(t *testing.T) {
	spent := incident{used: 14 * time.Second, at: clockAt(14)}
	row, _ := playedAtSpeed(spent, 1, 20, 30, 40)
	row, reset := row.reported(clockAt(50), 130_000, reportInterval{elapsed: 10 * time.Second, advance: 90 * time.Second})
	if reset || !row.healthy.IsZero() {
		t.Fatalf("a seek left reset %v and stretch %v", reset, row.healthy)
	}
	row, resets := playedAtSpeed(row, 1, 60, 70, 80, 90)
	if len(resets) != 0 {
		t.Errorf("30 s after the seek was forgiven at %v", resets)
	}
}

// A player that is not at real time is never forgiven, however long it plays: one
// that moves the position by far more or less than the clock's time in each interval
// is not healthy in any, and one a little fast, within a quarter of it, is healthy in
// each and drifts from the clock over the stretch, which begins again where the
// drift is found. Real time is forgiven.
func TestAPlayerAtAnotherSpeedThanRealTimeIsNeverForgiven(t *testing.T) {
	spent := incident{used: 14 * time.Second, at: clockAt(14)}
	for _, each := range []struct {
		speed  float64
		resets int
	}{{0.5, 0}, {0.6, 0}, {0.75, 0}, {1.2, 0}, {1.25, 0}, {1.4, 0}, {2, 0}, {1, 1}} {
		row, resets := playedAtSpeed(spent, each.speed, every(20, 320, 10)...)
		if len(resets) > 0 && each.resets == 0 {
			t.Errorf("a player at %vx was forgiven at %v", each.speed, resets)
		}
		if len(resets) == 0 && each.resets > 0 {
			t.Errorf("a player at %vx was never forgiven, and is left %+v", each.speed, row)
		}
	}
}

// A position that stands still is no playing, however often the player reports it.
func TestAFrozenPositionEarnsNoRecoveryCredit(t *testing.T) {
	row := incident{used: 14 * time.Second, at: clockAt(14)}
	for _, step := range []float64{1, 3} {
		for _, clock := range every(20, 620, step) {
			var reset bool
			row, reset = row.reported(clockAt(clock), 20_000, reportInterval{elapsed: time.Duration(step) * time.Second})
			if reset {
				t.Fatalf("a position frozen for %v s, reported every %v s, was forgiven at %v", clock-20, step, clock)
			}
		}
	}
}

// A report timed with the one it follows or before it, as a held ask's note can
// leave it, is no time played, however little the position moved: it ends the stretch.
func TestAClockThatRanBackwardsEarnsNoRecoveryCredit(t *testing.T) {
	for _, interval := range []reportInterval{
		{elapsed: 0, advance: 500 * time.Millisecond},
		{elapsed: -500 * time.Millisecond, advance: 400 * time.Millisecond},
	} {
		spent := incident{used: 14 * time.Second, at: clockAt(14)}
		row, _ := playedAtSpeed(spent, 1, 20, 30, 40)
		row, reset := row.reported(clockAt(50), 40_500, interval)
		if reset || !row.healthy.IsZero() || row.from != 0 {
			t.Errorf("a report %v after the one before left reset %v and stretch %v from %d", interval.elapsed, reset, row.healthy, row.from)
		}
	}
}

// A stretch that drifted begins again where the drift was found, and is forgiven a
// window after that: the time before earns nothing toward it.
func TestAStretchThatDriftedFromRealTimeBeginsAgainWhereItWasFound(t *testing.T) {
	row := incident{used: 14 * time.Second, at: clockAt(14)}
	var resets []float64
	// A quarter fast through 40, then at real time. Every interval is healthy, and
	// the stretch begun at 20 is 5 s ahead of its clock by 40, more than a piece: it
	// begins again there, and is forgiven at 80, where it would have been at 60.
	type report struct{ clock, position float64 }
	previous := report{10, 12_500}
	for _, each := range []report{{20, 25_000}, {30, 37_500}, {40, 50_000}, {50, 60_000}, {60, 70_000}, {70, 80_000}, {80, 90_000}} {
		var reset bool
		row, reset = row.reported(clockAt(each.clock), int64(each.position), reportInterval{
			elapsed: time.Duration(each.clock-previous.clock) * time.Second,
			advance: time.Duration(each.position-previous.position) * time.Millisecond,
		})
		previous = each
		if reset {
			resets = append(resets, each.clock)
		}
	}
	if len(resets) != 1 || resets[0] != 80 {
		t.Errorf("forgiven at %v, want once, at 80", resets)
	}
}

// A playback that never had a refusal has nothing to forgive, so a healthy
// stretch is never reported as a reset.
func TestAHealthyStretchOnACleanPlaybackResetsNothing(t *testing.T) {
	row, resets := playedAtSpeed(incident{}, 1, 10, 20, 30, 40, 50, 60, 70)
	if len(resets) != 0 || row != (incident{}) {
		t.Errorf("resets at %v, left %+v", resets, row)
	}
}

// An incident is kept on its row with the position its stretch began at, and only with
// a stretch: a position kept without one would be read as the next stretch's.
func TestAnIncidentIsKeptOnItsRowWithItsStretchAndOnlyWithIt(t *testing.T) {
	row := incident{used: 7 * time.Second, at: clockAt(7), healthy: clockAt(20), from: 61_000}
	if got := row.columns().incident(); got != row {
		t.Errorf("an incident with a stretch read back as %+v, want %+v", got, row)
	}
	row.healthy = time.Time{}
	want := incident{used: 7 * time.Second, at: clockAt(7)}
	if got := row.columns().incident(); got != want {
		t.Errorf("an incident with no stretch read back as %+v, want %+v", got, want)
	}
}

// spentSeconds is what the histogram has observed under the event, in count and seconds.
func spentSeconds(t *testing.T, event recoveryEvent) (count uint64, seconds float64) {
	t.Helper()
	var m dto.Metric
	if err := recoverySpent.WithLabelValues(string(event)).(prometheus.Metric).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

// What becomes of an incident is counted under its event and the closed cause
// vocabulary, the budget it had spent is measured when it ends, and each event is
// one line naming the playback, the cause and the budget: for the operator, and
// for no one else, so no title, viewer or playback is ever a label.
func TestRecoveryEventsAreCountedLoggedAndTheBudgetSpentMeasured(t *testing.T) {
	const playbackID = "10000000-0000-4000-8000-000000000002"
	service := &Service{}
	startedBefore := counterValue(t, recoveries.WithLabelValues("web", "started", noWorkerTook.code))
	exhaustedBefore := counterValue(t, recoveries.WithLabelValues("web", "exhausted", storeKeptFailing.code))
	resetBefore := counterValue(t, recoveries.WithLabelValues("web", "reset", "none"))
	otherBefore := counterValue(t, recoveries.WithLabelValues("web", "started", "other"))
	exhaustedCount, exhaustedSum := spentSeconds(t, recoveryExhausted)
	resetCount, resetSum := spentSeconds(t, recoveryReset)
	startedCount, _ := spentSeconds(t, recoveryStarted)

	lines := logged(t, func() {
		service.recordRecovery(recoveryStarted, playbackID, "device", "web", noWorkerTook, 6*time.Second)
		service.recordRecovery(recoveryExhausted, playbackID, "device", "web", storeKeptFailing, 21*time.Second)
		service.recordRecovery(recoveryReset, playbackID, "device", "web", cause{}, 12*time.Second)
		service.recordRecovery(recoveryStarted, playbackID, "device", "web", cause{code: "dynamic-value-7f3a9c2b"}, 0)
	})

	for _, each := range []struct {
		event, cause string
		before       float64
	}{
		{"started", noWorkerTook.code, startedBefore},
		{"exhausted", storeKeptFailing.code, exhaustedBefore},
		{"reset", "none", resetBefore},
		{"started", "other", otherBefore},
	} {
		if got := counterValue(t, recoveries.WithLabelValues("web", each.event, each.cause)) - each.before; got != 1 {
			t.Errorf("%s under %s added %v, want 1", each.event, each.cause, got)
		}
	}
	if count, sum := spentSeconds(t, recoveryExhausted); count-exhaustedCount != 1 || sum-exhaustedSum != 21 {
		t.Errorf("an exhausted incident observed %d in %vs, want 1 in 21s", count-exhaustedCount, sum-exhaustedSum)
	}
	if count, sum := spentSeconds(t, recoveryReset); count-resetCount != 1 || sum-resetSum != 12 {
		t.Errorf("a forgiven incident observed %d in %vs, want 1 in 12s", count-resetCount, sum-resetSum)
	}
	if count, _ := spentSeconds(t, recoveryStarted); count != startedCount {
		t.Errorf("a started incident observed its budget, which only an end knows")
	}

	if len(lines) != 4 {
		t.Fatalf("%d lines logged, want one per event: %v", len(lines), lines)
	}
	for at, want := range []struct {
		event, cause string
		used         float64
	}{{"started", noWorkerTook.why, 6}, {"exhausted", storeKeptFailing.why, 21}, {"reset", "", 12}} {
		line := lines[at]
		if line["event"] != want.event || line["playback"] != playbackID || line["used_s"] != want.used || line["budget_s"] != RecoveryBudget.Seconds() {
			t.Errorf("line %d is %v, want %s of %s that spent %vs of %vs", at, line, want.event, playbackID, want.used, RecoveryBudget.Seconds())
		}
		if got, _ := line["cause"].(string); got != want.cause {
			t.Errorf("line %d names cause %q, want %q", at, got, want.cause)
		}
	}

	recorder := httptest.NewRecorder()
	metrics.Handler(Collectors(nil, Silence)...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	for _, name := range []string{"jellyscale_playback_recoveries_total", "jellyscale_playback_recovery_spent_seconds"} {
		if !strings.Contains(body, name) {
			t.Errorf("/metrics does not serve %s", name)
		}
	}
	for _, forbidden := range []string{playbackID, "dynamic-value-7f3a9c2b"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("/metrics carries %q", forbidden)
		}
	}
}

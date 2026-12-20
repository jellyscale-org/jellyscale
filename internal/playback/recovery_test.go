package playback

import (
	"testing"
	"time"
)

// clockAt is the clock in seconds of a playback that began at a fixed instant.
func clockAt(seconds float64) time.Time {
	return time.Unix(1_000, 0).Add(time.Duration(seconds * float64(time.Second)))
}

const (
	testBudget = 20 * time.Second
	testGap    = 17 * time.Second
)

// A refusal charges what the viewer waited for it, then the time since the
// refusal before while the viewer kept asking, and the one that finds the
// budget used is the one that ends the playback.
func TestRefusalsSpendTheBudgetByTheTimeTheViewerWaited(t *testing.T) {
	var row incident
	for _, each := range []struct {
		name         string
		clock        float64
		waited       time.Duration
		used         time.Duration
		began, spent bool
	}{
		{"the first refusal charges the wait that ended in it", 6, 6 * time.Second, 6 * time.Second, true, false},
		{"the next charges the time since the one before, retry included", 14, 6 * time.Second, 14 * time.Second, false, false},
		{"the one that finds the budget used is spent", 22, 6 * time.Second, 22 * time.Second, false, true},
	} {
		var began, spent bool
		row, began, spent = row.refuse(clockAt(each.clock), each.waited, testGap, testBudget)
		if row.used != each.used || began != each.began || spent != each.spent {
			t.Errorf("%s: used %v began %v spent %v, want %v %v %v", each.name, row.used, began, spent, each.used, each.began, each.spent)
		}
	}
}

// Time that passed with nobody asking, a pause or a stall long recovered, is
// no recovery: the next refusal begins an incident and charges its own wait.
func TestARefusalLongAfterTheLastChargesOnlyItsOwnWait(t *testing.T) {
	row, _, _ := incident{}.refuse(clockAt(6), 6*time.Second, testGap, testBudget)
	row, began, spent := row.refuse(clockAt(600), 6*time.Second, testGap, testBudget)
	if row.used != 12*time.Second || !began || spent {
		t.Errorf("used %v began %v spent %v, want 12s true false", row.used, began, spent)
	}
}

// The picture and the sound of a playback are asked for side by side: a second
// refusal an instant after the first is the same wait, charged once.
func TestRefusalsAtTheSameTimeAreChargedOnce(t *testing.T) {
	row, _, _ := incident{}.refuse(clockAt(6), 6*time.Second, testGap, testBudget)
	row, began, _ := row.refuse(clockAt(6.2), 6*time.Second, testGap, testBudget)
	if row.used != 6200*time.Millisecond || began {
		t.Errorf("used %v began %v, want 6.2s false", row.used, began)
	}
}

// An incident is open while the viewer's asks keep being refused within the gap.
func TestAnIncidentIsOpenForTheGapAfterItsLastRefusal(t *testing.T) {
	row, _, _ := incident{}.refuse(clockAt(6), 6*time.Second, testGap, testBudget)
	for _, each := range []struct {
		name  string
		clock float64
		open  bool
	}{
		{"just refused", 6, true},
		{"at the gap", 6 + testGap.Seconds(), true},
		{"past the gap", 6 + testGap.Seconds() + 0.001, false},
	} {
		if got := row.open(clockAt(each.clock), testGap); got != each.open {
			t.Errorf("%s: open %v, want %v", each.name, got, each.open)
		}
	}
	if (incident{}).open(clockAt(6), testGap) {
		t.Error("a playback never refused has an incident open")
	}
}

// Only a report that played on at real time counts toward a healthy stretch:
// a pause, a rebuffer, a seek either way and a silence earn nothing.
func TestAReportIntervalIsHealthyOnlyWhenTheViewerPlayedOnAtRealTime(t *testing.T) {
	for _, each := range []struct {
		name     string
		interval reportInterval
		healthy  bool
	}{
		{"plays at real time", reportInterval{elapsed: 10 * time.Second, advance: 10 * time.Second}, true},
		{"a report a little late", reportInterval{elapsed: 11 * time.Second, advance: 10 * time.Second}, true},
		{"a position a little ahead", reportInterval{elapsed: 10 * time.Second, advance: 13 * time.Second}, true},
		{"paused", reportInterval{elapsed: 10 * time.Second, paused: true}, false},
		{"resumed from a pause with the position moving", reportInterval{elapsed: 10 * time.Second, advance: 10 * time.Second, paused: true}, false},
		{"stalled while not paused", reportInterval{elapsed: 10 * time.Second, advance: 2 * time.Second}, false},
		{"a seek forward", reportInterval{elapsed: 10 * time.Second, advance: 40 * time.Second}, false},
		{"a seek back", reportInterval{elapsed: 10 * time.Second, advance: -30 * time.Second}, false},
		{"a report after a long silence", reportInterval{elapsed: 25 * time.Second, advance: 25 * time.Second}, false},
	} {
		if got := each.interval.healthy(); got != each.healthy {
			t.Errorf("%s: healthy %v, want %v", each.name, got, each.healthy)
		}
	}
}

// A refusal ends the healthy stretch: film that is refused is not healthy.
func TestARefusalBreaksTheHealthyStretch(t *testing.T) {
	row := incident{healthy: clockAt(1)}
	row, _, _ = row.refuse(clockAt(6), 6*time.Second, testGap, testBudget)
	if !row.healthy.IsZero() {
		t.Errorf("a refusal left the stretch begun at %v", row.healthy)
	}
}

func playedOn(row incident, clocks ...float64) (incident, []float64) {
	var resets []float64
	for _, clock := range clocks {
		var reset bool
		row, reset = row.reported(clockAt(clock), reportInterval{elapsed: 10 * time.Second, advance: 10 * time.Second})
		if reset {
			resets = append(resets, clock)
		}
	}
	return row, resets
}

// The recovery window of healthy playback forgives what the incidents cost:
// the first healthy report begins the stretch, and the report a window after it
// ends it.
func TestAHealthyRecoveryWindowForgivesTheIncident(t *testing.T) {
	spent := incident{used: 14 * time.Second, at: clockAt(14)}
	row, resets := playedOn(spent, 20, 30, 40, 50)
	if len(resets) != 0 || row.used != 14*time.Second {
		t.Fatalf("a window not yet over: resets at %v, used %v", resets, row.used)
	}
	row, resets = playedOn(row, 60)
	if len(resets) != 1 || row.used != 0 || !row.at.IsZero() || !row.healthy.IsZero() {
		t.Errorf("resets at %v, left %+v, want the incident forgotten at 60", resets, row)
	}
}

// A pause is no part of the window, however long: it ends the stretch, and a
// stretch begun after it is counted from its own start.
func TestAPauseEarnsNoRecoveryCredit(t *testing.T) {
	spent := incident{used: 14 * time.Second, at: clockAt(14)}
	row, _ := playedOn(spent, 20, 30, 40)
	for clock := 50.0; clock <= 650; clock += 10 {
		var reset bool
		row, reset = row.reported(clockAt(clock), reportInterval{elapsed: 10 * time.Second, paused: true})
		if reset {
			t.Fatalf("a paused viewer was forgiven at %v", clock)
		}
	}
	if row.used != 14*time.Second || !row.healthy.IsZero() {
		t.Fatalf("a pause left %+v, want the budget as it was and no stretch", row)
	}
	row, resets := playedOn(row, 660, 670, 680, 690)
	if len(resets) != 0 {
		t.Fatalf("a stretch of 30 s after the pause was forgiven at %v", resets)
	}
	_, resets = playedOn(row, 700)
	if len(resets) != 1 {
		t.Errorf("a full window after the pause did not forgive: resets at %v", resets)
	}
}

// A seek is no part of the window either, so jumping about never rewinds it.
func TestASeekRestartsTheRecoveryWindow(t *testing.T) {
	spent := incident{used: 14 * time.Second, at: clockAt(14)}
	row, _ := playedOn(spent, 20, 30, 40)
	row, reset := row.reported(clockAt(50), reportInterval{elapsed: 10 * time.Second, advance: 90 * time.Second})
	if reset || !row.healthy.IsZero() {
		t.Fatalf("a seek left reset %v and stretch %v", reset, row.healthy)
	}
	row, resets := playedOn(row, 60, 70, 80, 90)
	if len(resets) != 0 {
		t.Errorf("30 s after the seek was forgiven at %v", resets)
	}
}

// A playback that never had a refusal has nothing to forgive, so a healthy
// stretch is never reported as a reset.
func TestAHealthyStretchOnACleanPlaybackResetsNothing(t *testing.T) {
	row, resets := playedOn(incident{}, 10, 20, 30, 40, 50, 60, 70)
	if len(resets) != 0 || row.used != 0 {
		t.Errorf("resets at %v, left %+v", resets, row)
	}
}

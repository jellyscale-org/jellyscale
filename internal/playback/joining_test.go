package playback

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// joiningTicks is a deterministic clock for a bounded wait: each value is one
// poll and reads joinPoll later than the one before, and the test decides how
// many polls the wait may take.
func joiningTicks(polls int) chan time.Time {
	ticks := make(chan time.Time, polls)
	for poll := 0; poll < polls; poll++ {
		ticks <- time.Time{}.Add(time.Duration(poll+1) * joinPoll)
	}
	return ticks
}

// admissionScript is Making's answer at each look; the last answer repeats.
type admissionScript struct {
	answers []transcode.Admission
	calls   int
}

func (script *admissionScript) check() (transcode.Admission, error) {
	answer := script.answers[min(script.calls, len(script.answers)-1)]
	script.calls++
	return answer, nil
}

func joiningAdmission(reason string, joining bool) transcode.Admission {
	return transcode.Admission{Reason: reason, Joining: joining}
}

// A Play with no placement waits for capacity known to be joining, is admitted
// when that capacity arrives, and refuses truthfully when the wait runs out or
// no capacity is joining. The clock is a channel of polls, never a sleep.
func TestAPlayWaitsForJoiningCapacityAndAnswersByWhatItFinds(t *testing.T) {
	admitted := transcode.Admission{How: transcode.AdmittedOnOneWorker}
	for _, each := range []struct {
		name    string
		answers []transcode.Admission
		reason  string
		calls   int
	}{
		{"no capacity joining is refused at once", []transcode.Admission{joiningAdmission(spec.NoWorkerRunning, false)}, spec.NoWorkerRunning, 1},
		{"joining capacity is waited on, then refused when the wait runs out",
			[]transcode.Admission{joiningAdmission(spec.NoWorkerRunning, true)}, spec.NoWorkerRunning, 4},
		{"capacity arrives during the wait and the Play starts",
			[]transcode.Admission{joiningAdmission(spec.NoWorkerRunning, true), joiningAdmission(spec.NoWorkerWithFreeCores, true), admitted}, "", 3},
		{"a join that gives up is refused by its new reason",
			[]transcode.Admission{joiningAdmission(spec.NoWorkerWithFreeCores, true), joiningAdmission(spec.NoWorkerHoldsIt, false)}, spec.NoWorkerHoldsIt, 2},
		{"no current machine holds it and a worker's capacity is unknown",
			[]transcode.Admission{joiningAdmission(spec.NoWorkerHoldsIt, true)}, spec.NoWorkerHoldsIt, 1},
	} {
		t.Run(each.name, func(t *testing.T) {
			script := &admissionScript{answers: each.answers}
			service := &Service{JoinWait: 3 * joinPoll, JoinTicks: joiningTicks(3)}
			budget := service.newJoinBudget()
			defer budget.stop()
			answer, err := service.admission(context.Background(), budget, script.check)
			if err != nil {
				t.Fatalf("admission: %v", err)
			}
			if answer.Reason != each.reason {
				t.Errorf("admission reason %q, want %q", answer.Reason, each.reason)
			}
			if script.calls != each.calls {
				t.Errorf("%d looks at capacity, want %d", script.calls, each.calls)
			}
		})
	}
}

// The wait answers with the admission it read last, not the first stale one:
// capacity arriving in the last 250 ms starts the Play, and a reason that
// changed during the wait is the one refused.
func TestAJoiningWaitAnswersWithItsLatestAdmission(t *testing.T) {
	for _, each := range []struct {
		name    string
		answers []transcode.Admission
		reason  string
	}{
		{"capacity arrives on the last poll",
			[]transcode.Admission{joiningAdmission(spec.NoWorkerRunning, true), joiningAdmission(spec.NoWorkerWithFreeCores, true),
				joiningAdmission(spec.NoWorkerWithFreeCores, true), transcode.Admission{How: transcode.AdmittedOnOneWorker}}, ""},
		{"the refusal changes during the wait",
			[]transcode.Admission{joiningAdmission(spec.NoWorkerRunning, true), joiningAdmission(spec.NoWorkerWithFreeCores, true)},
			spec.NoWorkerWithFreeCores},
	} {
		t.Run(each.name, func(t *testing.T) {
			script := &admissionScript{answers: each.answers}
			service := &Service{JoinWait: 3 * joinPoll, JoinTicks: joiningTicks(3)}
			budget := service.newJoinBudget()
			defer budget.stop()
			answer, err := service.admission(context.Background(), budget, script.check)
			if err != nil {
				t.Fatalf("admission: %v", err)
			}
			if answer.Reason != each.reason {
				t.Errorf("admission reason %q, want %q", answer.Reason, each.reason)
			}
		})
	}
}

// One Play decision shares one budget, so a second version cannot start a
// second wait: the second look answers on the truth it has, with no new polls.
func TestOnePlayDecisionSharesOneJoinBudget(t *testing.T) {
	service := &Service{JoinWait: 3 * joinPoll, JoinTicks: joiningTicks(6)}
	budget := service.newJoinBudget()
	defer budget.stop()
	script := &admissionScript{answers: []transcode.Admission{joiningAdmission(spec.NoWorkerRunning, true)}}
	for _, version := range []string{"first", "second"} {
		answer, err := service.admission(context.Background(), budget, script.check)
		if err != nil || answer.Reason != spec.NoWorkerRunning || !answer.Joining {
			t.Fatalf("%s version: admission %+v, err %v; want the truthful joining refusal", version, answer, err)
		}
	}
	if left := len(service.JoinTicks); left != 3 {
		t.Errorf("%d polls left of six, want three: every version consumed the same budget", left)
	}
	if script.calls != 5 { // Three polls on the first version, one look on the second: no back-to-back re-check.
		t.Errorf("%d looks at capacity, want 5", script.calls)
	}
}

// The wait's bound is the clock's, so a request whose own wait runs out still
// answers a truthful joining refusal rather than an error, and a failed
// capacity read is never masked.
func TestAJoiningCapacityWaitEndsOnTheRequestsOwnBoundAndOnFailure(t *testing.T) {
	joining := func() (transcode.Admission, error) { return joiningAdmission(spec.NoWorkerRunning, true), nil }
	t.Run("the request runs out", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		service := &Service{JoinWait: 10 * joinPoll, JoinTicks: make(chan time.Time)}
		budget := service.newJoinBudget()
		defer budget.stop()
		answer, err := service.admission(ctx, budget, joining)
		if err != nil || answer.Reason != spec.NoWorkerRunning {
			t.Fatalf("admission %+v, err %v; want the truthful refusal and no error", answer, err)
		}
	})
	t.Run("the request runs out inside a look", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		check := func() (transcode.Admission, error) {
			calls++
			if calls == 2 {
				cancel()
				return transcode.Admission{}, fmt.Errorf("reading capacity: %w", context.Canceled)
			}
			return joiningAdmission(spec.NoWorkerRunning, true), nil
		}
		service := &Service{JoinWait: 3 * joinPoll, JoinTicks: joiningTicks(3)}
		budget := service.newJoinBudget()
		defer budget.stop()
		answer, err := service.admission(ctx, budget, check)
		if err != nil || answer.Reason != spec.NoWorkerRunning || !answer.Joining {
			t.Fatalf("admission %+v, err %v; want the truthful joining refusal and no error", answer, err)
		}
	})
	t.Run("a capacity read fails", func(t *testing.T) {
		failed := errors.New("the database did not answer")
		service := &Service{JoinWait: joinPoll, JoinTicks: joiningTicks(1)}
		budget := service.newJoinBudget()
		defer budget.stop()
		_, err := service.admission(context.Background(), budget, func() (transcode.Admission, error) {
			return transcode.Admission{}, failed
		})
		if !errors.Is(err, failed) {
			t.Errorf("admission error %v, want %v", err, failed)
		}
	})
}

// A Reserve or commit error on the look that reaches the bound is returned,
// never swallowed into a stale machines-busy answer. The last in-loop look is
// the bound's look, so no second back-to-back check follows it.
func TestABoundCheckErrorIsNeverMasked(t *testing.T) {
	failed := errors.New("reserving capacity failed at the bound")
	calls := 0
	check := func() (transcode.Admission, error) {
		calls++
		if calls == 4 { // The last of three injected polls.
			return transcode.Admission{}, failed
		}
		return joiningAdmission(spec.NoWorkerRunning, true), nil
	}
	service := &Service{JoinWait: 3 * joinPoll, JoinTicks: joiningTicks(3)}
	budget := service.newJoinBudget()
	defer budget.stop()
	answer, err := service.admission(context.Background(), budget, check)
	if !errors.Is(err, failed) {
		t.Errorf("admission error %v, want %v", err, failed)
	}
	if answer.Reason != spec.NoWorkerRunning {
		t.Errorf("admission kept the last truthful refusal %q", answer.Reason)
	}
	if calls != 4 {
		t.Errorf("%d looks at capacity, want 4: no re-check after the bound", calls)
	}
}

// logAdmission writes one line for each refusal: a busy refusal's INFO must not
// be followed by a WARN claiming no worker can make the film.
func TestLogAdmissionWritesOneLineForEveryRefusal(t *testing.T) {
	for _, each := range []struct {
		name      string
		admission transcode.Admission
		level     string
	}{
		{"busy", transcode.Admission{Reason: spec.NoWorkerWithFreeCores}, "INFO"},
		{"joining", joiningAdmission(spec.NoWorkerRunning, true), "INFO"},
		{"too slow", transcode.Admission{Reason: spec.NoWorkerHoldsIt}, "WARN"},
		{"store slow", transcode.Admission{Reason: spec.StoreCannotKeepUp}, "WARN"},
		{"remembered failure", transcode.Admission{Reason: spec.RememberedFailure}, "WARN"},
		{"permanent refusal", transcode.Admission{Reason: spec.JobNotPriced}, "WARN"},
	} {
		t.Run(each.name, func(t *testing.T) {
			lines := logged(t, func() { logAdmission(each.admission, "s3://made") })
			if len(lines) != 1 {
				t.Fatalf("%d log lines, want 1: %v", len(lines), lines)
			}
			if lines[0]["level"] != each.level {
				t.Errorf("log level %v, want %s", lines[0]["level"], each.level)
			}
		})
	}
}

// The refusal of a Play whose capacity is joining is machines-busy, which the
// contract answers with Retry-After, not cannot-convert-now or too-slow. No
// current placement is permanent while real capacity joins, including a budget
// no current worker has.
func TestAJoiningCapacityRefusalIsMachinesBusyWithRetry(t *testing.T) {
	for _, each := range []struct {
		name   string
		answer transcode.Admission
		want   Refusal
	}{
		{"a worker joining, no worker running", joiningAdmission(spec.NoWorkerRunning, true), MachinesBusy},
		{"a worker of this version joining", joiningAdmission(spec.NoWorkerOfThisOutputVersion, true), MachinesBusy},
		{"workers busy while capacity joins", joiningAdmission(spec.NoWorkerWithFreeCores, true), MachinesBusy},
		{"no worker running and none joining", joiningAdmission(spec.NoWorkerRunning, false), CannotConvertNow},
		{"the wait ran out on a worker of another version", joiningAdmission(spec.NoWorkerOfThisOutputVersion, false), CannotConvertNow},
		{"no machine could ever hold it", joiningAdmission(spec.NoWorkerHoldsIt, false), MachinesTooSlow},
		{"no current machine holds it while a worker joins", joiningAdmission(spec.NoWorkerHoldsIt, true), MachinesBusy},
		{"no worker's memory holds it while a worker joins", joiningAdmission(spec.NoWorkerHasTheMemory, true), MachinesBusy},
		{"no worker's scratch holds it while a worker joins", joiningAdmission(spec.NoWorkerHasTheScratch, true), MachinesBusy},
		{"no worker's memory holds it and none joins", joiningAdmission(spec.NoWorkerHasTheMemory, false), CannotConvertNow},
		{"no worker's scratch holds it and none joins", joiningAdmission(spec.NoWorkerHasTheScratch, false), CannotConvertNow},
		{"a remembered failure while a worker joins", joiningAdmission(spec.RememberedFailure, true), CannotConvertNow},
		{"unconfirmed slow start-up rehearsal", transcode.Admission{Reason: spec.NoWorkerHoldsIt, UnconfirmedRehearsal: true}, MachinesBusy},
		{"confirmed slow start-up rehearsal", transcode.Admission{Reason: spec.NoWorkerHoldsIt, UnconfirmedRehearsal: false}, MachinesTooSlow},
	} {
		if got := admissionRefusal(each.answer); got != each.want {
			t.Errorf("%s: refusal %q, want %q", each.name, got, each.want)
		}
	}
}

func TestUnconfirmedRehearsalDoesNotStepDownOrWaitAsJoin(t *testing.T) {
	unconfirmed := transcode.Admission{Reason: spec.NoWorkerHoldsIt, UnconfirmedRehearsal: true}
	if canStepDownAdmission(unconfirmed) {
		t.Error("unconfirmed rehearsal allowed HDR step-down")
	}
	if fallsBackToLive(unconfirmed, true) {
		t.Error("unconfirmed rehearsal fell back from prepared on-demand to live")
	}
	if joiningRefusal(unconfirmed) {
		t.Error("unconfirmed rehearsal without Joining triggered a 2 s join wait")
	}
	if got := admissionWhy(unconfirmed); got != rehearsalUnconfirmed {
		t.Errorf("admissionWhy = %+v, want %+v", got, rehearsalUnconfirmed)
	}
	if inputs := inputsOf(admissionRefusal(unconfirmed), unconfirmed, markedSpec()); inputs != nil {
		t.Errorf("unconfirmed rehearsal recorded machines-too-slow inputs: %+v", inputs)
	}
}

// A refusal that only the joining capacity makes temporary names that join to
// the operator, not a permanent lack of workers, speed or budget.
func TestAJoiningOnlyRefusalNamesTheJoiningCause(t *testing.T) {
	for _, each := range []struct {
		name      string
		admission transcode.Admission
		want      cause
	}{
		{"no worker running", joiningAdmission(spec.NoWorkerRunning, true), capacityJoining},
		{"a worker of this version joining", joiningAdmission(spec.NoWorkerOfThisOutputVersion, true), capacityJoining},
		{"no machine holds it", joiningAdmission(spec.NoWorkerHoldsIt, true), capacityJoining},
		{"no worker's memory holds it", joiningAdmission(spec.NoWorkerHasTheMemory, true), capacityJoining},
		{"no worker's scratch holds it", joiningAdmission(spec.NoWorkerHasTheScratch, true), capacityJoining},
		{"workers busy while capacity joins", joiningAdmission(spec.NoWorkerWithFreeCores, true), workersBusy},
		{"no worker running and none joins", joiningAdmission(spec.NoWorkerRunning, false), noWorker},
		{"no worker's memory holds it and none joins", joiningAdmission(spec.NoWorkerHasTheMemory, false), admissionCause(spec.NoWorkerHasTheMemory)},
	} {
		if got := admissionWhy(each.admission); got != each.want {
			t.Errorf("%s: cause %+v, want %+v", each.name, got, each.want)
		}
	}
}

// joiningScript is whether capacity is still joining at each look.
type joiningScript struct {
	joining []bool
	calls   int
}

func (script *joiningScript) check() (bool, error) {
	joining := script.joining[min(script.calls, len(script.joining)-1)]
	script.calls++
	return joining, nil
}

// A falling-behind playback is not ended while a real join is in progress. It
// ends when no capacity is joining or the bounded wait runs out, and is spared
// for one report when the join resolves.
func TestAFallingBehindPlaybackWaitsForJoiningCapacity(t *testing.T) {
	for _, each := range []struct {
		name    string
		joining []bool
		ends    bool
		calls   int
	}{
		{"no capacity joining ends at once", []bool{false}, true, 1},
		{"a join in progress holds the end", []bool{true, true}, true, 4},
		{"capacity arrives and the playback goes on", []bool{true, true, false}, false, 3},
	} {
		t.Run(each.name, func(t *testing.T) {
			script := &joiningScript{joining: each.joining}
			service := &Service{JoinWait: 3 * joinPoll, JoinTicks: joiningTicks(3)}
			if ends := service.joiningEnd(context.Background(), script.check); ends != each.ends {
				t.Errorf("ends %v, want %v", ends, each.ends)
			}
			if script.calls != each.calls {
				t.Errorf("%d looks at joining capacity, want %d", script.calls, each.calls)
			}
		})
	}
}

// A failed read of joining capacity is warned and ends the playback on its own
// sample, so no failure is hidden behind a wait.
func TestAJoiningCapacityReadFailureEndsOnTheSample(t *testing.T) {
	service := &Service{JoinWait: joinPoll, JoinTicks: joiningTicks(1)}
	failed := func() (bool, error) { return true, errors.New("the database did not answer") }
	if !service.joiningEnd(context.Background(), failed) {
		t.Error("a failed read held back the end")
	}
}

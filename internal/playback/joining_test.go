package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// joiningTicks is a deterministic clock for a bounded wait: one value is one
// poll, and the test decides how many polls the wait may take.
func joiningTicks(polls int) chan time.Time {
	ticks := make(chan time.Time, polls)
	for poll := 0; poll < polls; poll++ {
		ticks <- time.Time{}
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
			[]transcode.Admission{joiningAdmission(spec.NoWorkerRunning, true), joiningAdmission(spec.NoWorkerWithFreeCores, true), admitted}, "", 4},
		{"a join that gives up is refused by its new reason",
			[]transcode.Admission{joiningAdmission(spec.NoWorkerWithFreeCores, true), joiningAdmission(spec.NoWorkerHoldsIt, false)}, spec.NoWorkerHoldsIt, 3},
		{"no current machine holds it and a worker's capacity is unknown",
			[]transcode.Admission{joiningAdmission(spec.NoWorkerHoldsIt, true)}, spec.NoWorkerHoldsIt, 1},
	} {
		t.Run(each.name, func(t *testing.T) {
			script := &admissionScript{answers: each.answers}
			service := &Service{JoinWait: 3 * joinPoll, JoinTicks: joiningTicks(3)}
			answer, err := service.admission(context.Background(), script.check)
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

// The wait's bound is the clock's, so a request whose own wait runs out still
// answers a refusal rather than an error, and a failed capacity read is never
// masked.
func TestAJoiningCapacityWaitEndsOnTheRequestsOwnBoundAndOnFailure(t *testing.T) {
	joining := func() (transcode.Admission, error) { return joiningAdmission(spec.NoWorkerRunning, true), nil }
	t.Run("the request runs out", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		service := &Service{JoinWait: 10 * joinPoll, JoinTicks: make(chan time.Time)}
		answer, err := service.admission(ctx, joining)
		if err != nil || answer.Reason != spec.NoWorkerRunning {
			t.Fatalf("admission %+v, err %v; want the truthful refusal and no error", answer, err)
		}
	})
	t.Run("a capacity read fails", func(t *testing.T) {
		failed := errors.New("the database did not answer")
		service := &Service{JoinWait: joinPoll, JoinTicks: joiningTicks(1)}
		_, err := service.admission(context.Background(), func() (transcode.Admission, error) {
			return transcode.Admission{}, failed
		})
		if !errors.Is(err, failed) {
			t.Errorf("admission error %v, want %v", err, failed)
		}
	})
}

// The refusal of a Play whose capacity is joining is machines-busy, which the
// contract answers with Retry-After, not cannot-convert-now or too-slow.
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
		{"no worker's budget holds it", joiningAdmission(spec.NoWorkerHasTheMemory, false), CannotConvertNow},
		{"a remembered failure while a worker joins", joiningAdmission(spec.RememberedFailure, true), CannotConvertNow},
	} {
		if got := admissionRefusal(each.answer); got != each.want {
			t.Errorf("%s: refusal %q, want %q", each.name, got, each.want)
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

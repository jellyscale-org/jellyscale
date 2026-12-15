package playback

import (
	"context"
	"log/slog"
	"time"

	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

const (
	// joinWait bounds one Play decision's wait for capacity known to be
	// joining: short enough that a Play stays inside its own database wait.
	joinWait = 2 * time.Second
	joinPoll = 250 * time.Millisecond
)

// joinBudget is one decision's wait for joining capacity. Every look shares its
// grace deadline, so only the first can wait for a worker's lock; every version
// shares its ticks and clock, so none starts a new wait. With real ticks the
// wall-clock deadline bounds a slow consumer; with injected ticks the clock
// alone decides, so a slow test runner cannot cut the poll sequence short.
type joinBudget struct {
	ticks    <-chan time.Time
	ticker   *time.Ticker
	deadline time.Time
	grace    time.Time
	clock    time.Time // The injected clock's latest reading.
	start    time.Time // Its reading when the decision began.
	wait     time.Duration
	polls    int64
}

func (service *Service) newJoinBudget() *joinBudget {
	wait := service.JoinWait
	if wait <= 0 {
		wait = joinWait
	}
	now := time.Now()
	budget := &joinBudget{deadline: now.Add(wait), grace: now.Add(min(wait, transcode.AdmissionGrace())),
		start: now, clock: now, wait: wait, polls: max(1, int64(wait/joinPoll))}
	if service.JoinTicks != nil {
		budget.ticks = service.JoinTicks
		budget.start, budget.clock = time.Time{}, time.Time{}
	} else {
		budget.ticker = time.NewTicker(joinPoll)
		budget.ticks = budget.ticker.C
	}
	return budget
}

func (budget *joinBudget) stop() {
	if budget.ticker != nil {
		budget.ticker.Stop()
	}
}

func (budget *joinBudget) advance(reading time.Time) {
	budget.clock = reading
	budget.polls--
}

func (budget *joinBudget) done() bool {
	if budget.polls <= 0 || !budget.clock.Before(budget.start.Add(budget.wait)) {
		return true
	}
	// An injected clock decides the bound alone. Checking the real deadline too
	// would make a slow CI runner cut an injected poll sequence short.
	return budget.ticker != nil && !time.Now().Before(budget.deadline)
}

// joiningRefusal says whether a real join could change this admission now.
func joiningRefusal(admission transcode.Admission) bool {
	return admission.Joining && transcode.WaitableAdmission(admission.Reason)
}

// admission asks Making once, and while a waitable refusal says capacity is
// joining, polls until the decision's shared budget runs out. It keeps the last
// answer it read, so a refusal is the truth of that moment.
func (service *Service) admission(ctx context.Context, budget *joinBudget, check func() (transcode.Admission, error)) (transcode.Admission, error) {
	answer, err := check()
	if err != nil || !joiningRefusal(answer) {
		return answer, err
	}
	return service.waitForJoin(ctx, budget, answer, check)
}

// waitForJoin polls Making on the decision's clock while its answer is a
// joining refusal. Every poll, the last 250 ms included, is read; the last look
// is the check that reaches the bound, so there is no second back-to-back call
// whose error could be dropped. A request that runs out keeps its truthful
// joining refusal, never an error the app sees as unavailable.
func (service *Service) waitForJoin(ctx context.Context, budget *joinBudget, answer transcode.Admission, check func() (transcode.Admission, error)) (transcode.Admission, error) {
	for !budget.done() {
		select {
		case <-ctx.Done():
			return answer, nil
		case reading := <-budget.ticks:
			budget.advance(reading)
		}
		looked, err := check()
		if err != nil {
			if ctx.Err() != nil && joiningRefusal(answer) {
				return answer, nil
			}
			return answer, err
		}
		answer = looked
		if !joiningRefusal(answer) {
			return answer, nil
		}
	}
	return answer, nil
}

// joiningEnd says whether a playback that fell behind may end now. A real join
// holds its end for a bounded wait; if the join resolves, the playback gets one
// report to show whether the new capacity saved it. A failed read is warned and
// ends the playback on its own sample, hiding nothing.
func (service *Service) joiningEnd(ctx context.Context, joining func() (bool, error)) bool {
	yes, err := joining()
	if err != nil {
		slog.Warn("reading joining capacity failed; the playback is judged on its own", "error", err)
		return true
	}
	if !yes {
		return true // No capacity is joining: the end is truthful.
	}
	budget := service.newJoinBudget()
	defer budget.stop()
	check := func() (transcode.Admission, error) {
		joiningNow, err := joining()
		if err != nil || !joiningNow {
			return transcode.Admission{}, err
		}
		return transcode.Admission{Reason: spec.NoWorkerRunning, Joining: true}, nil
	}
	answer, err := service.waitForJoin(ctx, budget, transcode.Admission{Reason: spec.NoWorkerRunning, Joining: true}, check)
	if err != nil {
		slog.Warn("reading joining capacity failed; the playback is judged on its own", "error", err)
		return true
	}
	return answer.Joining
}

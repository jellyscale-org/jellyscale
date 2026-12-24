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
// shares its polls, so none starts a new wait. An injected clock is bounded by
// its polls alone, so a slow test runner cannot cut a poll sequence short; a
// real ticker is bounded by the wall clock too, for a slow consumer.
type joinBudget struct {
	ticks    <-chan time.Time
	ticker   *time.Ticker // nil with an injected clock.
	deadline time.Time
	grace    time.Time
	polls    int
}

func (service *Service) newJoinBudget() *joinBudget {
	wait := service.JoinWait
	if wait <= 0 {
		wait = joinWait
	}
	now := time.Now()
	budget := &joinBudget{ticks: service.JoinTicks, deadline: now.Add(wait),
		grace: now.Add(min(wait, transcode.AdmissionGrace())), polls: max(1, int(wait/joinPoll))}
	if budget.ticks == nil {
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

// noJoinWait returns an already-spent budget so an optional fidelity upgrade
// checks capacity once and falls back immediately without stalling on joining
// workers or a lockless-worker grace period.
func noJoinWait() *joinBudget {
	return &joinBudget{grace: time.Now().Add(-time.Second)}
}

func (budget *joinBudget) done() bool {
	return budget.polls <= 0 || (budget.ticker != nil && !time.Now().Before(budget.deadline))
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
		case <-budget.ticks:
			budget.polls--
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

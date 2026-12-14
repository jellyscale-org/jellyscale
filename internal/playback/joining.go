package playback

import (
	"context"
	"log/slog"
	"time"

	"jellyscale/internal/transcode"
)

const (
	// joinWait bounds one wait for capacity known to be joining: short enough
	// that a Play stays inside its own database wait, and a report inside its.
	joinWait = 2 * time.Second
	joinPoll = 250 * time.Millisecond
)

// admission asks Making until its answer holds: a job with no placement waits
// for capacity known to be joining, bounded by JoinWait. When the wait runs out
// the last answer is kept, so the refusal is the truth of that moment.
func (service *Service) admission(ctx context.Context, check func() (transcode.Admission, error)) (transcode.Admission, error) {
	for {
		admission, err := check()
		if err != nil || !admission.Joining || !transcode.WaitableAdmission(admission.Reason) {
			return admission, err
		}
		still, err := service.waitForJoin(ctx, func() (bool, error) {
			looked, err := check()
			return looked.Joining, err
		})
		if err != nil || still {
			return admission, err
		}
	}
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
	still, err := service.waitForJoin(ctx, joining)
	if err != nil {
		slog.Warn("reading joining capacity failed; the playback is judged on its own", "error", err)
		return true
	}
	return still
}

// waitForJoin waits while joining says capacity is still on its way, on the
// service's clock, at most JoinWait. It answers whether it is still joining
// when the wait ends: true when the bound or the request ran out, so a caller
// decides on the truth it has; false when the join resolved, so it looks again.
func (service *Service) waitForJoin(ctx context.Context, joining func() (bool, error)) (bool, error) {
	ticks := service.JoinTicks
	var ticker *time.Ticker
	if ticks == nil {
		ticker = time.NewTicker(joinPoll)
		defer ticker.Stop()
		ticks = ticker.C
	}
	wait := service.JoinWait
	if wait <= 0 {
		wait = joinWait
	}
	for poll := int64(0); poll < max(1, int64(wait/joinPoll)); poll++ {
		yes, err := joining()
		if err != nil || !yes {
			return false, err
		}
		select {
		case <-ctx.Done():
			return true, nil
		case <-ticks:
		}
	}
	return true, nil
}

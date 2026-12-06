package transcode

import (
	"context"
	"testing"
	"time"
)

// The cut is the table's cutMargin before the lease can lapse (DOMAINS 25), and
// the lease's end when the lease is no longer than the margin.
func TestACutIsTheCutMarginBeforeTheLeaseCanLapse(t *testing.T) {
	for _, c := range []struct{ lease, want time.Duration }{
		{0, 9500 * time.Millisecond}, // The default lease, 10 s.
		{3 * time.Second, 2500 * time.Millisecond},
		{400 * time.Millisecond, 400 * time.Millisecond},
		{500 * time.Millisecond, 500 * time.Millisecond},
	} {
		k := &leaseKeeper{w: &Worker{Lease: c.lease}}
		if got := k.cutAfter(); got != c.want {
			t.Errorf("a lease of %v is cut after %v, want %v", c.lease, got, c.want)
		}
	}
}

// A renewal answered as the cut's timer fires moves the cut on, and the timer,
// which Reset cannot recall once it has fired, then finds the job renewed and
// leaves it, for every kind of job. A cut that is due still ends the job.
func TestACutThatFiresAsARenewalLandsLeavesTheJob(t *testing.T) {
	for _, id := range []leaseID{{id: 7}, {key: "a-subtitle-job"}} {
		for _, c := range []struct {
			cutIn time.Duration // From now, where the last answered renewal put the cut.
			ended bool
		}{
			{time.Second, false},
			{-time.Millisecond, true},
		} {
			k := &leaseKeeper{w: &Worker{}}
			work, cancel := context.WithCancelCause(context.Background())
			job := &leasedJob{id: id, keeper: k, cancel: cancel, cutAt: time.Now().Add(c.cutIn)}
			k.cut(job) // As the timer that fired does.
			if ended := work.Err() != nil; ended != c.ended {
				t.Errorf("job %v with its cut %v from now: ended %v, want %v", id, c.cutIn, ended, c.ended)
			}
			cancel(nil)
		}
	}
}

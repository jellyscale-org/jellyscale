package people

import (
	"context"
	"sync"
	"time"
)

// fifoGate bounds concurrent work and hands freed slots to waiters in arrival
// order, up to a bounded wait and queue length.
type fifoGate struct {
	mu       sync.Mutex
	limit    int
	maxQueue int
	inUse    int
	waiters  []chan struct{}
}

func newFIFOGate(limit, maxQueue int) *fifoGate {
	return &fifoGate{limit: limit, maxQueue: maxQueue}
}

// acquire waits up to wait (or until ctx ends) for a slot. When ok is true, the
// caller must invoke release once the work finishes. waited is true when the
// caller entered the wait queue because all slots were busy.
func (gate *fifoGate) acquire(ctx context.Context, wait time.Duration) (release func(), ok bool, waited bool) {
	gate.mu.Lock()
	if gate.inUse < gate.limit && len(gate.waiters) == 0 {
		gate.inUse++
		gate.mu.Unlock()
		return sync.OnceFunc(gate.release), true, false
	}
	if gate.maxQueue > 0 && len(gate.waiters) >= gate.maxQueue {
		gate.mu.Unlock()
		return nil, false, false
	}
	ready := make(chan struct{})
	gate.waiters = append(gate.waiters, ready)
	gate.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ready:
		return sync.OnceFunc(gate.release), true, true
	case <-ctx.Done():
	case <-timer.C:
	}

	gate.mu.Lock()
	for index, waiter := range gate.waiters {
		if waiter == ready {
			copy(gate.waiters[index:], gate.waiters[index+1:])
			gate.waiters[len(gate.waiters)-1] = nil
			gate.waiters = gate.waiters[:len(gate.waiters)-1]
			gate.mu.Unlock()
			return nil, false, true
		}
	}
	gate.mu.Unlock()
	// A concurrent release already handed a slot to ready; return it.
	gate.release()
	return nil, false, true
}

func (gate *fifoGate) release() {
	gate.mu.Lock()
	if len(gate.waiters) > 0 {
		next := gate.waiters[0]
		copy(gate.waiters, gate.waiters[1:])
		gate.waiters[len(gate.waiters)-1] = nil
		gate.waiters = gate.waiters[:len(gate.waiters)-1]
		close(next)
		gate.mu.Unlock()
		return
	}
	gate.inUse--
	gate.mu.Unlock()
}

package transcode

import (
	"context"
	"testing"
)

// Between losing its lock and letting go of it, a worker may not claim: a
// job claimed then would run on a context that has already ended. Without the
// lock, or with a lock that has ended, it claims nothing, though the context its
// running jobs share is still alive.
func TestALostLockIsNotHeldBeforeItIsLetGo(t *testing.T) {
	w := &Worker{}
	if _, ok := w.jobContext(); ok {
		t.Fatal("held with no lock taken")
	}
	held, lose := context.WithCancelCause(context.Background())
	lock := &liveness{lost: make(chan struct{})}
	w.setHeld(held, lock)
	if _, ok := w.jobContext(); !ok {
		t.Fatal("not held while the lock is held")
	}
	close(lock.lost)
	if _, ok := w.jobContext(); ok {
		t.Error("a worker whose lock connection ended claims a job")
	}
	w.setLock(nil)
	if _, ok := w.jobContext(); ok {
		t.Error("a worker taking its lock again claims a job")
	}
	w.setLock(&liveness{lost: make(chan struct{})})
	lose(errLockLost)
	if _, ok := w.jobContext(); ok {
		t.Error("held after the lock was lost, before the session ends")
	}
}

// A session that has ended leaves the worker as it was before its first: with no
// context of its own, which subtitleContext reads as no session, so that a job it
// claims runs on the caller's. It is not left with a context that has ended, with
// which it claims nothing.
func TestAWorkerWhoseSessionEndedIsAsOneThatNeverHadOne(t *testing.T) {
	type callerKey struct{}
	caller := context.WithValue(context.Background(), callerKey{}, true)
	w := &Worker{}
	claims := func(want context.Context, wantSession string, wantHeld bool, when string) {
		t.Helper()
		got, session, held := w.subtitleContext(caller)
		if got != want || session != wantSession || held != wantHeld {
			t.Errorf("%s: the context wanted %v, session %q, claims %v; wanted session %q, claims %v", when, got == want, session, held, wantSession, wantHeld)
		}
	}
	claims(caller, "", true, "before any session")
	held, lose := context.WithCancelCause(context.WithValue(caller, sessionKey{}, "first"))
	w.setHeld(held, &liveness{lost: make(chan struct{})})
	claims(held, "first", true, "in a session")
	lose(errLockLost)
	claims(nil, "", false, "in a session that has ended")
	w.endHeld()
	claims(caller, "", true, "after the session ended")
}

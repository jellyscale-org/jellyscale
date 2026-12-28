package db

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	sessionLockTimeout = 5 * time.Second
	sessionCloseWait   = 2 * time.Second
)

// ErrSessionLocksClosed is returned when Acquire is called after Close.
var ErrSessionLocksClosed = errors.New("session lock manager is closed")

// SessionLocks holds multiple Postgres session advisory locks on at most one
// dedicated connection outside the pool. If that connection fails or drops,
// every held lock's lost channel closes when detected so callers stop watching
// within seconds, before another worker can take over.
type SessionLocks struct {
	dial func(ctx context.Context) (*Lock, error)

	mu     sync.Mutex
	lock   *Lock
	held   map[string]chan struct{}
	closed bool
}

// NewSessionLocks creates a lock manager that shares one pinned Postgres
// connection across all locks acquired from pool.
func NewSessionLocks(pool *pgxpool.Pool) *SessionLocks {
	return &SessionLocks{
		dial: func(ctx context.Context) (*Lock, error) {
			return NewLock(ctx, pool)
		},
		held: make(map[string]chan struct{}),
	}
}

// Acquire attempts to take the session advisory lock named name on the shared
// connection. When acquired is true, the returned lost channel closes
// immediately if Release or Close is called or if the shared session drops.
func (s *SessionLocks) Acquire(ctx context.Context, name string) (lost <-chan struct{}, acquired bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false, ErrSessionLocksClosed
	}
	// Postgres session advisory locks are re-entrant on the same connection;
	// avoid incrementing the server lock count if this manager already holds it.
	if existing, ok := s.held[name]; ok {
		return existing, true, nil
	}
	callCtx, cancel := withTimeout(ctx, sessionLockTimeout)
	defer cancel()
	if s.lock == nil {
		lock, err := s.dial(callCtx)
		if err != nil {
			return nil, false, err
		}
		s.lock = lock
	}
	ok, err := s.lock.Try(callCtx, name)
	if err != nil {
		s.dropLocked()
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	ch := make(chan struct{})
	s.held[name] = ch
	return ch, true, nil
}

// Release releases the named lock and closes its lost channel. It is safe to
// call more than once or when the lock is no longer held.
func (s *SessionLocks) Release(ctx context.Context, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.held[name]
	if !ok {
		return
	}
	delete(s.held, name)
	close(ch)
	if s.lock == nil {
		return
	}
	callCtx, cancel := withTimeout(ctx, sessionLockTimeout)
	defer cancel()
	if _, err := s.lock.Conn().Exec(callCtx, "SELECT pg_advisory_unlock(hashtextextended($1, 0))", name); err != nil {
		s.dropLocked()
	}
}

// Check verifies that the shared lock session is still alive when at least one
// lock is held. On any error, it immediately revokes every held lock and
// closes the broken connection.
func (s *SessionLocks) Check(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil || len(s.held) == 0 {
		return nil
	}
	callCtx, cancel := withTimeout(ctx, sessionLockTimeout)
	defer cancel()
	if err := s.lock.Conn().Ping(callCtx); err != nil {
		s.dropLocked()
		return err
	}
	return nil
}

// HeldCount reports how many locks this manager currently believes it holds.
func (s *SessionLocks) HeldCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.held)
}

// BackendPID returns the Postgres backend PID of the shared connection, or 0
// when no connection is open.
func (s *SessionLocks) BackendPID() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil {
		return 0
	}
	return s.lock.Conn().PgConn().PID()
}

// Close revokes every held lock and closes the shared connection.
func (s *SessionLocks) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.dropLocked()
}

func (s *SessionLocks) dropLocked() {
	for name, ch := range s.held {
		close(ch)
		delete(s.held, name)
	}
	if s.lock != nil {
		lock := s.lock
		s.lock = nil
		closeCtx, cancel := context.WithTimeout(context.Background(), sessionCloseWait)
		defer cancel()
		_ = lock.UnlockAll(closeCtx)
		_ = lock.Conn().Close(closeCtx)
	}
}

func withTimeout(ctx context.Context, max time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= max {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, max)
}

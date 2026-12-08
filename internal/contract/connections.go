package contract

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultReadHeaderTimeout bounds reading HTTP request headers.
	DefaultReadHeaderTimeout = 10 * time.Second
	// DefaultReadTimeout bounds reading full HTTP requests (headers plus body).
	DefaultReadTimeout = 15 * time.Second
	// DefaultWriteTimeout bounds handling and writing an HTTP response.
	DefaultWriteTimeout = 30 * time.Second
	// DefaultIdleTimeout keeps idle keep-alive connections open past typical
	// upstream proxy keep-alive settings.
	DefaultIdleTimeout = 120 * time.Second
	// DefaultMaxHeaderBytes leaves room for Go's 4,096-byte allowance so the
	// enforced header ceiling is 32 KiB on fresh connections.
	DefaultMaxHeaderBytes = 28 << 10
	// DefaultMaxConns is the concurrent TCP connection bound per api replica.
	DefaultMaxConns = 1024
)

// ServerLimits configures an HTTP server's timeouts, header cap, and
// connection bound. Zero fields use the production defaults.
type ServerLimits struct {
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	MaxHeaderBytes    int
	MaxConns          int
	Role              string // Named in the server's log lines; empty is api.
}

func (limits ServerLimits) withDefaults() ServerLimits {
	if limits.ReadHeaderTimeout <= 0 {
		limits.ReadHeaderTimeout = DefaultReadHeaderTimeout
	}
	if limits.ReadTimeout <= 0 {
		limits.ReadTimeout = DefaultReadTimeout
	}
	if limits.WriteTimeout <= 0 {
		limits.WriteTimeout = DefaultWriteTimeout
	}
	if limits.IdleTimeout <= 0 {
		limits.IdleTimeout = DefaultIdleTimeout
	}
	if limits.MaxHeaderBytes <= 0 {
		limits.MaxHeaderBytes = DefaultMaxHeaderBytes
	}
	if limits.MaxConns <= 0 {
		limits.MaxConns = DefaultMaxConns
	}
	if limits.Role == "" {
		limits.Role = "api"
	}
	return limits
}

type connPhase int32

const (
	phasePreHeader connPhase = iota
	phaseIdle
	phaseUnverified
	phaseVerified
)

type connKey struct{}

// ConnPool bounds concurrent TCP connections, evicting the oldest idle
// keep-alive connection first and otherwise the single oldest active
// non-verified connection (preHeader or unverified, measured from when its
// current request began) when full. Verified signed-in requests in flight and
// newcomers are never evicted.
type ConnPool struct {
	mu      sync.Mutex
	limit   int
	role    string
	counter *eventCounter
	nextSeq uint64
	conns   map[*trackedConn]struct{}
}

// NewHTTPServer builds an http.Server with jellyscale's timeouts, header limit,
// and connection-tracking pool.
func NewHTTPServer(handler http.Handler, limits ServerLimits) (*http.Server, *ConnPool) {
	cfg := limits.withDefaults()
	counter := defaultCounter
	if s, ok := handler.(*Server); ok {
		counter = s.events()
	}
	pool := &ConnPool{
		limit:   cfg.MaxConns,
		role:    cfg.Role,
		counter: counter,
		conns:   map[*trackedConn]struct{}{},
	}
	httpServer := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		ConnContext:       pool.connContext,
		ConnState:         pool.connState,
	}
	return httpServer, pool
}

// Wrap wraps listener so accepted connections are bounded by the pool.
func (pool *ConnPool) Wrap(listener net.Listener) net.Listener {
	return &boundedListener{Listener: listener, pool: pool}
}

func (pool *ConnPool) connContext(ctx context.Context, conn net.Conn) context.Context {
	if tracked, ok := conn.(*trackedConn); ok {
		return context.WithValue(ctx, connKey{}, tracked)
	}
	return ctx
}

func (pool *ConnPool) connState(conn net.Conn, state http.ConnState) {
	tracked, ok := conn.(*trackedConn)
	if !ok {
		return
	}
	switch state {
	case http.StateNew:
		pool.setPhase(tracked, phasePreHeader, false)
	case http.StateActive:
		// A reused idle connection began a new request: reset age to now and
		// mark preHeader until ServeHTTP runs. Fresh connections keep their
		// accept age so header read timing cannot reorder them.
		pool.activate(tracked)
	case http.StateIdle:
		tracked.sawHeaderBytes.Store(false)
		tracked.headerTimeoutLogged.Store(false)
		pool.setPhase(tracked, phaseIdle, true)
	case http.StateHijacked, http.StateClosed:
		pool.remove(tracked)
	}
}

func (pool *ConnPool) activate(tracked *trackedConn) {
	pool.mu.Lock()
	if _, ok := pool.conns[tracked]; ok {
		wasIdle := connPhase(tracked.phase.Swap(int32(phasePreHeader))) == phaseIdle
		if wasIdle {
			pool.nextSeq++
			tracked.enteredSeq = pool.nextSeq
		}
	}
	pool.mu.Unlock()
}

func (pool *ConnPool) setPhase(tracked *trackedConn, phase connPhase, resetAge bool) {
	pool.mu.Lock()
	if _, ok := pool.conns[tracked]; ok {
		tracked.phase.Store(int32(phase))
		if resetAge {
			pool.nextSeq++
			tracked.enteredSeq = pool.nextSeq
		}
	}
	pool.mu.Unlock()
}

func (pool *ConnPool) remove(tracked *trackedConn) {
	pool.mu.Lock()
	delete(pool.conns, tracked)
	pool.mu.Unlock()
}

func (pool *ConnPool) admit(raw net.Conn) (*trackedConn, bool) {
	pool.mu.Lock()
	if len(pool.conns) >= pool.limit {
		victim := pool.pickVictimLocked()
		if victim == nil {
			pool.mu.Unlock()
			_ = raw.Close()
			pool.counter.logFailure(pool.role, "the connection bound was reached")
			return nil, false
		}
		delete(pool.conns, victim)
		pool.nextSeq++
		tracked := &trackedConn{Conn: raw, pool: pool, enteredSeq: pool.nextSeq}
		tracked.phase.Store(int32(phasePreHeader))
		pool.conns[tracked] = struct{}{}
		pool.mu.Unlock()
		_ = victim.Close()
		pool.counter.logFailure(pool.role, "the connection bound was reached")
		return tracked, true
	}
	pool.nextSeq++
	tracked := &trackedConn{Conn: raw, pool: pool, enteredSeq: pool.nextSeq}
	tracked.phase.Store(int32(phasePreHeader))
	pool.conns[tracked] = struct{}{}
	pool.mu.Unlock()
	return tracked, true
}

// pickVictimLocked evicts the oldest idle keep-alive connection first, and
// otherwise the single oldest active non-verified connection (preHeader or
// unverified). Verified connections are never evicted.
func (pool *ConnPool) pickVictimLocked() *trackedConn {
	var oldestIdle, oldestActive *trackedConn
	for candidate := range pool.conns {
		phase := connPhase(candidate.phase.Load())
		if phase == phaseVerified {
			continue
		}
		if phase == phaseIdle {
			if oldestIdle == nil || candidate.enteredSeq < oldestIdle.enteredSeq {
				oldestIdle = candidate
			}
			continue
		}
		if oldestActive == nil || candidate.enteredSeq < oldestActive.enteredSeq {
			oldestActive = candidate
		}
	}
	if oldestIdle != nil {
		return oldestIdle
	}
	return oldestActive
}

func markConnPhase(ctx context.Context, phase connPhase) {
	if tracked, ok := ctx.Value(connKey{}).(*trackedConn); ok {
		// Advancing from preHeader to unverified or verified keeps the request's
		// start age rather than making a slow request look newer.
		tracked.pool.setPhase(tracked, phase, false)
	}
}

type boundedListener struct {
	net.Listener
	pool *ConnPool
}

func (listener *boundedListener) Accept() (net.Conn, error) {
	for {
		raw, err := listener.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if tracked, ok := listener.pool.admit(raw); ok {
			return tracked, nil
		}
	}
}

type trackedConn struct {
	net.Conn
	pool                *ConnPool
	phase               atomic.Int32
	enteredSeq          uint64
	sawHeaderBytes      atomic.Bool
	headerTimeoutLogged atomic.Bool
	closed              atomic.Bool
}

func (conn *trackedConn) Read(buffer []byte) (int, error) {
	readBytes, err := conn.Conn.Read(buffer)
	if readBytes > 0 {
		phase := connPhase(conn.phase.Load())
		if phase == phaseIdle {
			conn.pool.activate(conn)
			conn.sawHeaderBytes.Store(true)
		} else if phase == phasePreHeader {
			conn.sawHeaderBytes.Store(true)
		}
	}
	if err != nil && connPhase(conn.phase.Load()) == phasePreHeader && conn.sawHeaderBytes.Load() && !conn.closed.Load() {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			if conn.headerTimeoutLogged.CompareAndSwap(false, true) {
				conn.pool.counter.logFailure(conn.pool.role, "a request header timed out")
			}
		}
	}
	return readBytes, err
}

func (conn *trackedConn) Write(buffer []byte) (int, error) {
	written, err := conn.Conn.Write(buffer)
	if err != nil && !conn.closed.Load() {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			conn.pool.counter.logFailure(conn.pool.role, "a response write timed out")
		}
	}
	return written, err
}

func (conn *trackedConn) CloseWrite() error {
	if cw, ok := conn.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (conn *trackedConn) Close() error {
	if !conn.closed.CompareAndSwap(false, true) {
		return nil
	}
	conn.pool.remove(conn)
	return conn.Conn.Close()
}

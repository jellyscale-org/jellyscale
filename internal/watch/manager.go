package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/db"
)

var (
	watchStateDesc = prometheus.NewDesc(
		"jellyscale_watch_state",
		"Current local filesystem watcher health per location: 1 for the active state, 0 for others.",
		[]string{"location", "state"}, nil,
	)
	watchDirectoriesDesc = prometheus.NewDesc(
		"jellyscale_watch_directories",
		"Number of active inotify directory watches held by this worker for a location.",
		[]string{"location"}, nil,
	)
	watchOverflowsDesc = prometheus.NewDesc(
		"jellyscale_watch_overflows_total",
		"Total inotify queue overflow (IN_Q_OVERFLOW) events observed for a location on this worker.",
		[]string{"location"}, nil,
	)
	watchRetriesDesc = prometheus.NewDesc(
		"jellyscale_watch_retries_total",
		"Total times this worker retried watching a location after ENOSPC, unmount, or watcher failure.",
		[]string{"location"}, nil,
	)
)

// Manager supervises local filesystem watchers for all declared films locations
// on one worker process while sharing a single Postgres advisory-lock session.
type Manager struct {
	Locations      []Location
	Locks          *db.SessionLocks
	Emit           func(ctx context.Context, hints []Hint) error
	OnReconcile    func(ctx context.Context, location string, reason string) error
	ScheduledScans bool
	Log            *slog.Logger
	LockPoll       time.Duration
	RetryInterval  time.Duration
	FlushWindow    time.Duration
	ProbeFS        func(path string) Capability
	NewWatcher     func(loc Location, autoMode bool) Watcher

	mu     sync.Mutex
	states map[string]*locState
}

type locState struct {
	status    Status
	overflows atomic.Int64
	retries   atomic.Int64
}

func watchLockName(location string) string {
	return "watch:" + location
}

func (m *Manager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func (m *Manager) lockPoll() time.Duration {
	if m.LockPoll > 0 {
		return m.LockPoll
	}
	return DefaultLockPoll
}

func (m *Manager) retryInterval() time.Duration {
	if m.RetryInterval > 0 {
		return m.RetryInterval
	}
	return DefaultRetryInterval
}

func (m *Manager) flushWindow() time.Duration {
	if m.FlushWindow > 0 {
		return m.FlushWindow
	}
	return DefaultFlushWindow
}

func (m *Manager) probe(path string) Capability {
	if m.ProbeFS != nil {
		return m.ProbeFS(path)
	}
	return ProbeFS(path)
}

func (m *Manager) makeWatcher(loc Location, autoMode bool) Watcher {
	if m.NewWatcher != nil {
		return m.NewWatcher(loc, autoMode)
	}
	return NewInotifyWatcher(loc.Name, loc.Path, autoMode, m.flushWindow(), m.log())
}

func (m *Manager) fallbackMode() string {
	if m.ScheduledScans {
		return EffectiveScheduledOnly
	}
	return EffectiveNone
}

func (m *Manager) fallbackPhrase() string {
	if m.ScheduledScans {
		return "scheduled scans"
	}
	return "requested scans or worker starts"
}

func (m *Manager) ensureState(loc Location) *locState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.states == nil {
		m.states = make(map[string]*locState)
	}
	if existing, ok := m.states[loc.Name]; ok {
		return existing
	}
	st := &locState{
		status: Status{
			Location:      loc.Name,
			Configured:    loc.EffectiveWatch(),
			EffectiveMode: m.fallbackMode(),
			Health:        HealthStandby,
		},
	}
	m.states[loc.Name] = st
	return st
}

func (m *Manager) setStatus(name, effectiveMode, health, reason string, watchCount int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[name]
	if !ok {
		return
	}
	st.status.EffectiveMode = effectiveMode
	st.status.Health = health
	st.status.Reason = reason
	st.status.WatchCount = watchCount
	st.status.Retries = st.retries.Load()
}

// Statuses returns a sorted snapshot of every managed location's watch status.
func (m *Manager) Statuses() []Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Status, 0, len(m.states))
	for _, st := range m.states {
		snap := st.status
		snap.Retries = st.retries.Load()
		out = append(out, snap)
	}
	slices.SortFunc(out, func(a, b Status) int {
		return strings.Compare(a.Location, b.Location)
	})
	return out
}

// Describe implements prometheus.Collector.
func (m *Manager) Describe(ch chan<- *prometheus.Desc) {
	ch <- watchStateDesc
	ch <- watchDirectoriesDesc
	ch <- watchOverflowsDesc
	ch <- watchRetriesDesc
}

// Collect implements prometheus.Collector.
func (m *Manager) Collect(ch chan<- prometheus.Metric) {
	m.mu.Lock()
	type snap struct {
		status    Status
		overflows int64
		retries   int64
	}
	snaps := make([]snap, 0, len(m.states))
	for _, st := range m.states {
		snaps = append(snaps, snap{
			status:    st.status,
			overflows: st.overflows.Load(),
			retries:   st.retries.Load(),
		})
	}
	m.mu.Unlock()

	for _, s := range snaps {
		for _, state := range allHealthStates {
			val := 0.0
			if state == s.status.Health {
				val = 1
			}
			ch <- prometheus.MustNewConstMetric(watchStateDesc, prometheus.GaugeValue, val, s.status.Location, state)
		}
		ch <- prometheus.MustNewConstMetric(watchDirectoriesDesc, prometheus.GaugeValue, float64(s.status.WatchCount), s.status.Location)
		ch <- prometheus.MustNewConstMetric(watchOverflowsDesc, prometheus.CounterValue, float64(s.overflows), s.status.Location)
		ch <- prometheus.MustNewConstMetric(watchRetriesDesc, prometheus.CounterValue, float64(s.retries), s.status.Location)
	}
}

// Run classifies each location, starts supervisors for watchable locations, and
// blocks until ctx ends and every watcher and lock has stopped cleanly.
func (m *Manager) Run(ctx context.Context) {
	var watchable []Location
	for _, loc := range m.Locations {
		m.ensureState(loc)
		configured := loc.EffectiveWatch()
		switch {
		case loc.Kind == "s3":
			reason := "object storage location cannot be watched locally"
			m.setStatus(loc.Name, m.fallbackMode(), HealthUnsupported, reason, 0)
			m.log().Info("local watching not enabled for location", "location", loc.Name, "mode", configured, "reason", reason, "fallback", m.fallbackPhrase())
		case configured == ModeOff:
			reason := "disabled by configuration"
			m.setStatus(loc.Name, m.fallbackMode(), HealthDisabled, reason, 0)
			m.log().Info("local watching disabled for location", "location", loc.Name, "reason", reason, "fallback", m.fallbackPhrase())
		case configured == ModeAuto:
			cap := m.probe(loc.Path)
			if !cap.Watchable {
				m.setStatus(loc.Name, m.fallbackMode(), HealthUnsupported, cap.Reason, 0)
				m.log().Info("local watching skipped for location", "location", loc.Name, "fstype", cap.FSType, "reason", cap.Reason, "fallback", m.fallbackPhrase())
				continue
			}
			watchable = append(watchable, loc)
		default:
			watchable = append(watchable, loc)
		}
	}

	if len(watchable) == 0 {
		<-ctx.Done()
		return
	}

	var wg sync.WaitGroup
	if m.Locks != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(m.lockPoll())
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := m.Locks.Check(ctx); err != nil && ctx.Err() == nil {
						m.log().Warn("watch lock session dropped; stopping active watchers until leadership is re-acquired", "error", err)
					}
				}
			}
		}()
	}

	for _, loc := range watchable {
		wg.Add(1)
		go func(loc Location) {
			defer wg.Done()
			m.supervise(ctx, loc)
		}(loc)
	}
	wg.Wait()
}

func (m *Manager) triggerReconcile(ctx context.Context, location, reason string) {
	if !m.ScheduledScans {
		m.log().Warn("missed filesystem events will not trigger a catch-up scan because scheduled scans are disabled; request a scan or restart a worker",
			"location", location, "reason", reason)
		return
	}
	if m.OnReconcile == nil {
		return
	}
	if err := m.OnReconcile(ctx, location, reason); err != nil && ctx.Err() == nil {
		m.log().Warn("queueing catch-up reconciliation hint failed", "location", location, "reason", reason, "error", err)
	}
}

func (m *Manager) supervise(ctx context.Context, loc Location) {
	st := m.ensureState(loc)
	lockName := watchLockName(loc.Name)
	autoMode := loc.EffectiveWatch() == ModeAuto
	loggedLockErr := false

	for ctx.Err() == nil {
		var lost <-chan struct{}
		if m.Locks != nil {
			var acquired bool
			var err error
			lost, acquired, err = m.Locks.Acquire(ctx, lockName)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if !loggedLockErr {
					m.log().Warn("acquiring watch lock failed; retrying", "location", loc.Name, "error", err)
					loggedLockErr = true
				}
				m.setStatus(loc.Name, m.fallbackMode(), HealthStandby, "waiting for lock database", 0)
				if !waitOrDone(ctx, nil, m.lockPoll()) {
					return
				}
				continue
			}
			loggedLockErr = false
			if !acquired {
				m.setStatus(loc.Name, m.fallbackMode(), HealthStandby, "watched by another worker", 0)
				if !waitOrDone(ctx, nil, m.lockPoll()) {
					return
				}
				continue
			}
		}

		// Leadership acquired (or single-worker mode with nil Locks): enqueue a
		// catch-up reconcile hint when scheduled scans are enabled.
		m.triggerReconcile(ctx, loc.Name, "leadership acquired")
		m.runWhileLeader(ctx, loc, st, autoMode, lost)

		if m.Locks != nil {
			m.Locks.Release(context.WithoutCancel(ctx), lockName)
		}
		if ctx.Err() != nil {
			return
		}
		m.setStatus(loc.Name, m.fallbackMode(), HealthStandby, "leadership lost; waiting to re-acquire", 0)
		if !waitOrDone(ctx, nil, m.lockPoll()) {
			return
		}
	}
}

func (m *Manager) runWhileLeader(ctx context.Context, loc Location, st *locState, autoMode bool, lost <-chan struct{}) {
	needsCatchUp := false
	for ctx.Err() == nil {
		watcher := m.makeWatcher(loc, autoMode)
		watchCtx, cancelWatch := context.WithCancel(ctx)
		var catchUpPending atomic.Bool
		catchUpPending.Store(needsCatchUp)
		needsCatchUp = false

		// Buffer reconcile triggers so kernel inotify draining never blocks on
		// Postgres writes during overflow bursts or restarts.
		reconcileCh := make(chan string, 1)
		queueReconcile := func(reason string) {
			select {
			case reconcileCh <- reason:
			default:
			}
		}

		hooks := Hooks{
			OnStatus: func(health, reason string, watchCount int) {
				if (health == HealthHealthy || health == HealthPartial) && catchUpPending.CompareAndSwap(true, false) {
					queueReconcile("watcher restarted after failure")
				}
				m.setStatus(loc.Name, EffectiveInotify, health, reason, watchCount)
			},
			OnOverflow: func() {
				st.overflows.Add(1)
				m.log().Warn("inotify event queue overflowed", "location", loc.Name, "fallback", m.fallbackPhrase())
				queueReconcile("inotify queue overflow")
			},
		}

		done := make(chan error, 1)
		go func() {
			done <- watcher.Run(watchCtx, m.Emit, hooks)
		}()

		var watchErr error
		var lostRole bool
	activeLoop:
		for {
			select {
			case reason := <-reconcileCh:
				m.triggerReconcile(watchCtx, loc.Name, reason)
			case <-ctx.Done():
				cancelWatch()
				<-done
				return
			case <-lost:
				lostRole = true
				cancelWatch()
				<-done
				m.log().Info("stopped watching location after leadership loss", "location", loc.Name)
				break activeLoop
			case watchErr = <-done:
				cancelWatch()
				break activeLoop
			}
		}
		if lostRole {
			return
		}
		if ctx.Err() != nil {
			return
		}
		// Drain any overflow queued just as the watcher exited.
		select {
		case reason := <-reconcileCh:
			m.triggerReconcile(ctx, loc.Name, reason)
		default:
		}
		if errors.Is(watchErr, ErrUnsupported) {
			m.setStatus(loc.Name, m.fallbackMode(), HealthUnsupported, watchErr.Error(), 0)
			m.log().Info("local watching unsupported for location", "location", loc.Name, "reason", watchErr.Error(), "fallback", m.fallbackPhrase())
			<-ctx.Done()
			return
		}
		st.retries.Add(1)
		needsCatchUp = true
		if errors.Is(watchErr, ErrWatchLimit) {
			reason := "inotify watch limit exhausted (ENOSPC); raise fs.inotify.max_user_watches"
			m.setStatus(loc.Name, m.fallbackMode(), HealthDegraded, reason, 0)
			m.log().Warn("inotify watch limit exhausted; tore down all watches for location",
				"location", loc.Name,
				"hint", "raise sysctl fs.inotify.max_user_watches on the host node or set watch = off",
				"fallback", m.fallbackPhrase(),
				"retry_in", m.retryInterval().String(),
			)
		} else {
			reason := fmt.Sprintf("watcher stopped: %s", watchErr)
			m.setStatus(loc.Name, m.fallbackMode(), HealthDegraded, reason, 0)
			m.log().Warn("local watcher stopped; will retry",
				"location", loc.Name,
				"error", watchErr,
				"fallback", m.fallbackPhrase(),
				"retry_in", m.retryInterval().String(),
			)
		}
		if !waitOrDone(ctx, lost, m.retryInterval()) {
			return
		}
		select {
		case <-lost:
			return
		default:
		}
	}
}

func waitOrDone(ctx context.Context, lost <-chan struct{}, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-lost:
		return false
	case <-timer.C:
		return true
	}
}

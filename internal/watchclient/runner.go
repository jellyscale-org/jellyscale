package watchclient

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/watch"
)

const (
	// DefaultMaxBacklog bounds distinct pending folder hints per location.
	DefaultMaxBacklog = 2000
	// DefaultHeartbeatInterval is how often heartbeats refresh per location.
	DefaultHeartbeatInterval = 30 * time.Second
	// DefaultWatchRetryInterval is how long a degraded watcher waits after ENOSPC
	// or a probe/watcher error before retrying.
	DefaultWatchRetryInterval = 10 * time.Minute
	// DefaultRetryBase is the initial backoff after a retryable HTTP failure.
	DefaultRetryBase = time.Second
	// DefaultRetryMax caps exponential backoff after repeated HTTP failures.
	DefaultRetryMax = time.Minute

	overflowCooldown = 2 * time.Second
	overflowPause    = time.Second
)

var (
	remoteWatchStates = []string{
		watch.HealthHealthy,
		watch.HealthDegraded,
		watch.HealthPartial,
		watch.HealthUnsupported,
	}

	remoteStateDesc = prometheus.NewDesc(
		"jellyscale_remote_watch_state",
		"Current remote filesystem watcher health per location: 1 for the active state, 0 for others.",
		[]string{"location", "state"}, nil,
	)
	remoteDirsDesc = prometheus.NewDesc(
		"jellyscale_remote_watch_directories",
		"Number of active inotify directory watches held by this remote watcher for a location.",
		[]string{"location"}, nil,
	)
	remoteBacklogDesc = prometheus.NewDesc(
		"jellyscale_remote_watch_backlog_folders",
		"Number of deduplicated folder hints queued for delivery or retry for a location.",
		[]string{"location"}, nil,
	)
	remoteHintsSentDesc = prometheus.NewDesc(
		"jellyscale_remote_watch_hints_sent_total",
		"Folder hints accepted by Jellyscale api from this remote watcher, by location.",
		[]string{"location"}, nil,
	)
	remoteHintsRetriedDesc = prometheus.NewDesc(
		"jellyscale_remote_watch_hints_retried_total",
		"Folder hint delivery attempts kept for retry after a transient failure, by location.",
		[]string{"location"}, nil,
	)
	remoteHintsDroppedDesc = prometheus.NewDesc(
		"jellyscale_remote_watch_hints_dropped_total",
		"Folder hints dropped by this remote watcher, by location and bounded reason.",
		[]string{"location", "reason"}, nil,
	)
	remoteOverflowsDesc = prometheus.NewDesc(
		"jellyscale_remote_watch_overflows_total",
		"Total inotify queue overflow (IN_Q_OVERFLOW) events observed by this remote watcher, by location.",
		[]string{"location"}, nil,
	)
	remoteRetriesDesc = prometheus.NewDesc(
		"jellyscale_remote_watch_retries_total",
		"Total times this remote watcher retried watching a location after ENOSPC, overflow, unmount, or failure.",
		[]string{"location"}, nil,
	)
	remoteRequestsDesc = prometheus.NewDesc(
		"jellyscale_remote_watch_requests_total",
		"HTTP requests completed by this remote watcher, by endpoint and bounded result.",
		[]string{"endpoint", "result"}, nil,
	)
)

// Mapping pairs a declared Jellyscale films location name with a local directory path.
type Mapping struct {
	Location string
	Path     string
}

// RunnerConfig configures a Runner supervising one or more mapped directories.
type RunnerConfig struct {
	Client            *Client
	Mappings          []Mapping
	MaxBacklog        int
	FlushWindow       time.Duration
	HeartbeatInterval time.Duration
	RetryInterval     time.Duration
	RetryBase         time.Duration
	RetryMax          time.Duration
	LogWindow         time.Duration
	Log               *slog.Logger
	Now               func() time.Time
	ProbeFS           func(path string) watch.Capability
	NewWatcher        func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher
}

// Runner watches mapped local directories and delivers hints, catch-ups, and
// periodic heartbeats to Jellyscale api. It also implements prometheus.Collector
// with strictly bounded labels (never titles, paths, or credentials).
type Runner struct {
	cfg    RunnerConfig
	log    *slog.Logger
	now    func() time.Time
	rlog   *rateLimitedLogger
	states map[string]*locationRunner

	reqMu       sync.Mutex
	reqCounters map[reqKey]*atomic.Int64
}

type reqKey struct{ endpoint, result string }

// NewRunner builds a Runner for cfg.Mappings.
func NewRunner(cfg RunnerConfig) *Runner {
	if cfg.MaxBacklog <= 0 {
		cfg.MaxBacklog = DefaultMaxBacklog
	}
	if cfg.FlushWindow <= 0 {
		cfg.FlushWindow = watch.DefaultFlushWindow
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = DefaultWatchRetryInterval
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = DefaultRetryBase
	}
	if cfg.RetryMax <= 0 {
		cfg.RetryMax = DefaultRetryMax
	}
	if cfg.RetryMax < cfg.RetryBase {
		cfg.RetryMax = cfg.RetryBase
	}
	logger := cfg.Log
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	states := make(map[string]*locationRunner, len(cfg.Mappings))
	for _, m := range cfg.Mappings {
		states[m.Location] = &locationRunner{
			location:     m.Location,
			path:         m.Path,
			maxBacklog:   cfg.MaxBacklog,
			backlog:      make(map[string]bool),
			health:       watch.HealthDegraded,
			reason:       "starting",
			wakeCh:       make(chan struct{}, 1),
			heartDirty:   false,
			dropCounters: map[string]*atomic.Int64{},
		}
	}
	return &Runner{
		cfg:         cfg,
		log:         logger,
		now:         nowFn,
		rlog:        newRateLimitedLogger(logger, cfg.LogWindow, nowFn),
		states:      states,
		reqCounters: make(map[reqKey]*atomic.Int64),
	}
}

func (r *Runner) probe(path string) watch.Capability {
	if r.cfg.ProbeFS != nil {
		return r.cfg.ProbeFS(path)
	}
	return watch.ProbeFS(path)
}

func (r *Runner) makeWatcher(location, root string) watch.Watcher {
	if r.cfg.NewWatcher != nil {
		return r.cfg.NewWatcher(location, root, true, r.cfg.FlushWindow, r.log)
	}
	return watch.NewInotifyWatcher(location, root, true, r.cfg.FlushWindow, r.log)
}

func (r *Runner) countRequest(endpoint, result string) {
	k := reqKey{endpoint: endpoint, result: result}
	r.reqMu.Lock()
	c := r.reqCounters[k]
	if c == nil {
		c = &atomic.Int64{}
		r.reqCounters[k] = c
	}
	r.reqMu.Unlock()
	c.Add(1)
}

// Describe implements prometheus.Collector.
func (r *Runner) Describe(ch chan<- *prometheus.Desc) {
	ch <- remoteStateDesc
	ch <- remoteDirsDesc
	ch <- remoteBacklogDesc
	ch <- remoteHintsSentDesc
	ch <- remoteHintsRetriedDesc
	ch <- remoteHintsDroppedDesc
	ch <- remoteOverflowsDesc
	ch <- remoteRetriesDesc
	ch <- remoteRequestsDesc
}

// Collect implements prometheus.Collector.
func (r *Runner) Collect(ch chan<- prometheus.Metric) {
	names := make([]string, 0, len(r.states))
	for name := range r.states {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		lr := r.states[name]
		lr.mu.Lock()
		health := lr.health
		watchCount := lr.watchCount
		backlogLen := len(lr.backlog)
		drops := make([]struct {
			reason string
			val    int64
		}, 0, len(lr.dropCounters))
		for reason, c := range lr.dropCounters {
			drops = append(drops, struct {
				reason string
				val    int64
			}{reason, c.Load()})
		}
		lr.mu.Unlock()

		for _, state := range remoteWatchStates {
			val := 0.0
			if state == health {
				val = 1
			}
			ch <- prometheus.MustNewConstMetric(remoteStateDesc, prometheus.GaugeValue, val, name, state)
		}
		ch <- prometheus.MustNewConstMetric(remoteDirsDesc, prometheus.GaugeValue, float64(watchCount), name)
		ch <- prometheus.MustNewConstMetric(remoteBacklogDesc, prometheus.GaugeValue, float64(backlogLen), name)
		ch <- prometheus.MustNewConstMetric(remoteHintsSentDesc, prometheus.CounterValue, float64(lr.hintsSent.Load()), name)
		ch <- prometheus.MustNewConstMetric(remoteHintsRetriedDesc, prometheus.CounterValue, float64(lr.hintsRetried.Load()), name)
		for _, d := range drops {
			ch <- prometheus.MustNewConstMetric(remoteHintsDroppedDesc, prometheus.CounterValue, float64(d.val), name, d.reason)
		}
		ch <- prometheus.MustNewConstMetric(remoteOverflowsDesc, prometheus.CounterValue, float64(lr.overflows.Load()), name)
		ch <- prometheus.MustNewConstMetric(remoteRetriesDesc, prometheus.CounterValue, float64(lr.retries.Load()), name)
	}

	r.reqMu.Lock()
	reqs := make([]struct {
		key reqKey
		val int64
	}, 0, len(r.reqCounters))
	for k, c := range r.reqCounters {
		reqs = append(reqs, struct {
			key reqKey
			val int64
		}{k, c.Load()})
	}
	r.reqMu.Unlock()
	for _, item := range reqs {
		ch <- prometheus.MustNewConstMetric(remoteRequestsDesc, prometheus.CounterValue, float64(item.val), item.key.endpoint, item.key.result)
	}
}

// Run starts watching and delivering for every mapped location until ctx ends,
// then stops all watchers cleanly before returning.
func (r *Runner) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, m := range r.cfg.Mappings {
		lr := r.states[m.Location]
		wg.Add(2)
		go func(lr *locationRunner) {
			defer wg.Done()
			r.supervise(ctx, lr)
		}(lr)
		go func(lr *locationRunner) {
			defer wg.Done()
			r.deliver(ctx, lr)
		}(lr)
	}
	wg.Wait()
}

type locationRunner struct {
	location   string
	path       string
	maxBacklog int

	mu           sync.Mutex
	backlog      map[string]bool
	health       string
	reason       string
	watchCount   int
	heartDirty   bool
	catchUp      string
	dropCounters map[string]*atomic.Int64

	hintsSent    atomic.Int64
	hintsRetried atomic.Int64
	overflows    atomic.Int64
	retries      atomic.Int64

	wakeCh chan struct{}
}

func (lr *locationRunner) wake() {
	select {
	case lr.wakeCh <- struct{}{}:
	default:
	}
}

func (lr *locationRunner) countDropLocked(reason string, n int) {
	if n <= 0 {
		return
	}
	c := lr.dropCounters[reason]
	if c == nil {
		c = &atomic.Int64{}
		lr.dropCounters[reason] = c
	}
	c.Add(int64(n))
}

func (lr *locationRunner) setStatus(health, reason string, watchCount int) {
	sanitized := sanitizeReason(reason)
	lr.mu.Lock()
	changed := lr.health != health || lr.reason != sanitized || lr.watchCount != watchCount || !lr.heartDirty
	lr.health = health
	lr.reason = sanitized
	lr.watchCount = watchCount
	if changed {
		lr.heartDirty = true
	}
	lr.mu.Unlock()
	if changed {
		lr.wake()
	}
}

func (lr *locationRunner) queueCatchUp(reason string) {
	sanitized := sanitizeReason(reason)
	lr.mu.Lock()
	if lr.catchUp == "" {
		lr.catchUp = sanitized
	}
	lr.mu.Unlock()
	lr.wake()
}

func (lr *locationRunner) enqueue(hints []watch.Hint) (overflowed bool, invalid int, dropped int) {
	lr.mu.Lock()
	for _, h := range hints {
		if !ValidateFolderPath(h.Folder) {
			invalid++
			continue
		}
		needsStability := h.NeedsStability || len(h.OpenFiles) > 0 || len(h.DescendantOpen) > 0
		if prev, exists := lr.backlog[h.Folder]; exists {
			lr.backlog[h.Folder] = prev || needsStability
			continue
		}
		if len(lr.backlog) >= lr.maxBacklog {
			dropped++
			overflowed = true
			continue
		}
		lr.backlog[h.Folder] = needsStability
	}
	lr.countDropLocked("invalid_path", invalid)
	lr.countDropLocked("backlog_overflow", dropped)
	if overflowed && lr.catchUp == "" {
		lr.catchUp = "hint backlog overflow"
	}
	lr.mu.Unlock()
	lr.wake()
	return overflowed, invalid, dropped
}

func (lr *locationRunner) restore(batch []WireHint) (overflowed bool, dropped int) {
	lr.mu.Lock()
	for _, h := range batch {
		if prev, exists := lr.backlog[h.Folder]; exists {
			lr.backlog[h.Folder] = prev || h.NeedsStability
			continue
		}
		if len(lr.backlog) >= lr.maxBacklog {
			dropped++
			overflowed = true
			continue
		}
		lr.backlog[h.Folder] = h.NeedsStability
	}
	lr.countDropLocked("backlog_overflow", dropped)
	if overflowed && lr.catchUp == "" {
		lr.catchUp = "hint backlog overflow"
	}
	lr.mu.Unlock()
	return overflowed, dropped
}

func (lr *locationRunner) takeBatch(limit int) []WireHint {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if len(lr.backlog) == 0 {
		return nil
	}
	folders := make([]string, 0, len(lr.backlog))
	for f := range lr.backlog {
		folders = append(folders, f)
	}
	slices.Sort(folders)
	if len(folders) > limit {
		folders = folders[:limit]
	}
	batch := make([]WireHint, len(folders))
	for i, f := range folders {
		batch[i] = WireHint{Folder: f, NeedsStability: lr.backlog[f]}
		delete(lr.backlog, f)
	}
	return batch
}

func (lr *locationRunner) dropRejected(n int) {
	lr.mu.Lock()
	lr.countDropLocked("rejected", n)
	lr.mu.Unlock()
}

func (r *Runner) supervise(ctx context.Context, lr *locationRunner) {
	catchUpReason := "watcher started"
	var lastOverflow time.Time

	for ctx.Err() == nil {
		cap := r.probe(lr.path)
		if !cap.Watchable {
			if cap.Retryable {
				lr.retries.Add(1)
				lr.setStatus(watch.HealthDegraded, cap.Reason, 0)
				r.log.Warn("probing watched directory failed; will retry",
					"location", lr.location, "reason", cap.Reason, "retry_in", r.cfg.RetryInterval.String())
				if !waitCtx(ctx, r.cfg.RetryInterval) {
					return
				}
				catchUpReason = "watcher restarted after probe failure"
				continue
			}
			lr.setStatus(watch.HealthUnsupported, cap.Reason, 0)
			r.log.Info("filesystem cannot be watched locally; reporting unsupported status",
				"location", lr.location, "fstype", cap.FSType, "reason", cap.Reason)
			<-ctx.Done()
			return
		}

		watcher := r.makeWatcher(lr.location, lr.path)
		var catchUpPending atomic.Bool
		catchUpPending.Store(true)
		pendingReason := catchUpReason

		hooks := watch.Hooks{
			OnStatus: func(health, reason string, watchCount int) {
				if (health == watch.HealthHealthy || health == watch.HealthPartial) && catchUpPending.CompareAndSwap(true, false) {
					lr.queueCatchUp(pendingReason)
				}
				lr.setStatus(health, reason, watchCount)
			},
			OnOverflow: func() {
				lr.overflows.Add(1)
				r.log.Warn("inotify event queue overflowed; rebuilding watch tree", "location", lr.location)
			},
		}
		emit := func(_ context.Context, hints []watch.Hint) error {
			overflowed, invalid, dropped := lr.enqueue(hints)
			if invalid > 0 {
				r.rlog.logf(slog.LevelWarn, lr.location+":invalid_path", "skipped folder hints with invalid path",
					"location", lr.location, "count", invalid)
			}
			if overflowed {
				r.rlog.logf(slog.LevelWarn, lr.location+":backlog_overflow", "hint backlog full; dropped excess hints and requested catch-up",
					"location", lr.location, "dropped", dropped, "max_backlog", r.cfg.MaxBacklog)
			}
			return nil
		}

		err := watcher.Run(ctx, emit, hooks)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, watch.ErrUnsupported) {
			lr.setStatus(watch.HealthUnsupported, err.Error(), 0)
			r.log.Info("local watching unsupported on this host", "location", lr.location, "reason", err.Error())
			<-ctx.Done()
			return
		}
		if errors.Is(err, watch.ErrOverflow) || errors.Is(err, watch.ErrMountChanged) {
			lr.retries.Add(1)
			if errors.Is(err, watch.ErrOverflow) {
				// Catch-up is queued after the rebuild walk finishes in OnStatus.
				catchUpReason = "inotify queue overflow"
			} else {
				catchUpReason = "mount changed"
				r.log.Warn("watched mount changed; rebuilding watch tree", "location", lr.location, "error", err)
			}
			if !lastOverflow.IsZero() && r.now().Sub(lastOverflow) < overflowCooldown {
				if !waitCtx(ctx, overflowPause) {
					return
				}
			}
			lastOverflow = r.now()
			continue
		}

		lr.retries.Add(1)
		if errors.Is(err, watch.ErrWatchLimit) {
			reason := "inotify watch limit exhausted (ENOSPC); raise fs.inotify.max_user_watches"
			lr.setStatus(watch.HealthDegraded, reason, 0)
			r.log.Warn("inotify watch limit exhausted; tore down all watches for location",
				"location", lr.location,
				"hint", "raise fs.inotify.max_user_watches (for example: sysctl -w fs.inotify.max_user_watches=524288 and persist under /etc/sysctl.d/)",
				"retry_in", r.cfg.RetryInterval.String(),
			)
			catchUpReason = "watcher restarted after ENOSPC"
		} else {
			reason := "watcher stopped"
			if err != nil {
				reason = sanitizeReason("watcher stopped: " + err.Error())
			}
			lr.setStatus(watch.HealthDegraded, reason, 0)
			r.log.Warn("local watcher stopped; will retry",
				"location", lr.location, "error", err, "retry_in", r.cfg.RetryInterval.String())
			catchUpReason = "watcher restarted after failure"
		}
		if !waitCtx(ctx, r.cfg.RetryInterval) {
			return
		}
	}
}

func (r *Runner) deliver(ctx context.Context, lr *locationRunner) {
	var (
		hintRetryAt   time.Time
		hintFailures  int
		catchRetryAt  time.Time
		catchFailures int
		heartRetryAt  time.Time
		heartFailures int
		lastHeartSent time.Time
		timer         *time.Timer
		timerCh       <-chan time.Time
	)
	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timerCh = nil
		}
	}
	defer stopTimer()

	for ctx.Err() == nil {
		now := r.now()

		// 1. Deliver pending catch-up request when not backing off.
		lr.mu.Lock()
		pendingCatchUp := lr.catchUp
		lr.mu.Unlock()
		if pendingCatchUp != "" && !now.Before(catchRetryAt) {
			resp, err := r.cfg.Client.SendCatchUp(ctx, lr.location, pendingCatchUp)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				r.countRequest("catch-up", "accepted")
				lr.mu.Lock()
				if lr.catchUp == pendingCatchUp {
					lr.catchUp = ""
				}
				lr.mu.Unlock()
				catchFailures = 0
				catchRetryAt = time.Time{}
				r.log.Info("remote catch-up requested", "location", lr.location, "reason", pendingCatchUp, "status", resp.Status, "scan_queued", resp.ScanQueued)
			} else if IsRetryable(err) {
				r.countRequest("catch-up", "retryable_error")
				catchFailures++
				delay := r.retryDelay(err, catchFailures)
				catchRetryAt = r.now().Add(delay)
				r.rlog.logf(slog.LevelWarn, lr.location+":catch-up:retry", "remote catch-up failed; will retry",
					"location", lr.location, "error", err, "retry_in", delay.Round(time.Second).String())
			} else {
				r.countRequest("catch-up", "refused")
				var apiErr *APIError
				if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode == http.StatusRequestEntityTooLarge || apiErr.StatusCode == http.StatusUnsupportedMediaType) {
					lr.mu.Lock()
					if lr.catchUp == pendingCatchUp {
						lr.catchUp = ""
					}
					lr.mu.Unlock()
					catchFailures = 0
					catchRetryAt = time.Time{}
				} else {
					catchRetryAt = r.now().Add(r.cfg.RetryMax)
				}
				r.logRefusal(lr.location, "catch-up", err)
			}
		}

		// 2. Deliver batched folder hints when not backing off.
		now = r.now()
		if !now.Before(hintRetryAt) {
			batch := lr.takeBatch(MaxHintsPerRequest)
			if len(batch) > 0 {
				accepted, err := r.cfg.Client.SendHints(ctx, lr.location, batch)
				if ctx.Err() != nil {
					return
				}
				if err == nil {
					r.countRequest("hints", "accepted")
					if accepted <= 0 {
						accepted = len(batch)
					}
					lr.hintsSent.Add(int64(accepted))
					hintFailures = 0
					hintRetryAt = time.Time{}
				} else if IsRetryable(err) {
					r.countRequest("hints", "retryable_error")
					lr.hintsRetried.Add(int64(len(batch)))
					overflowed, dropped := lr.restore(batch)
					if overflowed {
						r.rlog.logf(slog.LevelWarn, lr.location+":backlog_overflow", "hint backlog full; dropped excess hints and requested catch-up",
							"location", lr.location, "dropped", dropped, "max_backlog", r.cfg.MaxBacklog)
					}
					hintFailures++
					delay := r.retryDelay(err, hintFailures)
					hintRetryAt = r.now().Add(delay)
					r.rlog.logf(slog.LevelWarn, lr.location+":hints:retry", "delivering remote discovery hints failed; will retry",
						"location", lr.location, "count", len(batch), "error", err, "retry_in", delay.Round(time.Second).String())
				} else {
					r.countRequest("hints", "refused")
					r.logRefusal(lr.location, "hints", err)
					var apiErr *APIError
					if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode == http.StatusRequestEntityTooLarge || apiErr.StatusCode == http.StatusUnsupportedMediaType) {
						if apiErr.Index != nil && *apiErr.Index >= 0 && *apiErr.Index < len(batch) && len(batch) > 1 {
							idx := *apiErr.Index
							lr.dropRejected(1)
							rest := make([]WireHint, 0, len(batch)-1)
							rest = append(rest, batch[:idx]...)
							rest = append(rest, batch[idx+1:]...)
							lr.restore(rest)
							hintFailures = 0
							hintRetryAt = time.Time{}
						} else {
							lr.dropRejected(len(batch))
							hintFailures = 0
							hintRetryAt = time.Time{}
						}
					} else {
						// Auth (401/403), unknown location/disabled (404), or
						// version mismatch (409): keep bounded backlog and back
						// off to RetryMax so token rotation heals without a flood.
						lr.restore(batch)
						hintRetryAt = r.now().Add(r.cfg.RetryMax)
					}
				}
			}
		}

		// 3. Deliver periodic or changed health heartbeat when not backing off.
		now = r.now()
		lr.mu.Lock()
		heartDue := lr.heartDirty || (!lastHeartSent.IsZero() && now.Sub(lastHeartSent) >= r.cfg.HeartbeatInterval)
		health, reason, watchCount := lr.health, lr.reason, lr.watchCount
		lr.mu.Unlock()
		if heartDue && !now.Before(heartRetryAt) {
			err := r.cfg.Client.SendHeartbeat(ctx, lr.location, health, reason, watchCount)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				r.countRequest("heartbeat", "accepted")
				lr.mu.Lock()
				if lr.health == health && lr.reason == reason && lr.watchCount == watchCount {
					lr.heartDirty = false
				}
				lr.mu.Unlock()
				lastHeartSent = r.now()
				heartFailures = 0
				heartRetryAt = time.Time{}
			} else if IsRetryable(err) {
				r.countRequest("heartbeat", "retryable_error")
				heartFailures++
				delay := r.retryDelay(err, heartFailures)
				heartRetryAt = r.now().Add(delay)
				r.rlog.logf(slog.LevelWarn, lr.location+":heartbeat:retry", "sending remote watcher heartbeat failed; will retry",
					"location", lr.location, "error", err, "retry_in", delay.Round(time.Second).String())
			} else {
				r.countRequest("heartbeat", "refused")
				lr.mu.Lock()
				if lr.health == health && lr.reason == reason && lr.watchCount == watchCount {
					lr.heartDirty = false
				}
				lr.mu.Unlock()
				lastHeartSent = r.now()
				heartRetryAt = r.now().Add(r.cfg.RetryMax)
				r.logRefusal(lr.location, "heartbeat", err)
			}
		}

		// Compute next wakeup deadline without polling.
		now = r.now()
		var next time.Time
		consider := func(t time.Time) {
			if t.IsZero() {
				return
			}
			if next.IsZero() || t.Before(next) {
				next = t
			}
		}
		lr.mu.Lock()
		hasCatchUp := lr.catchUp != ""
		hasBacklog := len(lr.backlog) > 0
		dirtyHeart := lr.heartDirty
		lr.mu.Unlock()
		if hasCatchUp && catchRetryAt.After(now) {
			consider(catchRetryAt)
		}
		if hasBacklog && hintRetryAt.After(now) {
			consider(hintRetryAt)
		}
		if dirtyHeart && heartRetryAt.After(now) {
			consider(heartRetryAt)
		} else if !lastHeartSent.IsZero() {
			due := lastHeartSent.Add(r.cfg.HeartbeatInterval)
			if heartRetryAt.After(due) {
				due = heartRetryAt
			}
			if due.After(now) {
				consider(due)
			}
		}

		stopTimer()
		if !next.IsZero() {
			wait := next.Sub(now)
			if wait <= 0 {
				continue
			}
			timer = time.NewTimer(wait)
			timerCh = timer.C
		}

		// If work became immediately runnable after an earlier pass cleared a
		// batch or changed state, loop right away instead of waiting.
		if r.hasRunnableWork(lr, now, catchRetryAt, hintRetryAt, heartRetryAt, lastHeartSent) {
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-lr.wakeCh:
		case <-timerCh:
		}
	}
}

func (r *Runner) hasRunnableWork(lr *locationRunner, now, catchRetryAt, hintRetryAt, heartRetryAt, lastHeartSent time.Time) bool {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if lr.catchUp != "" && !now.Before(catchRetryAt) {
		return true
	}
	if len(lr.backlog) > 0 && !now.Before(hintRetryAt) {
		return true
	}
	heartDue := lr.heartDirty || (!lastHeartSent.IsZero() && now.Sub(lastHeartSent) >= r.cfg.HeartbeatInterval)
	return heartDue && !now.Before(heartRetryAt)
}

func (r *Runner) retryDelay(err error, failures int) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		if apiErr.RetryAfter > maxRetryAfter {
			return maxRetryAfter
		}
		return apiErr.RetryAfter
	}
	delay := r.cfg.RetryBase
	for i := 1; i < failures && delay < r.cfg.RetryMax; i++ {
		delay *= 2
	}
	if delay > r.cfg.RetryMax {
		return r.cfg.RetryMax
	}
	return delay
}

func (r *Runner) logRefusal(location, endpoint string, err error) {
	key := location + ":" + endpoint + ":refused:" + err.Error()
	r.rlog.logf(slog.LevelError, key, "remote discovery request refused",
		"location", location, "endpoint", endpoint, "error", err)
}

func waitCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

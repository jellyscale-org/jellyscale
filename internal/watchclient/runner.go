package watchclient

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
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
	recentHintWindow = 2 * time.Minute
	openFileExpiry   = 10 * time.Minute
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
			backlog:      make(map[string]backlogEntry),
			openQueue:    make(map[string][]string),
			recentHints:  make(map[string]time.Time),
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

type backlogEntry struct {
	needsStability bool
	openFiles      []string            // nil preserves existing open markers; non-nil is authoritative.
	descendantOpen map[string][]string // optional descendant open-file snapshots.
	heldSince      time.Time           // when first held back for a server without open-files support.
}

type locationRunner struct {
	location   string
	path       string
	maxBacklog int

	mu           sync.Mutex
	backlog      map[string]backlogEntry
	openQueue    map[string][]string
	recentHints  map[string]time.Time
	health       string
	reason       string
	watchCount   int
	heartDirty   bool
	catchUp      string
	catchUpGen   uint64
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

func (lr *locationRunner) setCatchUpOverflowLocked() {
	lr.catchUpGen++
	lr.catchUp = "hint backlog overflow"
}

func (lr *locationRunner) queueCatchUp(reason string) {
	sanitized := sanitizeReason(reason)
	lr.mu.Lock()
	lr.catchUpGen++
	lr.catchUp = sanitized
	lr.mu.Unlock()
	lr.wake()
}

func cloneStrings(src []string) []string {
	if src == nil {
		return nil
	}
	dst := make([]string, len(src))
	copy(dst, src)
	return dst
}

func cloneDescMap(src map[string][]string) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string][]string, len(src))
	for k, v := range src {
		dst[k] = cloneStrings(v)
	}
	return dst
}

func hasDescendantOpen(desc map[string][]string) bool {
	for _, files := range desc {
		if len(files) > 0 {
			return true
		}
	}
	return false
}

func validOpenBasename(name string) bool {
	if name == "" || len(name) > MaxOpenFileNameBytes {
		return false
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == 0xfffd {
			return false
		}
	}
	return true
}

func sanitizeOpenPayload(openFiles []string, desc map[string][]string) ([]string, map[string][]string, bool) {
	if openFiles != nil {
		if len(openFiles) > MaxOpenFilesPerHint {
			return nil, nil, true
		}
		for _, n := range openFiles {
			if !validOpenBasename(n) {
				return nil, nil, true
			}
		}
	}
	if len(desc) > MaxDescendantFoldersPerHint {
		return nil, nil, true
	}
	totalDesc := 0
	for sub, files := range desc {
		if !ValidateFolderPath(sub) || len(files) > MaxOpenFilesPerHint {
			return nil, nil, true
		}
		for _, n := range files {
			if !validOpenBasename(n) {
				return nil, nil, true
			}
		}
		totalDesc += len(files)
		if totalDesc > MaxOpenFilesPerHint {
			return nil, nil, true
		}
	}
	return cloneStrings(openFiles), cloneDescMap(desc), false
}

func (lr *locationRunner) pruneRecentLocked(now time.Time) {
	for folder, seen := range lr.recentHints {
		if now.Sub(seen) > recentHintWindow {
			delete(lr.recentHints, folder)
		}
	}
}

func (lr *locationRunner) recordRecentLocked(folder string, now time.Time) {
	lr.pruneRecentLocked(now)
	if _, exists := lr.recentHints[folder]; !exists && len(lr.recentHints) >= lr.maxBacklog {
		var oldestFolder string
		var oldestTime time.Time
		for f, t := range lr.recentHints {
			if oldestTime.IsZero() || t.Before(oldestTime) {
				oldestFolder = f
				oldestTime = t
			}
		}
		if oldestTime.IsZero() {
			return
		}
		delete(lr.recentHints, oldestFolder)
	}
	lr.recentHints[folder] = now
}

func (lr *locationRunner) isRecentlyHintedLocked(folder string, now time.Time) bool {
	lr.pruneRecentLocked(now)
	if _, ok := lr.recentHints[folder]; ok {
		return true
	}
	if _, ok := lr.recentHints[""]; ok {
		return true
	}
	cur := folder
	for {
		idx := strings.LastIndexByte(cur, '/')
		if idx < 0 {
			return false
		}
		cur = cur[:idx]
		if _, ok := lr.recentHints[cur]; ok {
			return true
		}
	}
}

func (lr *locationRunner) enqueueOpenFiles(updates []watch.Hint, now time.Time) (overflowed bool, dropped int) {
	lr.mu.Lock()
	wake := false
	for _, u := range updates {
		if !ValidateFolderPath(u.Folder) {
			continue
		}
		openCopy, _, fallback := sanitizeOpenPayload(u.OpenFiles, nil)
		if fallback {
			// Exceeded wire open-file bounds: promote to stability check.
			if entry, inBacklog := lr.backlog[u.Folder]; inBacklog {
				entry.needsStability = true
				entry.openFiles = nil
				lr.backlog[u.Folder] = entry
				wake = true
				continue
			}
			if lr.isRecentlyHintedLocked(u.Folder, now) {
				if len(lr.backlog) >= lr.maxBacklog {
					dropped++
					overflowed = true
					continue
				}
				lr.backlog[u.Folder] = backlogEntry{needsStability: true}
				wake = true
			}
			continue
		}
		if openCopy == nil {
			openCopy = []string{}
		}
		if entry, inBacklog := lr.backlog[u.Folder]; inBacklog {
			entry.openFiles = openCopy
			if len(openCopy) > 0 && entry.heldSince.IsZero() {
				entry.heldSince = now
			} else if len(openCopy) == 0 && !hasDescendantOpen(entry.descendantOpen) {
				entry.heldSince = time.Time{}
			}
			lr.backlog[u.Folder] = entry
			wake = true
			continue
		}
		if !lr.isRecentlyHintedLocked(u.Folder, now) {
			continue
		}
		if _, exists := lr.openQueue[u.Folder]; !exists && len(lr.openQueue) >= lr.maxBacklog {
			dropped++
			overflowed = true
			continue
		}
		lr.openQueue[u.Folder] = openCopy
		wake = true
	}
	lr.countDropLocked("backlog_overflow", dropped)
	if overflowed {
		lr.setCatchUpOverflowLocked()
	}
	lr.mu.Unlock()
	if wake || overflowed {
		lr.wake()
	}
	return overflowed, dropped
}

func (lr *locationRunner) enqueue(hints []watch.Hint, now time.Time) (overflowed bool, invalid int, dropped int) {
	lr.mu.Lock()
	for _, h := range hints {
		if !ValidateFolderPath(h.Folder) {
			invalid++
			continue
		}
		openFiles, descOpen, fallback := sanitizeOpenPayload(h.OpenFiles, h.DescendantOpen)
		needsStability := h.NeedsStability || fallback
		if prev, exists := lr.backlog[h.Folder]; exists {
			prev.needsStability = prev.needsStability || needsStability
			if openFiles != nil {
				prev.openFiles = openFiles
			} else if fallback {
				prev.openFiles = nil
			}
			if descOpen != nil {
				prev.descendantOpen = descOpen
			} else if h.OpenFiles != nil && len(h.DescendantOpen) == 0 {
				prev.descendantOpen = nil
			}
			if len(prev.openFiles) > 0 || hasDescendantOpen(prev.descendantOpen) {
				if prev.heldSince.IsZero() {
					prev.heldSince = now
				}
			} else {
				prev.heldSince = time.Time{}
			}
			lr.backlog[h.Folder] = prev
			delete(lr.openQueue, h.Folder)
			continue
		}
		if len(lr.backlog) >= lr.maxBacklog {
			dropped++
			overflowed = true
			continue
		}
		entry := backlogEntry{
			needsStability: needsStability,
			openFiles:      openFiles,
			descendantOpen: descOpen,
		}
		if len(openFiles) > 0 || hasDescendantOpen(descOpen) {
			entry.heldSince = now
		}
		lr.backlog[h.Folder] = entry
		delete(lr.openQueue, h.Folder)
	}
	lr.countDropLocked("invalid_path", invalid)
	lr.countDropLocked("backlog_overflow", dropped)
	if overflowed {
		lr.setCatchUpOverflowLocked()
	}
	lr.mu.Unlock()
	lr.wake()
	return overflowed, invalid, dropped
}

func (lr *locationRunner) restore(batch []WireHint, now time.Time) (overflowed bool, dropped int) {
	lr.mu.Lock()
	for _, h := range batch {
		if h.OpenOnly {
			if h.OpenFiles == nil {
				continue
			}
			if _, exists := lr.openQueue[h.Folder]; exists {
				continue
			}
			if len(lr.openQueue) >= lr.maxBacklog {
				dropped++
				overflowed = true
				continue
			}
			lr.openQueue[h.Folder] = cloneStrings(*h.OpenFiles)
			continue
		}
		var openFiles []string
		if h.OpenFiles != nil {
			openFiles = cloneStrings(*h.OpenFiles)
		}
		descOpen := cloneDescMap(h.DescendantOpen)
		if prev, exists := lr.backlog[h.Folder]; exists {
			prev.needsStability = prev.needsStability || h.NeedsStability
			// Keep newer open-file state if one arrived while the batch was in flight.
			if prev.openFiles == nil && openFiles != nil {
				prev.openFiles = openFiles
			}
			if prev.descendantOpen == nil && descOpen != nil {
				prev.descendantOpen = descOpen
			}
			lr.backlog[h.Folder] = prev
			continue
		}
		if len(lr.backlog) >= lr.maxBacklog {
			dropped++
			overflowed = true
			continue
		}
		entry := backlogEntry{
			needsStability: h.NeedsStability,
			openFiles:      openFiles,
			descendantOpen: descOpen,
		}
		if len(openFiles) > 0 || hasDescendantOpen(descOpen) {
			entry.heldSince = now
		}
		lr.backlog[h.Folder] = entry
	}
	lr.countDropLocked("backlog_overflow", dropped)
	if overflowed {
		lr.setCatchUpOverflowLocked()
	}
	lr.mu.Unlock()
	return overflowed, dropped
}

func (lr *locationRunner) takeOpenBatch(limit, maxBytes int, supportsOpenFiles bool, now time.Time) []WireHint {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if len(lr.openQueue) == 0 {
		return nil
	}
	folders := make([]string, 0, len(lr.openQueue))
	for f := range lr.openQueue {
		folders = append(folders, f)
	}
	slices.Sort(folders)

	totalBytes := hintsHeaderSize(lr.location)
	var batch []WireHint
	for _, f := range folders {
		if len(batch) >= limit {
			break
		}
		files := lr.openQueue[f]
		var candidate WireHint
		if supportsOpenFiles {
			filesCopy := cloneStrings(files)
			candidate = WireHint{
				Folder:    f,
				OpenOnly:  true,
				OpenFiles: &filesCopy,
			}
		} else {
			if len(files) == 0 {
				delete(lr.openQueue, f)
				continue
			}
			// Legacy server without open-files support: fall back to stability check.
			candidate = WireHint{
				Folder:         f,
				NeedsStability: true,
			}
		}
		size := wireHintJSONSize(candidate)
		if len(batch) > 0 {
			size++
		}
		if len(batch) > 0 && totalBytes+size > maxBytes {
			break
		}
		totalBytes += size
		batch = append(batch, candidate)
		delete(lr.openQueue, f)
		if !supportsOpenFiles {
			lr.recordRecentLocked(f, now)
		}
	}
	return batch
}

func (lr *locationRunner) takeBatch(limit, maxBytes int, supportsOpenFiles bool, now time.Time) (batch []WireHint, nextHoldExpiry time.Time) {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if len(lr.backlog) == 0 {
		return nil, time.Time{}
	}
	folders := make([]string, 0, len(lr.backlog))
	for f := range lr.backlog {
		folders = append(folders, f)
	}
	slices.Sort(folders)

	totalBytes := hintsHeaderSize(lr.location)
	for _, f := range folders {
		if len(batch) >= limit {
			break
		}
		entry := lr.backlog[f]
		hasOpen := len(entry.openFiles) > 0 || hasDescendantOpen(entry.descendantOpen)
		if !supportsOpenFiles && hasOpen {
			if entry.heldSince.IsZero() {
				entry.heldSince = now
				lr.backlog[f] = entry
			}
			expiry := entry.heldSince.Add(openFileExpiry)
			if now.Before(expiry) {
				if nextHoldExpiry.IsZero() || expiry.Before(nextHoldExpiry) {
					nextHoldExpiry = expiry
				}
				continue
			}
		}
		candidate := WireHint{
			Folder:         f,
			NeedsStability: entry.needsStability || (!supportsOpenFiles && hasOpen),
		}
		if supportsOpenFiles {
			if entry.openFiles != nil {
				of := cloneStrings(entry.openFiles)
				candidate.OpenFiles = &of
			}
			if len(entry.descendantOpen) > 0 {
				candidate.DescendantOpen = cloneDescMap(entry.descendantOpen)
			}
		}
		size := wireHintJSONSize(candidate)
		if len(batch) > 0 {
			size++
		}
		if len(batch) > 0 && totalBytes+size > maxBytes {
			break
		}
		totalBytes += size
		batch = append(batch, candidate)
		delete(lr.backlog, f)
		lr.recordRecentLocked(f, now)
	}
	return batch, nextHoldExpiry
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
			OnBatchOverflow: func() {
				lr.overflows.Add(1)
				r.rlog.logf(slog.LevelWarn, lr.location+":batch_overflow", "watcher batch limit reached; dropped pending hints and requested catch-up",
					"location", lr.location)
				lr.queueCatchUp("watcher batch overflow")
			},
			OnOpenFiles: func(_ context.Context, updates []watch.Hint) error {
				overflowed, dropped := lr.enqueueOpenFiles(updates, r.now())
				if overflowed {
					r.rlog.logf(slog.LevelWarn, lr.location+":backlog_overflow", "hint backlog full; dropped excess hints and requested catch-up",
						"location", lr.location, "dropped", dropped, "max_backlog", r.cfg.MaxBacklog)
				}
				return nil
			},
		}
		emit := func(_ context.Context, hints []watch.Hint) error {
			overflowed, invalid, dropped := lr.enqueue(hints, r.now())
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

func (r *Runner) restoreAndWarn(lr *locationRunner, batch []WireHint) {
	if overflowed, dropped := lr.restore(batch, r.now()); overflowed {
		r.rlog.logf(slog.LevelWarn, lr.location+":backlog_overflow", "hint backlog full; dropped excess hints and requested catch-up",
			"location", lr.location, "dropped", dropped, "max_backlog", r.cfg.MaxBacklog)
	}
}

func (r *Runner) deliver(ctx context.Context, lr *locationRunner) {
	var (
		hintRetryAt    time.Time
		hintFailures   int
		hintMaxItems   = MaxHintsPerRequest
		hintMaxBytes   = MaxHintsBodyBytes
		catchRetryAt   time.Time
		catchFailures  int
		heartRetryAt   time.Time
		heartFailures  int
		lastHeartSent  time.Time
		nextHoldExpiry time.Time
		timer          *time.Timer
		timerCh        <-chan time.Time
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
		pendingGen := lr.catchUpGen
		lr.mu.Unlock()
		if pendingCatchUp != "" && !now.Before(catchRetryAt) {
			resp, err := r.cfg.Client.SendCatchUp(ctx, lr.location, pendingCatchUp)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				r.countRequest("catch-up", "accepted")
				lr.mu.Lock()
				if lr.catchUpGen == pendingGen {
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
					if lr.catchUpGen == pendingGen {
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

		// 2. Deliver open-file updates first (so newly opened writers in
		// recently hinted folders suppress inspection before settle elapses),
		// then batched folder hints, bounded by both item count and JSON bytes.
		now = r.now()
		nextHoldExpiry = time.Time{}
		if !now.Before(hintRetryAt) {
			supportsOpen := r.cfg.Client.SupportsOpenFiles()
			isOpenBatch := false
			batch := lr.takeOpenBatch(hintMaxItems, hintMaxBytes, supportsOpen, now)
			if len(batch) > 0 {
				isOpenBatch = true
			} else {
				batch, nextHoldExpiry = lr.takeBatch(hintMaxItems, hintMaxBytes, supportsOpen, now)
			}
			if len(batch) > 0 {
				accepted, err := r.cfg.Client.SendHints(ctx, lr.location, batch)
				if ctx.Err() != nil {
					return
				}
				if err == nil {
					r.countRequest("hints", "accepted")
					if !isOpenBatch {
						if accepted <= 0 {
							accepted = len(batch)
						}
						lr.hintsSent.Add(int64(accepted))
					}
					hintFailures = 0
					hintRetryAt = time.Time{}
					hintMaxItems = MaxHintsPerRequest
				} else if IsRetryable(err) {
					r.countRequest("hints", "retryable_error")
					if !isOpenBatch {
						lr.hintsRetried.Add(int64(len(batch)))
					}
					r.restoreAndWarn(lr, batch)
					hintFailures++
					delay := r.retryDelay(err, hintFailures)
					hintRetryAt = r.now().Add(delay)
					r.rlog.logf(slog.LevelWarn, lr.location+":hints:retry", "delivering remote discovery hints failed; will retry",
						"location", lr.location, "count", len(batch), "error", err, "retry_in", delay.Round(time.Second).String())
				} else {
					r.countRequest("hints", "refused")
					r.logRefusal(lr.location, "hints", err)
					var apiErr *APIError
					switch {
					case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusRequestEntityTooLarge:
						if len(batch) > 1 {
							hintMaxItems = max(1, len(batch)/2)
							if apiErr.Reason != "too-many-hints" {
								curBytes := HintsPayloadSize(lr.location, batch)
								if curBytes > 1 && curBytes-1 < hintMaxBytes {
									hintMaxBytes = curBytes - 1
								}
							}
							r.restoreAndWarn(lr, batch)
							hintRetryAt = time.Time{}
							nextHoldExpiry = time.Time{}
						} else {
							if !isOpenBatch {
								lr.dropRejected(1)
							}
							lr.queueCatchUp("hint rejected as too large")
							hintMaxItems = MaxHintsPerRequest
							hintFailures = 0
							hintRetryAt = time.Time{}
						}
					case errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode == http.StatusUnsupportedMediaType):
						if apiErr.Index != nil && *apiErr.Index >= 0 && *apiErr.Index < len(batch) && len(batch) > 1 {
							idx := *apiErr.Index
							if !isOpenBatch {
								lr.dropRejected(1)
							}
							rest := make([]WireHint, 0, len(batch)-1)
							rest = append(rest, batch[:idx]...)
							rest = append(rest, batch[idx+1:]...)
							r.restoreAndWarn(lr, rest)
							hintFailures = 0
							hintRetryAt = time.Time{}
							nextHoldExpiry = time.Time{}
						} else {
							if !isOpenBatch {
								lr.dropRejected(len(batch))
							}
							hintFailures = 0
							hintRetryAt = time.Time{}
						}
					default:
						// Auth (401/403), unknown location/disabled (404), or
						// version mismatch (409): keep bounded backlog and back
						// off to RetryMax so token rotation heals without a flood.
						r.restoreAndWarn(lr, batch)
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
		hasBacklog := len(lr.backlog) > 0 || len(lr.openQueue) > 0
		dirtyHeart := lr.heartDirty
		lr.mu.Unlock()
		if hasCatchUp && catchRetryAt.After(now) {
			consider(catchRetryAt)
		}
		if hasBacklog && hintRetryAt.After(now) {
			consider(hintRetryAt)
		}
		if !nextHoldExpiry.IsZero() && nextHoldExpiry.After(now) {
			consider(nextHoldExpiry)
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
		if r.hasRunnableWork(lr, now, catchRetryAt, hintRetryAt, heartRetryAt, lastHeartSent, nextHoldExpiry) {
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

func (r *Runner) hasRunnableWork(lr *locationRunner, now, catchRetryAt, hintRetryAt, heartRetryAt, lastHeartSent, nextHoldExpiry time.Time) bool {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if lr.catchUp != "" && !now.Before(catchRetryAt) {
		return true
	}
	if !now.Before(hintRetryAt) {
		if len(lr.openQueue) > 0 {
			return true
		}
		if len(lr.backlog) > 0 && nextHoldExpiry.IsZero() {
			return true
		}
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

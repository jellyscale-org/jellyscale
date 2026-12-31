// Package watch monitors locally watchable POSIX library folders and emits
// coalesced discovery hints without acting as an authority on file state.
package watch

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"jellyscale/internal/store"
)

// Configured watch modes for a films location.
const (
	ModeAuto = "auto"
	ModeOn   = "on"
	ModeOff  = "off"
)

// Effective discovery modes reported in Status.
const (
	EffectiveInotify       = "inotify"
	EffectiveScheduledOnly = "scheduled-only"
	EffectiveNone          = "none"
)

// Watcher health states (bounded vocabulary shared with Prometheus metrics).
const (
	HealthHealthy     = "healthy"
	HealthDegraded    = "degraded"
	HealthPartial     = "partial"
	HealthUnsupported = "unsupported"
	HealthDisabled    = "disabled"
	HealthStandby     = "standby"
)

var allEffectiveModes = []string{
	EffectiveInotify,
	EffectiveScheduledOnly,
	EffectiveNone,
}

var allHealthStates = []string{
	HealthHealthy,
	HealthDegraded,
	HealthPartial,
	HealthUnsupported,
	HealthDisabled,
	HealthStandby,
}

// Defaults for watcher scheduling and coalescing.
const (
	DefaultFlushWindow       = 500 * time.Millisecond
	DefaultLockPoll          = 2 * time.Second
	DefaultRetryInterval     = 10 * time.Minute
	DefaultHeartbeatInterval = 30 * time.Second
	maxBatchFolders          = 10000
)

// Sentinel errors returned by Watcher implementations.
var (
	ErrWatchLimit   = errors.New("inotify watch limit exhausted (ENOSPC)")
	ErrOverflow     = errors.New("inotify event queue overflowed")
	ErrMountChanged = errors.New("watched mount device changed or nested mount unmounted")
	ErrUnsupported  = errors.New("local filesystem watching is not supported on this platform")
	ErrUnmounted    = errors.New("watched root was unmounted")
	ErrRootGone     = errors.New("watched root was moved or deleted")
)

// Hint is an untrusted discovery hint emitted by a watcher for a location.
type Hint struct {
	Location       string
	Folder         string
	NeedsStability bool
	OpenFiles      []string            // Non-nil authoritative list of open 1-link basenames directly in Folder.
	DescendantOpen map[string][]string // Descendant folder -> open 1-link basenames (for recursive parent inspections).
}

// Capability describes the statfs(2) local-watching heuristic for a path.
type Capability struct {
	Watchable bool
	Retryable bool // True when probing failed transiently (e.g. missing/unmounted root).
	FSType    string
	Magic     uint64
	Reason    string
}

// Location describes a films location managed by Manager.
type Location struct {
	Name  string
	Kind  string // "disk" or "s3"
	Path  string // absolute path for disk locations
	Watch string // "auto" (default when empty), "on", or "off"
}

// EffectiveWatch returns the configured watch mode, defaulting empty to auto.
func (loc Location) EffectiveWatch() string {
	if loc.Watch == "" {
		return ModeAuto
	}
	return loc.Watch
}

// Status is a snapshot of one location's watching state, suitable for metrics
// and operator CLI status views.
type Status struct {
	Owner         string
	Location      string
	Configured    string
	EffectiveMode string
	Health        string
	Reason        string
	WatchCount    int
	Retries       int64
	IsLeader      bool
	MissedEvents  bool
	MissedReason  string
}

// Hooks receives watcher lifecycle and health updates.
type Hooks struct {
	OnStatus        func(health, reason string, watchCount int)
	OnOverflow      func()
	OnBatchOverflow func() // Called when the in-process batcher drops hints at maxBatchFolders without returning ErrOverflow.
	OnOpenFiles     func(ctx context.Context, hints []Hint) error
}

// Watcher monitors one location's root directory until ctx ends.
type Watcher interface {
	Run(ctx context.Context, emit func(context.Context, []Hint) error, hooks Hooks) error
}

var partialSuffixes = []string{
	".part",
	".partial~",
	".tmp",
	".!qB",
	".crdownload",
}

// IgnoreName reports whether a single directory entry name should be ignored by
// the watcher (dot-files, temp upload files, and partial-download suffixes).
func IgnoreName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, ".put-") || store.InSystemFolder(name) {
		return true
	}
	for _, suffix := range partialSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// IgnorePath reports whether any component of a relative slash-separated path
// is ignored (for example dot-directories).
func IgnorePath(rel string) bool {
	if rel == "" {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if IgnoreName(part) {
			return true
		}
	}
	return false
}

func joinRel(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

// batcher coalesces raw filesystem events into batched folder hints without
// blocking the kernel event drain loop. Tracking create-only files per folder
// lets an IN_CREATE followed by IN_CLOSE_WRITE in the same flush window emit
// needs_stability = false while keeping create-only hard links or ongoing
// copies at needs_stability = true.
type batcher struct {
	location   string
	onOverflow func()

	mu            sync.Mutex
	dirty         map[string]bool // true when explicit stability=true was requested for the folder itself
	pendingCreate map[string]map[string]struct{}
	openFiles     map[string]map[string]struct{} // open 1-link basenames per folder until close/delete/move
	openDirty     map[string]struct{}            // folders whose openFiles changed since last open-only flush
}

func newBatcher(location string, onOverflow func()) *batcher {
	return &batcher{
		location:      location,
		onOverflow:    onOverflow,
		dirty:         make(map[string]bool),
		pendingCreate: make(map[string]map[string]struct{}),
		openFiles:     make(map[string]map[string]struct{}),
		openDirty:     make(map[string]struct{}),
	}
}

func (b *batcher) checkCapLocked() bool {
	if len(b.dirty) >= maxBatchFolders {
		clear(b.dirty)
		clear(b.pendingCreate)
		clear(b.openFiles)
		clear(b.openDirty)
		return true
	}
	return false
}

func (b *batcher) addOpenFile(folder, name string) {
	b.mu.Lock()
	if b.openFiles[folder] == nil {
		b.openFiles[folder] = make(map[string]struct{})
	}
	b.openFiles[folder][name] = struct{}{}
	b.openDirty[folder] = struct{}{}
	b.mu.Unlock()
}

func (b *batcher) removeOpenFileLocked(folder, name string) {
	if set := b.openFiles[folder]; set != nil {
		delete(set, name)
		if len(set) == 0 {
			delete(b.openFiles, folder)
		}
		b.openDirty[folder] = struct{}{}
	}
}

func (b *batcher) removeOpenSubtree(prefix string) {
	b.mu.Lock()
	for folder := range b.openFiles {
		if folder == prefix || (prefix != "" && strings.HasPrefix(folder, prefix+"/")) {
			delete(b.openFiles, folder)
			delete(b.openDirty, folder)
		}
	}
	b.mu.Unlock()
}

func (b *batcher) addDir(folder string, needsStability bool) {
	b.mu.Lock()
	overflow := false
	if _, exists := b.dirty[folder]; !exists {
		overflow = b.checkCapLocked()
	}
	if !overflow {
		b.dirty[folder] = b.dirty[folder] || needsStability
	}
	b.mu.Unlock()
	if overflow && b.onOverflow != nil {
		b.onOverflow()
	}
}

func (b *batcher) addFileCreate(folder, name string) {
	b.mu.Lock()
	overflow := false
	if _, exists := b.dirty[folder]; !exists {
		overflow = b.checkCapLocked()
	}
	if !overflow {
		b.dirty[folder] = b.dirty[folder]
		if b.pendingCreate[folder] == nil {
			b.pendingCreate[folder] = make(map[string]struct{})
		}
		b.pendingCreate[folder][name] = struct{}{}
	}
	b.mu.Unlock()
	if overflow && b.onOverflow != nil {
		b.onOverflow()
	}
}

func (b *batcher) addFileReady(folder, name string) {
	b.mu.Lock()
	overflow := false
	if _, exists := b.dirty[folder]; !exists {
		overflow = b.checkCapLocked()
	}
	if !overflow {
		b.dirty[folder] = b.dirty[folder]
		if set := b.pendingCreate[folder]; set != nil {
			delete(set, name)
			if len(set) == 0 {
				delete(b.pendingCreate, folder)
			}
		}
		b.removeOpenFileLocked(folder, name)
	}
	b.mu.Unlock()
	if overflow && b.onOverflow != nil {
		b.onOverflow()
	}
}

func (b *batcher) removeFilePending(folder, name string) {
	b.mu.Lock()
	if set := b.pendingCreate[folder]; set != nil {
		delete(set, name)
		if len(set) == 0 {
			delete(b.pendingCreate, folder)
		}
	}
	b.removeOpenFileLocked(folder, name)
	b.mu.Unlock()
}

func (b *batcher) drain() []Hint {
	b.mu.Lock()
	if len(b.dirty) == 0 {
		b.mu.Unlock()
		return nil
	}
	hints := make([]Hint, 0, len(b.dirty))
	for folder, forceStable := range b.dirty {
		needsStability := forceStable || len(b.pendingCreate[folder]) > 0
		openList := make([]string, 0, len(b.openFiles[folder]))
		for name := range b.openFiles[folder] {
			openList = append(openList, name)
		}
		slices.Sort(openList)
		var descOpen map[string][]string
		scopeRoot := openScopeRoot(folder)
		if scopeRoot != "" {
			prefix := scopeRoot + "/"
			for sub, set := range b.openFiles {
				if sub == folder || len(set) == 0 {
					continue
				}
				if sub != scopeRoot && !strings.HasPrefix(sub, prefix) {
					continue
				}
				if descOpen == nil {
					descOpen = make(map[string][]string)
				}
				list := make([]string, 0, len(set))
				for name := range set {
					list = append(list, name)
				}
				slices.Sort(list)
				descOpen[sub] = list
			}
		}
		hints = append(hints, Hint{
			Location:       b.location,
			Folder:         folder,
			NeedsStability: needsStability,
			OpenFiles:      openList,
			DescendantOpen: descOpen,
		})
	}
	clear(b.dirty)
	clear(b.pendingCreate)
	b.mu.Unlock()
	slices.SortFunc(hints, func(a, b Hint) int {
		return strings.Compare(a.Folder, b.Folder)
	})
	return hints
}

var foldedSubfolders = []string{
	"extras", "featurettes", "trailers", "samples", "sample",
	"behind the scenes", "deleted scenes", "interviews",
}

// openScopeRoot mirrors collection's folder normalization for disc and extras
// subfolders so a closing file inside Film/Extras carries open-file markers
// from its parent title folder Film/ when Film has no prior hint row.
func openScopeRoot(folder string) string {
	if folder == "" {
		return ""
	}
	parts := strings.Split(folder, "/")
	for i, part := range parts {
		lower := strings.ToLower(strings.TrimSpace(part))
		if lower == "bdmv" || lower == "video_ts" {
			if i == 0 {
				return ""
			}
			return path.Join(parts[:i]...)
		}
	}
	for i := 1; i < len(parts); i++ {
		if slices.Contains(foldedSubfolders, strings.ToLower(strings.TrimSpace(parts[i]))) {
			return path.Join(parts[:i]...)
		}
	}
	return folder
}

// drainOpenUpdates returns open-file snapshots for folders whose open set
// changed without waiting for a full folder hint, so already-queued hints learn
// about newly opened 1-link files before inspection runs.
func (b *batcher) drainOpenUpdates() []Hint {
	b.mu.Lock()
	if len(b.openDirty) == 0 {
		b.mu.Unlock()
		return nil
	}
	updates := make([]Hint, 0, len(b.openDirty))
	for folder := range b.openDirty {
		if _, isDirty := b.dirty[folder]; isDirty {
			continue
		}
		openList := make([]string, 0, len(b.openFiles[folder]))
		for name := range b.openFiles[folder] {
			openList = append(openList, name)
		}
		slices.Sort(openList)
		updates = append(updates, Hint{
			Location:  b.location,
			Folder:    folder,
			OpenFiles: openList,
		})
	}
	clear(b.openDirty)
	b.mu.Unlock()
	slices.SortFunc(updates, func(a, b Hint) int {
		return strings.Compare(a.Folder, b.Folder)
	})
	return updates
}

// restore merges failed hints back so a transient database error never drops
// pending folder notifications.
func (b *batcher) restore(hints []Hint) {
	if len(hints) == 0 {
		return
	}
	b.mu.Lock()
	overflow := false
	for _, h := range hints {
		if _, exists := b.dirty[h.Folder]; !exists && len(b.dirty) >= maxBatchFolders {
			clear(b.dirty)
			clear(b.pendingCreate)
			overflow = true
			break
		}
		b.dirty[h.Folder] = b.dirty[h.Folder] || h.NeedsStability
	}
	b.mu.Unlock()
	if overflow && b.onOverflow != nil {
		b.onOverflow()
	}
}

func cleanRelDir(rel string) string {
	trimmed := strings.Trim(rel, "/")
	if trimmed == "" || trimmed == "." {
		return ""
	}
	return path.Clean(trimmed)
}

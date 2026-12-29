//go:build linux

package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// watchMask subscribes to completion, move, creation, lifecycle, and unmount
// events while refusing symlinks and non-directories. IN_MODIFY is omitted to
// avoid write storms on multi-gigabyte copies. IN_ISDIR and IN_Q_OVERFLOW are
// output-only flags always reported by the kernel.
const watchMask uint32 = unix.IN_CLOSE_WRITE |
	unix.IN_MOVED_TO |
	unix.IN_MOVED_FROM |
	unix.IN_CREATE |
	unix.IN_DELETE |
	unix.IN_DONT_FOLLOW |
	unix.IN_ONLYDIR |
	unix.IN_DELETE_SELF |
	unix.IN_MOVE_SELF |
	unix.IN_UNMOUNT

const (
	eventBufSize  = 64 * 1024
	pollTimeoutMS = 1000
	// DefaultMountCheckInterval bounds idle lstat overhead on large trees
	// while still detecting late mounts and remounts promptly.
	DefaultMountCheckInterval = 10 * time.Second
)

type inotifySys interface {
	init() (int, error)
	addWatch(fd int, path string, mask uint32) (int, error)
	rmWatch(fd int, wd int) error
	close(fd int) error
}

type unixInotifySys struct{}

func (unixInotifySys) init() (int, error) {
	return unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
}

func (unixInotifySys) addWatch(fd int, path string, mask uint32) (int, error) {
	return unix.InotifyAddWatch(fd, path, mask)
}

func (unixInotifySys) rmWatch(fd int, wd int) error {
	_, err := unix.InotifyRmWatch(fd, uint32(wd))
	return err
}

func (unixInotifySys) close(fd int) error {
	return unix.Close(fd)
}

type rawEvent struct {
	wd     int32
	mask   uint32
	cookie uint32
	name   string
}

// InotifyWatcher watches a local POSIX directory tree with Linux inotify.
type InotifyWatcher struct {
	Location           string
	Root               string
	AutoMode           bool
	FlushWindow        time.Duration
	MountCheckInterval time.Duration
	ProbeFS            func(path string) Capability
	Log                *slog.Logger

	sys     inotifySys
	statDev func(path string) (uint64, bool)
}

// NewInotifyWatcher returns a Watcher backed by direct Linux inotify syscalls.
func NewInotifyWatcher(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) Watcher {
	return &InotifyWatcher{
		Location:    location,
		Root:        root,
		AutoMode:    autoMode,
		FlushWindow: flushWindow,
		ProbeFS:     ProbeFS,
		Log:         log,
	}
}

func (w *InotifyWatcher) syscalls() inotifySys {
	if w.sys != nil {
		return w.sys
	}
	return unixInotifySys{}
}

func (w *InotifyWatcher) probe(path string) Capability {
	if w.ProbeFS != nil {
		return w.ProbeFS(path)
	}
	return ProbeFS(path)
}

func (w *InotifyWatcher) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

func (w *InotifyWatcher) flushEvery() time.Duration {
	if w.FlushWindow > 0 {
		return w.FlushWindow
	}
	return DefaultFlushWindow
}

func (w *InotifyWatcher) mountCheckEvery() time.Duration {
	if w.MountCheckInterval > 0 {
		return w.MountCheckInterval
	}
	return DefaultMountCheckInterval
}

func (w *InotifyWatcher) devOf(abs string) (uint64, bool) {
	if w.statDev != nil {
		return w.statDev(abs)
	}
	return statDev(abs)
}

func statDev(abs string) (uint64, bool) {
	info, err := os.Lstat(abs)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}

// Run watches w.Root until ctx ends, emitting coalesced folder hints via emit.
// On ENOSPC it removes every partial watch before returning ErrWatchLimit.
// On IN_Q_OVERFLOW it tears down watches and returns ErrOverflow so the manager
// rebuilds the watch tree cleanly.
func (w *InotifyWatcher) Run(ctx context.Context, emit func(context.Context, []Hint) error, hooks Hooks) error {
	sys := w.syscalls()
	fd, err := sys.init()
	if err != nil {
		return fmt.Errorf("inotify_init1 failed: %w", err)
	}

	var pipeFDs [2]int
	if err := unix.Pipe2(pipeFDs[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		_ = sys.close(fd)
		return fmt.Errorf("creating watcher wakeup pipe: %w", err)
	}
	runCtx, stopRun := context.WithCancel(ctx)
	wakeDone := make(chan struct{})
	go func() {
		defer close(wakeDone)
		<-runCtx.Done()
		var b [1]byte
		_, _ = unix.Write(pipeFDs[1], b[:])
	}()
	defer func() {
		stopRun()
		<-wakeDone
		_ = unix.Close(pipeFDs[0])
		_ = unix.Close(pipeFDs[1])
	}()

	// Resolve symlinks on the root itself (matching store.Posix) while keeping
	// IN_DONT_FOLLOW / IN_ONLYDIR for everything below the root.
	resolvedRoot, err := filepath.EvalSymlinks(w.Root)
	if err != nil {
		_ = sys.close(fd)
		return fmt.Errorf("resolving watched root: %w", err)
	}
	rootInfo, err := os.Lstat(resolvedRoot)
	if err != nil {
		_ = sys.close(fd)
		return fmt.Errorf("stat watched root: %w", err)
	}
	if !rootInfo.IsDir() {
		_ = sys.close(fd)
		return fmt.Errorf("watched root is not a directory")
	}
	var rootDev uint64
	if st, ok := rootInfo.Sys().(*syscall.Stat_t); ok {
		rootDev = uint64(st.Dev)
	}
	if w.statDev != nil {
		if dev, ok := w.statDev(resolvedRoot); ok {
			rootDev = dev
		}
	}
	rootCap := w.probe(resolvedRoot)

	batchOverflow := hooks.OnBatchOverflow
	if batchOverflow == nil {
		batchOverflow = hooks.OnOverflow
	}
	openWakeCh := make(chan struct{}, 1)
	state := &inotifyState{
		w:            w,
		resolvedRoot: resolvedRoot,
		sys:          sys,
		fd:           fd,
		rootDev:      rootDev,
		rootMagic:    rootCap.Magic,
		rootFSType:   rootCap.FSType,
		wdToRel:      make(map[int32]string),
		relToWD:      make(map[string]int32),
		dirDevs:      make(map[string]uint64),
		hooks:        hooks,
		batch:        newBatcher(w.Location, batchOverflow),
		openWakeCh:   openWakeCh,
	}
	defer func() {
		state.teardown()
		_ = sys.close(fd)
	}()

	if err := state.watchDir("", false, false); err != nil {
		return err
	}
	state.reportStatus()

	flushCtx, stopFlush := context.WithCancel(ctx)
	var flushWG sync.WaitGroup
	flushWG.Add(1)
	go func() {
		defer flushWG.Done()
		ticker := time.NewTicker(w.flushEvery())
		defer ticker.Stop()
		flushOpen := func() {
			if hooks.OnOpenFiles == nil {
				return
			}
			updates := state.batch.drainOpenUpdates()
			if len(updates) == 0 {
				return
			}
			if err := hooks.OnOpenFiles(flushCtx, updates); err != nil && flushCtx.Err() == nil {
				w.log().Warn("updating open-file markers failed", "location", w.Location, "count", len(updates), "error", err)
			}
		}
		for {
			select {
			case <-flushCtx.Done():
				return
			case <-openWakeCh:
				flushOpen()
			case <-ticker.C:
				flushOpen()
				hints := state.batch.drain()
				if len(hints) == 0 {
					continue
				}
				if err := emit(flushCtx, hints); err != nil && flushCtx.Err() == nil {
					w.log().Warn("flushing watch hints failed; will retry", "location", w.Location, "count", len(hints), "error", err)
					state.batch.restore(hints)
				}
			}
		}
	}()
	defer func() {
		stopFlush()
		flushWG.Wait()
	}()

	buf := make([]byte, eventBufSize)
	pollFDs := []unix.PollFd{
		{Fd: int32(fd), Events: unix.POLLIN},
		{Fd: int32(pipeFDs[0]), Events: unix.POLLIN},
	}
	lastMountCheck := time.Now()
	mountEvery := w.mountCheckEvery()
	pollTimeout := pollTimeoutMS
	if ms := int(mountEvery.Milliseconds()); ms > 0 && ms < pollTimeout {
		pollTimeout = ms
	}

	for ctx.Err() == nil {
		n, err := unix.Poll(pollFDs, pollTimeout)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("polling inotify fd: %w", err)
		}
		if n == 0 {
			if time.Since(lastMountCheck) >= mountEvery {
				lastMountCheck = time.Now()
				if err := state.checkMounts(); err != nil {
					return err
				}
			}
			continue
		}
		if pollFDs[1].Revents != 0 {
			return ctx.Err()
		}
		if pollFDs[0].Revents&(unix.POLLIN|unix.POLLERR|unix.POLLHUP) == 0 {
			continue
		}
		for {
			readN, readErr := unix.Read(fd, buf)
			if readN > 0 {
				events := parseInotifyEvents(buf[:readN])
				for _, ev := range events {
					if err := state.handleEvent(ev); err != nil {
						return err
					}
				}
			}
			if readErr == nil {
				if readN == 0 {
					break
				}
				continue
			}
			if errors.Is(readErr, unix.EAGAIN) || errors.Is(readErr, unix.EWOULDBLOCK) {
				break
			}
			if errors.Is(readErr, unix.EINTR) {
				continue
			}
			return fmt.Errorf("reading inotify events: %w", readErr)
		}
		if time.Since(lastMountCheck) >= mountEvery {
			lastMountCheck = time.Now()
			if err := state.checkMounts(); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func parseInotifyEvents(raw []byte) []rawEvent {
	const headerSize = unix.SizeofInotifyEvent
	var events []rawEvent
	for offset := 0; offset+headerSize <= len(raw); {
		wd := int32(binary.NativeEndian.Uint32(raw[offset : offset+4]))
		mask := binary.NativeEndian.Uint32(raw[offset+4 : offset+8])
		cookie := binary.NativeEndian.Uint32(raw[offset+8 : offset+12])
		nameLen := int(binary.NativeEndian.Uint32(raw[offset+12 : offset+16]))
		end := offset + headerSize + nameLen
		if end > len(raw) {
			break
		}
		var name string
		if nameLen > 0 {
			name = strings.TrimRight(string(raw[offset+headerSize:end]), "\x00")
		}
		events = append(events, rawEvent{wd: wd, mask: mask, cookie: cookie, name: name})
		offset = end
	}
	return events
}

type inotifyState struct {
	w            *InotifyWatcher
	resolvedRoot string
	sys          inotifySys
	fd           int
	rootDev      uint64
	rootMagic    uint64
	rootFSType   string
	hooks        Hooks
	batch        *batcher
	openWakeCh   chan struct{}

	wdToRel map[int32]string
	relToWD map[string]int32
	dirDevs map[string]uint64

	unreadableDirs map[string]struct{}
	skippedMounts  map[string]skippedMount
	diffFSMounts   map[string]string
	otherPartial   map[string]string

	lastHealth string
	lastReason string
	lastCount  int
}

type skippedMount struct {
	dev         uint64
	reason      string
	probeFailed bool
}

func (s *inotifyState) initMaps() {
	if s.unreadableDirs == nil {
		s.unreadableDirs = make(map[string]struct{})
	}
	if s.skippedMounts == nil {
		s.skippedMounts = make(map[string]skippedMount)
	}
	if s.diffFSMounts == nil {
		s.diffFSMounts = make(map[string]string)
	}
	if s.otherPartial == nil {
		s.otherPartial = make(map[string]string)
	}
}

func (s *inotifyState) absPath(rel string) string {
	if rel == "" {
		return s.resolvedRoot
	}
	return filepath.Join(s.resolvedRoot, filepath.FromSlash(rel))
}

func (s *inotifyState) partialReasonString() string {
	seen := make(map[string]struct{})
	add := func(r string) {
		if r != "" {
			seen[r] = struct{}{}
		}
	}
	if len(s.unreadableDirs) > 0 {
		add("unreadable subdirectory skipped")
	}
	for _, entry := range s.skippedMounts {
		add(entry.reason)
	}
	for _, reason := range s.diffFSMounts {
		add(reason)
	}
	for _, reason := range s.otherPartial {
		add(reason)
	}
	if len(seen) == 0 {
		return ""
	}
	reasons := make([]string, 0, len(seen))
	for r := range seen {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	return strings.Join(reasons, "; ")
}

func (s *inotifyState) reportStatus() {
	reason := s.partialReasonString()
	health := HealthHealthy
	if reason != "" {
		health = HealthPartial
	}
	count := len(s.wdToRel)
	if health == s.lastHealth && reason == s.lastReason && count == s.lastCount {
		return
	}
	s.lastHealth, s.lastReason, s.lastCount = health, reason, count
	if s.hooks.OnStatus != nil {
		s.hooks.OnStatus(health, reason, count)
	}
}

func (s *inotifyState) markUnreadable(rel string, err error, logMsg string) {
	s.initMaps()
	if _, already := s.unreadableDirs[rel]; !already {
		s.unreadableDirs[rel] = struct{}{}
		s.w.log().Warn(logMsg, "location", s.w.Location, "folder", rel, "error", err)
	}
	s.reportStatus()
}

func (s *inotifyState) markSkippedMount(rel string, dev uint64, reason string, probeFailed bool) {
	s.initMaps()
	s.skippedMounts[rel] = skippedMount{dev: dev, reason: reason, probeFailed: probeFailed}
	s.reportStatus()
}

func (s *inotifyState) markDiffFS(rel, reason string) {
	s.initMaps()
	s.diffFSMounts[rel] = reason
	s.reportStatus()
}

func (s *inotifyState) markOtherPartial(rel, reason string) {
	s.initMaps()
	s.otherPartial[rel] = reason
	s.reportStatus()
}

// checkMounts detects mounts or remounts at the watched root or any watched
// directory, rechecks skipped nested mounts, and retries previously unreadable
// subdirectories so recovery transitions partial back to healthy automatically.
func (s *inotifyState) checkMounts() error {
	rootDev, ok := s.w.devOf(s.resolvedRoot)
	if !ok {
		s.teardown()
		return ErrUnmounted
	}
	if rootDev != s.rootDev {
		s.teardown()
		return ErrMountChanged
	}
	for rel, oldDev := range s.dirDevs {
		if rel == "" {
			continue
		}
		curDev, ok := s.w.devOf(s.absPath(rel))
		if !ok {
			// Directory may have been deleted right before checkMounts;
			// inotify delivers IN_IGNORED to drop it cleanly.
			continue
		}
		if curDev != oldDev {
			s.markOtherPartial(rel, "nested mount changed")
			s.teardown()
			return ErrMountChanged
		}
	}
	for rel, entry := range s.skippedMounts {
		abs := s.absPath(rel)
		curDev, ok := s.w.devOf(abs)
		if !ok {
			delete(s.skippedMounts, rel)
			s.reportStatus()
			continue
		}
		if curDev != entry.dev {
			s.teardown()
			return ErrMountChanged
		}
		if entry.probeFailed {
			cap := s.w.probe(abs)
			if cap.Watchable || !cap.Retryable {
				s.teardown()
				return ErrMountChanged
			}
		}
	}
	if len(s.unreadableDirs) > 0 {
		var retry []string
		for rel := range s.unreadableDirs {
			retry = append(retry, rel)
		}
		sort.Strings(retry)
		for _, rel := range retry {
			if err := s.watchDir(rel, true, false); err != nil {
				return err
			}
		}
		s.reportStatus()
	}
	return nil
}

// teardown removes every registered watch and clears internal maps so a
// location is never left half-watched after ENOSPC, overflow, or unmount.
func (s *inotifyState) teardown() {
	for wd := range s.wdToRel {
		_ = s.sys.rmWatch(s.fd, int(wd))
	}
	clear(s.wdToRel)
	clear(s.relToWD)
	clear(s.dirDevs)
	clear(s.unreadableDirs)
	clear(s.skippedMounts)
	clear(s.diffFSMounts)
	clear(s.otherPartial)
	s.lastCount = 0
}

func deletePrefixed[V any](m map[string]V, prefix string) {
	for rel := range m {
		if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
			delete(m, rel)
		}
	}
}

func (s *inotifyState) removeSubtree(prefix string) {
	var toRemove []int32
	for wd, rel := range s.wdToRel {
		if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
			toRemove = append(toRemove, wd)
		}
	}
	for _, wd := range toRemove {
		rel := s.wdToRel[wd]
		delete(s.wdToRel, wd)
		if s.relToWD[rel] == wd {
			delete(s.relToWD, rel)
		}
		delete(s.dirDevs, rel)
		_ = s.sys.rmWatch(s.fd, int(wd))
	}
	deletePrefixed(s.unreadableDirs, prefix)
	deletePrefixed(s.skippedMounts, prefix)
	deletePrefixed(s.diffFSMounts, prefix)
	deletePrefixed(s.otherPartial, prefix)
	s.batch.removeOpenSubtree(prefix)
	s.reportStatus()
}

// watchDir registers an inotify watch on rel BEFORE reading its contents so a
// newly created or moved subfolder filled immediately misses no files.
func (s *inotifyState) watchDir(rel string, emitExisting bool, emitStable bool) error {
	s.initMaps()
	abs := s.absPath(rel)
	info, err := os.Lstat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			delete(s.unreadableDirs, rel)
			delete(s.skippedMounts, rel)
			delete(s.diffFSMounts, rel)
			delete(s.otherPartial, rel)
			return nil
		}
		if errors.Is(err, os.ErrPermission) {
			if rel == "" {
				s.teardown()
				return fmt.Errorf("location root is unreadable: %w", err)
			}
			s.markUnreadable(rel, err, "skipping unreadable directory while setting up watch")
			return nil
		}
		if rel == "" {
			return err
		}
		s.w.log().Warn("skipping directory while setting up watch", "location", s.w.Location, "folder", rel, "error", err)
		return nil
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		delete(s.unreadableDirs, rel)
		delete(s.skippedMounts, rel)
		delete(s.diffFSMounts, rel)
		delete(s.otherPartial, rel)
		return nil
	}
	var dirDev uint64
	if s.w.statDev != nil {
		if dev, ok := s.w.statDev(abs); ok {
			dirDev = dev
		}
	} else if st, ok := info.Sys().(*syscall.Stat_t); ok {
		dirDev = uint64(st.Dev)
	}
	if rel != "" && dirDev != s.rootDev {
		cap := s.w.probe(abs)
		differentFS := s.rootMagic != 0 && cap.Magic != 0 && cap.Magic != s.rootMagic
		switch {
		case !cap.Watchable && cap.Retryable:
			s.w.log().Warn("skipping nested mount that could not be probed", "location", s.w.Location, "folder", rel, "reason", cap.Reason)
			s.markSkippedMount(rel, dirDev, "nested mount could not be probed", true)
			return nil
		case !cap.Watchable && (s.w.AutoMode || differentFS):
			s.w.log().Warn("skipping nested non-watchable mount", "location", s.w.Location, "folder", rel, "reason", cap.Reason)
			s.markSkippedMount(rel, dirDev, "nested non-watchable mount skipped", false)
			return nil
		case differentFS:
			s.w.log().Warn("nested mount of another filesystem type detected", "location", s.w.Location, "folder", rel, "fstype", cap.FSType, "root_fstype", s.rootFSType)
			s.markDiffFS(rel, fmt.Sprintf("nested %s mount inside %s location", cap.FSType, s.rootFSType))
		default:
			delete(s.diffFSMounts, rel)
			delete(s.skippedMounts, rel)
		}
	} else if rel != "" {
		delete(s.diffFSMounts, rel)
		delete(s.skippedMounts, rel)
	}

	wdInt, err := s.sys.addWatch(s.fd, abs, watchMask)
	if err != nil {
		switch {
		case errors.Is(err, syscall.ENOSPC):
			s.teardown()
			return fmt.Errorf("%w: %s", ErrWatchLimit, err)
		case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP):
			delete(s.unreadableDirs, rel)
			delete(s.otherPartial, rel)
			return nil
		case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
			if rel == "" {
				s.teardown()
				return fmt.Errorf("permission denied watching location root: %w", err)
			}
			s.markUnreadable(rel, err, "permission denied adding watch on directory")
			return nil
		default:
			if rel == "" {
				s.teardown()
				return fmt.Errorf("adding watch on root: %w", err)
			}
			s.w.log().Warn("adding watch on subdirectory failed", "location", s.w.Location, "folder", rel, "error", err)
			s.markOtherPartial(rel, "subdirectory could not be watched")
			return nil
		}
	}
	delete(s.otherPartial, rel)

	wd := int32(wdInt)
	if prevWD, exists := s.relToWD[rel]; exists && prevWD != wd {
		delete(s.wdToRel, prevWD)
	}
	if prevRel, exists := s.wdToRel[wd]; exists && prevRel != rel {
		if s.relToWD[prevRel] == wd {
			delete(s.relToWD, prevRel)
		}
	}
	s.wdToRel[wd] = rel
	s.relToWD[rel] = wd
	s.dirDevs[rel] = dirDev

	// Scan AFTER addWatch succeeds so files arriving during or after the scan
	// are always observed either by ReadDir or by an inotify event.
	entries, err := os.ReadDir(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.removeSubtree(rel)
			return nil
		}
		if errors.Is(err, os.ErrPermission) {
			if rel == "" {
				s.teardown()
				return fmt.Errorf("location root cannot be listed: %w", err)
			}
			s.markUnreadable(rel, err, "permission denied listing directory while setting up watch")
			return nil
		}
		return nil
	}
	delete(s.unreadableDirs, rel)

	var existingFiles []string
	for _, entry := range entries {
		name := entry.Name()
		if IgnoreName(name) {
			continue
		}
		subRel := joinRel(rel, name)
		typ := entry.Type()
		if typ == fs.ModeSymlink {
			continue
		}
		if typ == 0 {
			entryInfo, statErr := os.Lstat(s.absPath(subRel))
			if statErr != nil || entryInfo.Mode()&fs.ModeSymlink != 0 {
				continue
			}
			typ = entryInfo.Mode().Type()
		}
		if typ == fs.ModeDir {
			if err := s.watchDir(subRel, emitExisting, emitStable); err != nil {
				return err
			}
		} else if typ.IsRegular() && emitExisting {
			existingFiles = append(existingFiles, name)
		}
	}
	if emitExisting && len(existingFiles) > 0 {
		for _, name := range existingFiles {
			if emitStable {
				// Track per-file so a matching IN_MOVED_TO or IN_CLOSE_WRITE in
				// the same flush window settles immediately instead of waiting
				// for stability backoff.
				s.batch.addFileCreate(rel, name)
			} else {
				s.batch.addFileReady(rel, name)
			}
		}
	}
	return nil
}

func (s *inotifyState) handleEvent(ev rawEvent) error {
	if ev.mask&unix.IN_Q_OVERFLOW != 0 {
		if s.hooks.OnOverflow != nil {
			s.hooks.OnOverflow()
		}
		s.teardown()
		return ErrOverflow
	}
	if ev.mask&unix.IN_IGNORED != 0 {
		if rel, ok := s.wdToRel[ev.wd]; ok {
			delete(s.wdToRel, ev.wd)
			if s.relToWD[rel] == ev.wd {
				delete(s.relToWD, rel)
				delete(s.dirDevs, rel)
				s.batch.removeOpenSubtree(rel)
			}
			s.reportStatus()
		}
		return nil
	}

	dirRel, ok := s.wdToRel[ev.wd]
	if !ok {
		return nil
	}

	if ev.mask&unix.IN_UNMOUNT != 0 {
		if dirRel == "" {
			s.teardown()
			return ErrUnmounted
		}
		s.markOtherPartial(dirRel, "nested mount was unmounted")
		s.teardown()
		return ErrMountChanged
	}
	if ev.mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF) != 0 {
		if dirRel == "" {
			s.teardown()
			return ErrRootGone
		}
		// Subdirectory lifecycle events arrive alongside parent IN_MOVED_FROM /
		// IN_MOVED_TO; handle directory tree updates there.
		return nil
	}

	if ev.name == "" {
		return nil
	}

	isDir := ev.mask&unix.IN_ISDIR != 0
	if isDir {
		targetRel := joinRel(dirRel, ev.name)
		if ev.mask&unix.IN_MOVED_FROM != 0 {
			s.removeSubtree(targetRel)
			if !IgnorePath(targetRel) {
				s.batch.addDir(cleanRelDir(targetRel), false)
			}
			return nil
		}
		if ev.mask&unix.IN_MOVED_TO != 0 {
			if !IgnorePath(targetRel) {
				if err := s.watchDir(targetRel, true, true); err != nil {
					return err
				}
				s.reportStatus()
			}
			return nil
		}
		if ev.mask&unix.IN_CREATE != 0 && !IgnorePath(targetRel) {
			if err := s.watchDir(targetRel, true, true); err != nil {
				return err
			}
			s.reportStatus()
		}
		return nil
	}

	if IgnoreName(ev.name) || IgnorePath(dirRel) {
		return nil
	}
	folder := cleanRelDir(dirRel)
	switch {
	case ev.mask&(unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO) != 0:
		s.batch.addFileReady(folder, ev.name)
	case ev.mask&unix.IN_CREATE != 0:
		// Ordinary new files (nlink == 1) are tracked as open and wait for
		// IN_CLOSE_WRITE so neither their own event nor a sibling close can
		// list them mid-write. Hard links (nlink >= 2) never emit
		// IN_CLOSE_WRITE and enter with needs_stability = true.
		info, err := os.Lstat(s.absPath(joinRel(dirRel, ev.name)))
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink >= 2 {
			s.batch.addFileCreate(folder, ev.name)
		} else {
			s.batch.addOpenFile(folder, ev.name)
			if s.openWakeCh != nil {
				select {
				case s.openWakeCh <- struct{}{}:
				default:
				}
			}
		}
	case ev.mask&(unix.IN_MOVED_FROM|unix.IN_DELETE) != 0:
		s.batch.removeFilePending(folder, ev.name)
	}
	return nil
}

// The disposable host's processes: a capped worker runs inside a
// systemd-run scope, so the pid devserver printed is the scope client's and
// the worker is its child; and a worker's ffmpeg children die with it when a
// recovery trial kills it, as they would inside a deleted pod. Linux /proc
// only — the disposable form runs on the operator's own host.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// procEntry is one process as /proc tells it.
type procEntry struct {
	PID      int
	PPID     int
	Cmdline  []string
	Utime    int64 // Clock ticks (USER_HZ): the kernel's own accounting.
	Stime    int64
	Cutime   int64 // Children it has reaped: an ended ffmpeg's CPU lands here.
	Cstime   int64
	Start    string // Clock ticks after boot when it started: with the pid, its identity.
	children []int
}

// readProc reads every process /proc names. A process that ends mid-read is
// skipped, not an error: the table is a moving thing by nature.
func readProc() ([]procEntry, error) {
	dir, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var entries []procEntry
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		entry, ok := readProcEntry(pid)
		if ok {
			entries = append(entries, entry)
		}
	}
	byPID := map[int]int{}
	for index, entry := range entries {
		byPID[entry.PID] = index
	}
	for index := range entries {
		if parent, found := byPID[entries[index].PPID]; found {
			entries[parent].children = append(entries[parent].children, entries[index].PID)
		}
	}
	return entries, nil
}

func readProcEntry(pid int) (procEntry, bool) {
	base := filepath.Join("/proc", strconv.Itoa(pid))
	stat, err := os.ReadFile(filepath.Join(base, "stat"))
	if err != nil {
		return procEntry{}, false
	}
	// stat is "pid (comm) state ppid … utime stime …": comm may hold spaces
	// and parentheses, so the fields are read from the last close-paren.
	text := string(stat)
	closeAt := strings.LastIndex(text, ")")
	if closeAt < 0 {
		return procEntry{}, false
	}
	fields := strings.Fields(text[closeAt+1:])
	// After comm: state(0) ppid(1) … utime(11) stime(12) cutime(13)
	// cstime(14) … starttime(19) of the remainder.
	if len(fields) < 20 {
		return procEntry{}, false
	}
	ppid, err1 := strconv.Atoi(fields[1])
	utime, err2 := strconv.ParseInt(fields[11], 10, 64)
	stime, err3 := strconv.ParseInt(fields[12], 10, 64)
	cutime, err4 := strconv.ParseInt(fields[13], 10, 64)
	cstime, err5 := strconv.ParseInt(fields[14], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
		return procEntry{}, false
	}
	cmdlineBody, _ := os.ReadFile(filepath.Join(base, "cmdline"))
	var cmdline []string
	for _, part := range strings.Split(string(cmdlineBody), "\x00") {
		if part != "" {
			cmdline = append(cmdline, part)
		}
	}
	return procEntry{PID: pid, PPID: ppid, Cmdline: cmdline, Utime: utime, Stime: stime,
		Cutime: cutime, Cstime: cstime, Start: fields[19]}, true
}

// descendants is pid and every process under it, deepest first, so a kill
// takes the children before their parents are gone and reparented.
func descendants(entries []procEntry, pid int) []int {
	byPID := map[int]procEntry{}
	for _, entry := range entries {
		byPID[entry.PID] = entry
	}
	var order []int
	var walk func(int, map[int]bool)
	walk = func(current int, seen map[int]bool) {
		if seen[current] {
			return
		}
		seen[current] = true
		for _, child := range byPID[current].children {
			walk(child, seen)
		}
		order = append(order, current)
	}
	walk(pid, map[int]bool{})
	return order
}

// workerProcess resolves a process devserver started to the worker process
// itself: the started pid when it already is one (its command is the server
// binary running the worker role), else its child that is — the worker
// inside its systemd-run scope. Zero when the started pid is gone, or is
// now some other process (its start time differs: the kernel reused the
// pid), or runs no worker.
func workerProcess(entries []procEntry, started startedProcess) int {
	var parent *procEntry
	for index := range entries {
		if entries[index].PID == started.PID {
			parent = &entries[index]
		}
	}
	if parent == nil || started.Start == "" || parent.Start != started.Start {
		return 0
	}
	if isWorkerCommand(parent.Cmdline) {
		return parent.PID
	}
	for _, entry := range entries {
		if entry.PPID == started.PID && isWorkerCommand(entry.Cmdline) {
			return entry.PID
		}
	}
	return 0
}

// isWorkerCommand says whether a command line runs the server as a worker:
// the binary first, the role second — as devserver starts it, scope or not.
func isWorkerCommand(cmdline []string) bool {
	if len(cmdline) < 2 {
		return false
	}
	if !strings.HasSuffix(filepath.Base(cmdline[0]), "jellyscale") {
		return false
	}
	return cmdline[1] == "worker"
}

// cpuTicks is a process tree's kernel CPU accounting, pid included: a
// worker's own, the ffmpeg it drives, and every ffmpeg that already ended
// (the kernel adds a reaped child's time to its parent's cutime and cstime),
// so the count only grows while the tree lives.
func cpuTicks(entries []procEntry, pid int) int64 {
	var ticks int64
	tree := map[int]bool{}
	for _, member := range descendants(entries, pid) {
		tree[member] = true
	}
	for _, entry := range entries {
		if tree[entry.PID] {
			ticks += entry.Utime + entry.Stime + entry.Cutime + entry.Cstime
		}
	}
	return ticks
}

// killTree kills pid first, so it can react to nothing, then every process
// under it in the same snapshot (its ffmpeg), as a deleted pod dies whole.
// The snapshot is the caller's, read just before, and each process is killed
// only while it is still the one the snapshot saw (killExact). The worker
// itself no longer being that process is an error; a child already gone, or
// its pid taken since, is not.
func killTree(entries []procEntry, pid int) error {
	starts := map[int]string{}
	for _, entry := range entries {
		starts[entry.PID] = entry.Start
	}
	tree := descendants(entries, pid)
	if err := killExact(pid, starts[pid]); err != nil {
		return fmt.Errorf("killing pid %d: %w", pid, err)
	}
	var firstErr error
	for _, member := range tree[:len(tree)-1] {
		if err := killExact(member, starts[member]); err != nil && !errors.Is(err, errNotThatProcess) && firstErr == nil {
			firstErr = fmt.Errorf("killing pid %d: %w", member, err)
		}
	}
	return firstErr
}

// errNotThatProcess is a pid that no longer names the process expected.
var errNotThatProcess = errors.New("the pid now names another process")

// killExact sends SIGKILL to pid only if it is still the process that
// started at start (clock ticks after boot). The pidfd pins one process: the
// start time read after opening it is that process's own, and the signal
// sent through it reaches that process and never a later holder of the pid,
// so no reuse can fall between the check and the kill. A process that ended
// before the open, or after it, has nothing left to kill.
func killExact(pid int, start string) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	now, ok := readProcEntry(pid)
	if !ok {
		return nil // Ended after the open: the pidfd held a dead process.
	}
	if start == "" || now.Start != start {
		return errNotThatProcess
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}

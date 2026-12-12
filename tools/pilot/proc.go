// The disposable host's processes: a capped worker runs inside a
// systemd-run scope, so the pid devserver printed is the scope client's and
// the worker is its child; and a worker's ffmpeg children die with it when a
// recovery trial kills it, as they would inside a deleted pod. Linux /proc
// only — the disposable form runs on the operator's own host.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// procEntry is one process as /proc tells it.
type procEntry struct {
	PID      int
	PPID     int
	Cmdline  []string
	Utime    int64 // Clock ticks (USER_HZ): the kernel's own accounting.
	Stime    int64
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
	// After comm: state(0) ppid(1) … utime(11) stime(12) of the remainder.
	if len(fields) < 13 {
		return procEntry{}, false
	}
	ppid, err1 := strconv.Atoi(fields[1])
	utime, err2 := strconv.ParseInt(fields[11], 10, 64)
	stime, err3 := strconv.ParseInt(fields[12], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return procEntry{}, false
	}
	cmdlineBody, _ := os.ReadFile(filepath.Join(base, "cmdline"))
	var cmdline []string
	for _, part := range strings.Split(string(cmdlineBody), "\x00") {
		if part != "" {
			cmdline = append(cmdline, part)
		}
	}
	return procEntry{PID: pid, PPID: ppid, Cmdline: cmdline, Utime: utime, Stime: stime}, true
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

// workerProcess resolves a started pid to the worker process itself: the
// pid when it already is one (its command is the server binary running the
// worker role), else the child under it that is — the worker inside its
// systemd-run scope. Zero when neither is found.
func workerProcess(entries []procEntry, pid int) int {
	for _, entry := range entries {
		if entry.PID == pid && isWorkerCommand(entry.Cmdline) {
			return pid
		}
	}
	for _, entry := range entries {
		if entry.PPID == pid && isWorkerCommand(entry.Cmdline) {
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
// worker's percent is its own plus the ffmpeg it drives.
func cpuTicks(entries []procEntry, pid int) int64 {
	var ticks int64
	tree := map[int]bool{}
	for _, member := range descendants(entries, pid) {
		tree[member] = true
	}
	for _, entry := range entries {
		if tree[entry.PID] {
			ticks += entry.Utime + entry.Stime
		}
	}
	return ticks
}

// killTree kills pid and every process under it, children first. A process
// already gone is not an error: the kill still did its work.
func killTree(entries []procEntry, pid int) error {
	var firstErr error
	for _, member := range descendants(entries, pid) {
		if err := syscall.Kill(member, syscall.SIGKILL); err != nil && !isGone(err) && firstErr == nil {
			firstErr = fmt.Errorf("killing pid %d: %w", member, err)
		}
	}
	return firstErr
}

func isGone(err error) bool {
	return err == syscall.ESRCH
}

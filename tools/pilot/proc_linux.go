package main

import (
	"errors"

	"golang.org/x/sys/unix"
)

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

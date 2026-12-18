//go:build linux

package main

import "golang.org/x/sys/unix"

// makeWorkerNonDumpable sets current->mm->dumpable to 0, which is shared by
// every thread of the worker process. A same-user media child then cannot read
// the worker's /proc/<pid>/environ or memory. This is Linux-only and costs the
// worker core dumps and same-user debugger attach (such as delve). Remove this
// call in runWorker to roll back; see docs/operating/installing.md.
func makeWorkerNonDumpable() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}

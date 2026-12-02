//go:build linux

package mediatool

import "golang.org/x/sys/unix"

// limitAddressSpace caps the address space of a tool that has started. The tool
// is limited rather than its children, since it is the one that parses the file.
func limitAddressSpace(pid int, bytes int64) error {
	var current unix.Rlimit
	if err := unix.Prlimit(pid, unix.RLIMIT_AS, nil, &current); err != nil {
		return err
	}
	limit := &unix.Rlimit{Cur: uint64(bytes), Max: uint64(bytes)}
	if current.Max < limit.Max {
		// The hard limit is already lower, and only the holder may raise it.
		limit.Cur, limit.Max = current.Max, current.Max
	}
	return unix.Prlimit(pid, unix.RLIMIT_AS, limit, nil)
}

//go:build linux

package mediatool

import "golang.org/x/sys/unix"

// limitAddressSpace caps the address space of a tool that has started. The tool
// is limited rather than its children, since it is the one that parses the file.
func limitAddressSpace(pid int, bytes int64) error {
	limit := &unix.Rlimit{Cur: uint64(bytes), Max: uint64(bytes)}
	return unix.Prlimit(pid, unix.RLIMIT_AS, limit, nil)
}

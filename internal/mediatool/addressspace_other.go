//go:build !linux

package mediatool

// limitAddressSpace has no equivalent here; the tool runs unbounded.
func limitAddressSpace(int, int64) error { return nil }

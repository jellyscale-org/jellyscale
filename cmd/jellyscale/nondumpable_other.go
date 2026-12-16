//go:build !linux

package main

// makeWorkerNonDumpable has no equivalent here; the worker stays dumpable.
func makeWorkerNonDumpable() error { return nil }

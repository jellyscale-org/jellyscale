//go:build !linux

package main

import "errors"

// killExact refuses off Linux: only a pidfd closes the gap between checking a
// process and killing it, and the disposable form runs on a Linux host.
func killExact(pid int, start string) error {
	return errors.New("killing a devserver worker needs Linux pidfds")
}

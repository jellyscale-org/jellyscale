package config

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// PlainReason names a file or listen error in the operator's words. Library
// error text is never shown: some errors have a fixed phrase, and any other OS
// error is named by its errno.
func PlainReason(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "it does not exist"
	case errors.Is(err, os.ErrPermission):
		return "permission is denied"
	case errors.Is(err, syscall.EADDRINUSE):
		return "the address is in use"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != syscall.EADDRNOTAVAIL {
		return unix.ErrnoName(errno)
	}
	// What is left has no errno: a listen host that does not resolve, or has no
	// address to listen on.
	return "the address is not available on this machine"
}

package config

import (
	"errors"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// PlainReason names a file or listen error in the operator's words. Library
// error text is never shown: some errors have a fixed phrase, and any other OS
// error is named by its errno.
func PlainReason(err error) string {
	var dnsErr *net.DNSError
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "it does not exist"
	case errors.Is(err, os.ErrPermission):
		return "permission is denied"
	case errors.Is(err, syscall.EADDRINUSE):
		return "the address is in use"
	case errors.As(err, &dnsErr):
		return "the host name could not be resolved"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != syscall.EADDRNOTAVAIL {
		return unix.ErrnoName(errno)
	}
	return "the address is not available on this machine"
}

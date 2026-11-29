package config

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// PlainReason names a file or listen error in the operator's words. Library
// error text is never shown: a known errno has a fixed phrase, and any other
// OS error is named by its errno.
func PlainReason(err error) string {
	if errors.Is(err, os.ErrNotExist) {
		return "it does not exist"
	}
	if errors.Is(err, os.ErrPermission) {
		return "permission is denied"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errnoReason(errno)
	}
	return "EIO"
}

func errnoReason(errno syscall.Errno) string {
	switch errno {
	case syscall.EADDRINUSE:
		return "the address is in use"
	case syscall.EADDRNOTAVAIL:
		return "the address is not available on this machine"
	case syscall.EISDIR:
		return "EISDIR"
	case syscall.ENOTDIR:
		return "ENOTDIR"
	case syscall.ELOOP:
		return "ELOOP"
	case syscall.ENAMETOOLONG:
		return "ENAMETOOLONG"
	case syscall.EROFS:
		return "EROFS"
	case syscall.EIO:
		return "EIO"
	case syscall.EINVAL:
		return "EINVAL"
	default:
		return fmt.Sprintf("errno %d", int(errno))
	}
}

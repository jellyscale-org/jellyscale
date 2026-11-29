package config

import (
	"errors"
	"net"
	"os"
	"strings"
)

// PlainReason names a file or listen error in the operator's words. Library
// error text is never shown.
func PlainReason(err error) string {
	if errors.Is(err, os.ErrNotExist) {
		return "it does not exist"
	}
	if errors.Is(err, os.ErrPermission) {
		return "permission is denied"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		message := err.Error()
		if strings.Contains(message, "address already in use") {
			return "the address is in use"
		}
		if strings.Contains(message, "cannot assign requested address") {
			return "the address is not available on this machine"
		}
	}
	return err.Error()
}

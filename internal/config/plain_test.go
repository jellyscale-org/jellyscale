package config

import (
	"os"
	"syscall"
	"testing"
)

// Any OS error the design does not give a phrase for is named by its errno's own name, never by
// its number (docs/design/JS-301.md, Start-up messages). Several errnos are checked, so that a
// build which names one errno as a special case fails for the others.
func TestPlainReasonNamesAnyUnlistedErrnoByItsName(t *testing.T) {
	names := map[syscall.Errno]string{
		syscall.ENXIO:  "ENXIO",
		syscall.ENODEV: "ENODEV",
		syscall.E2BIG:  "E2BIG",
		syscall.EBUSY:  "EBUSY",
	}
	for errno, want := range names {
		err := &os.PathError{Op: "open", Path: "jellyscale.conf", Err: errno}
		if got := PlainReason(err); got != want {
			t.Errorf("PlainReason(%v) = %q, want %q", errno, got, want)
		}
	}
}

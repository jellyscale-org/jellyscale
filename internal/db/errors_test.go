package db

import (
	"strings"
	"testing"
)

// A failure with no library code still names where it was handled, as the
// design promises.
func TestUnexpectedCauseNamesItsLocation(t *testing.T) {
	cause, advice := fixedCause("")
	if !strings.Contains(cause, ".go:") {
		t.Errorf("cause %q names no file and line", cause)
	}
	if !strings.Contains(advice, "Report it with its location") {
		t.Errorf("advice %q does not ask for the location", advice)
	}
}

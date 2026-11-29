package db

import (
	"io"
	"regexp"
	"strings"
	"testing"
)

// A start-up failure with no library code names the place the start handled it, not the
// line that formats the words, and its line ends in one full stop
// (docs/design/JS-301.md, Start-up messages).
func TestAnUnexpectedStartUpFailureNamesItsPlaceAndEndsOnce(t *testing.T) {
	cause, _ := fixedCause("")
	formatter := strings.TrimPrefix(cause, "an unexpected error at ")
	message := migrationRefusal(io.ErrUnexpectedEOF, Settings{Name: "films", TLS: "disable"}).Error()

	form := regexp.MustCompile(`^Not started: an unexpected error at [a-z_]+\.go:\d+ while migrating the database\. Report it with its location\.$`)
	if !form.MatchString(message) {
		t.Errorf("the refusal is %q; want the design's words with the file and line where it failed", message)
	}
	if strings.Contains(formatter, ".go:") && strings.Contains(message, formatter) {
		t.Errorf("the refusal names %s, the line that formats it, not where the start failed: %q", formatter, message)
	}
}

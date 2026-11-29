//go:build integration

package main_test

import (
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// Refusals are counted in the log without recording what was asked for. The minute's count
// is written once its minute has ended, and it counts all three refusals.
func TestJS301RefusalsAreCountedWithoutRequestData(t *testing.T) {
	t.Parallel()
	process, base := servertest.StartServing(t, servertest.NewDatabase(t))
	marker := "js301-log-" + servertest.RandomHex(t, 6)
	for range 3 {
		servertest.Send(t, http.MethodGet, base+"/"+marker, map[string]string{"User-Agent": marker})
	}
	awaitOutputLine(t, process, "with reason unknown-address in the last minute.")

	out := process.Out().String()
	process.Terminate()
	process.ExitCode(t)
	if !strings.Contains(out, "Refused 3 with reason unknown-address in the last minute.") {
		t.Errorf("no line counts the three refusals:\n%s", out)
	}
	if count := strings.Count(out, "with reason unknown-address in the last minute."); count != 1 {
		t.Errorf("%d refusal lines in one minute, want 1:\n%s", count, out)
	}
	if strings.Contains(out, marker) {
		t.Errorf("request text reached the log:\n%s", out)
	}
}

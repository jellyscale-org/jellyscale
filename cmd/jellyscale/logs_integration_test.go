//go:build integration

package main_test

import (
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// Refusals are counted in the log without recording what was asked for.
func TestJS301RefusalsAreCountedWithoutRequestData(t *testing.T) {
	process, base := servertest.StartServing(t, servertest.NewDatabase(t))
	marker := "js301-log-" + servertest.RandomHex(t, 6)
	for range 3 {
		servertest.Send(t, http.MethodGet, base+"/"+marker, map[string]string{"User-Agent": marker})
	}
	process.Terminate()
	process.ExitCode(t)
	out := process.Out().String()
	if !strings.Contains(out, "Refused 1 with reason unknown-address in the last minute.") {
		t.Errorf("no refusal line in the log:\n%s", out)
	}
	if count := strings.Count(out, "with reason unknown-address in the last minute."); count != 1 {
		t.Errorf("%d refusal lines in one minute, want 1:\n%s", count, out)
	}
	if strings.Contains(out, marker) {
		t.Errorf("request text reached the log:\n%s", out)
	}
}

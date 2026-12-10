//go:build integration

package main_test

import (
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// Nothing a refused request asked for reaches the server's output. The count of refusals
// is checked in the contract package, where its window can be short.
func TestRefusalsLogNoRequestData(t *testing.T) {
	t.Parallel()
	process, base := servertest.StartServing(t, servertest.NewDatabase(t))
	marker := "logprobe-" + servertest.RandomHex(t, 6)
	for range 3 {
		servertest.Send(t, http.MethodGet, base+"/"+marker, map[string]string{"User-Agent": marker})
	}
	process.Terminate()
	process.ExitCode(t)
	if out := process.Out().String(); strings.Contains(out, marker) {
		t.Errorf("request text reached the log:\n%s", out)
	}
}

//go:build integration

package main_test

import (
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// Only the path words of a declared operation are served. What looks like a
// prefix of /api is an unknown address, and an unclean path is a redirect.
func TestJS301AddressesOutsideTheDeclaredPaths(t *testing.T) {
	process, base := servertest.StartServing(t, servertest.NewDatabase(t))
	for _, path := range []string{"/apix", "/api-docs", "/apis/v1"} {
		answer := servertest.Get(t, base, path)
		document := answer.Document(t)
		if answer.Status != http.StatusNotFound || document["reason"] != "unknown-address" || document["action"] != "check-address" {
			t.Errorf("GET %s: status %d, answer %v; want 404, unknown-address, check-address", path, answer.Status, document)
		}
	}

	client := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(base + "//api")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusTemporaryRedirect {
		t.Errorf("GET //api: status %d, want 307", response.StatusCode)
	}

	for path, action := range map[string]string{
		"/api/v+1/contract":                     "update-app",
		"/api/v9999999999999999999999/contract": "ask-operator",
	} {
		answer := servertest.Get(t, base, path)
		document := answer.Document(t)
		if answer.Status != http.StatusNotFound || document["reason"] != "version-not-served" || document["action"] != action {
			t.Errorf("GET %s: status %d, answer %v; want 404, version-not-served, %s", path, answer.Status, document, action)
		}
	}
	process.Terminate()
	process.ExitCode(t)
}

// A replica that takes the migration lock on its first attempt does not say it
// is waiting for another one.
func TestJS301NoWaitingLineWhenNobodyHoldsTheLock(t *testing.T) {
	process, _ := servertest.StartServing(t, servertest.NewDatabase(t))
	process.Terminate()
	process.ExitCode(t)
	if out := process.Out().String(); strings.Contains(out, servertest.WaitingLine) {
		t.Errorf("the replica said it waited for another replica:\n%s", out)
	}
}

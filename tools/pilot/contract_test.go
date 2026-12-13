// The pilot's refusal checks read the contract the target serves. These
// tests serve one, change it, and take it away: no fixture in this package
// holds the vocabulary the runner publishes.
package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"jellyscale/tools/internal/livecontract"
)

const servedContract = `{
  "x-reasons": {
    "machines-busy": {"status": 429, "action": "retry"},
    "not-signed-in": {"status": 401, "action": "sign-in"}
  },
  "x-actions": {"retry": "try again", "sign-in": "start sign-in"},
  "paths": {
    "/api/v1/playbacks": {"post": {"operationId": "startPlayback", "x-refusals": ["machines-busy", "not-signed-in"]}}
  }
}`

var changedContract = []byte(`{
  "x-reasons": {
    "new-reason": {"status": 503, "action": "retry"}
  },
  "x-actions": {"retry": "try again"},
  "paths": {
    "/api/v1/playbacks": {"post": {"operationId": "startPlayback", "x-refusals": ["new-reason"]}}
  }
}`)

// serveContract answers only the contract read with body, and counts reads.
func serveContract(t *testing.T, body []byte, status int) (string, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v1/contract" {
			http.Error(writer, "not the contract", http.StatusNotFound)
			return
		}
		reads.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		writer.Write(body)
	}))
	t.Cleanup(server.Close)
	return server.URL, &reads
}

// withServedRefusals installs the vocabulary from body for one test, so the
// sanitizers under test read what a target published and nothing copied here.
func withServedRefusals(t *testing.T, body []byte) {
	t.Helper()
	target, _ := serveContract(t, body, http.StatusOK)
	vocabulary, err := readRefusals(context.Background(), target)
	if err != nil {
		t.Fatalf("reading the served contract: %v", err)
	}
	previous := refusalVocabulary
	refusalVocabulary = vocabulary
	t.Cleanup(func() { refusalVocabulary = previous })
}

func TestRefusalsAreReadFromTheLiveContractOnce(t *testing.T) {
	target, reads := serveContract(t, []byte(servedContract), http.StatusOK)
	vocabulary, err := readRefusals(context.Background(), target)
	if err != nil {
		t.Fatalf("reading a valid contract: %v", err)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("the contract was read %d times, want once per run", got)
	}
	if len(vocabulary) != 2 || !vocabulary["machines-busy"] || !vocabulary["not-signed-in"] {
		t.Fatalf("vocabulary is %v, want the contract's two reasons", vocabulary)
	}
	previous := refusalVocabulary
	refusalVocabulary = vocabulary
	t.Cleanup(func() { refusalVocabulary = previous })
	if got := sanitizeRefusal("machines-busy"); got != "machines-busy" {
		t.Errorf("a published reason was refused as %q", got)
	}
	if got := sanitizeRefusal("a string from a film"); got != "unknown" {
		t.Errorf("an unpublished string was admitted as %q", got)
	}
}

func TestChangedContractRefusalsTakeEffect(t *testing.T) {
	withServedRefusals(t, []byte(servedContract))
	if got := sanitizeRefusal("machines-busy"); got != "machines-busy" {
		t.Fatalf("the served contract's reason was refused as %q", got)
	}
	withServedRefusals(t, changedContract)
	if got := sanitizeRefusal("new-reason"); got != "new-reason" {
		t.Errorf("a reason added to the contract was refused as %q", got)
	}
	if got := sanitizeRefusal("machines-busy"); got != "unknown" {
		t.Errorf("a reason removed from the contract was still admitted as %q", got)
	}
}

func TestContractFailuresAreNamed(t *testing.T) {
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	unreachable := closed.URL
	closed.Close()

	cases := []struct {
		name string
		body []byte
		want error
	}{
		{"unreachable", nil, livecontract.ErrUnreachable},
		{"no reasons", []byte(`{"x-actions":{"retry":"again"},"paths":{}}`), livecontract.ErrMissingRefusals},
		{"no refusals", []byte(`{"x-reasons":{"failed":{"status":500,"action":"retry"}},"x-actions":{"retry":"again"},"paths":{}}`), livecontract.ErrMissingRefusals},
		{"reasons not an object", []byte(`{"x-reasons":["failed"],"x-actions":{},"paths":{}}`), livecontract.ErrMalformed},
		{"refusals not a list", []byte(`{"x-reasons":{"failed":{"status":500,"action":"retry"}},"x-actions":{"retry":"again"},"paths":{"/api":{"get":{"x-refusals":"failed"}}}}`), livecontract.ErrMalformed},
		{"unpublished refusal", []byte(`{"x-reasons":{"failed":{"status":500,"action":"retry"}},"x-actions":{"retry":"again"},"paths":{"/api":{"get":{"x-refusals":["less-busy"]}}}}`), livecontract.ErrMalformed},
		{"unpublished action", []byte(`{"x-reasons":{"failed":{"status":500,"action":"retry"}},"x-actions":{},"paths":{"/api":{"get":{"x-refusals":["failed"]}}}}`), livecontract.ErrMalformed},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			target := unreachable
			if item.body != nil {
				target, _ = serveContract(t, item.body, http.StatusOK)
			}
			_, err := readRefusals(context.Background(), target)
			if !errors.Is(err, item.want) {
				t.Errorf("reading gave %v, want %v", err, item.want)
			}
		})
	}

	refused, _ := serveContract(t, []byte(`{"service":"jellyscale","reason":"unavailable","action":"retry"}`), http.StatusServiceUnavailable)
	if _, err := readRefusals(context.Background(), refused); !errors.Is(err, livecontract.ErrUnreachable) {
		t.Errorf("a refused contract read gave %v, want %v", err, livecontract.ErrUnreachable)
	}
}

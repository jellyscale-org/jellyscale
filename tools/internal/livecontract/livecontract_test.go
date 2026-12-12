package livecontract

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

const servedContract = `{
  "x-reasons": {
    "machines-busy": {"status": 429, "action": "retry", "meaning": "workers are full"},
    "version-not-served": {"status": 404, "action": "ask-operator", "actions": ["ask-operator", "update-app"]}
  },
  "x-actions": {"retry": "try again", "ask-operator": "change something", "update-app": "update the app"},
  "paths": {
    "/api/v1/playbacks": {"post": {"operationId": "startPlayback", "x-refusals": ["machines-busy", "version-not-served"]}},
    "/api": {"get": {"operationId": "identity", "x-refusals": ["version-not-served"]}}
  }
}`

// serve answers one contract read and counts how many reads there were.
func serve(t *testing.T, body []byte, status int) (string, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != contractPath {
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

func TestReadPublishesReasonsActionsAndOperationRefusals(t *testing.T) {
	target, reads := serve(t, []byte(servedContract), http.StatusOK)
	contract, err := Read(context.Background(), target)
	if err != nil {
		t.Fatalf("reading a valid contract: %v", err)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("the contract was read %d times, want once", got)
	}
	busy, ok := contract.Reasons["machines-busy"]
	if !ok || busy.Status != 429 || busy.Action != "retry" || len(busy.Actions) != 0 {
		t.Errorf("machines-busy is %+v, want status 429 and action retry", busy)
	}
	missing, ok := contract.Reasons["version-not-served"]
	if !ok || missing.Status != 404 || missing.Action != "ask-operator" || len(missing.Actions) != 2 {
		t.Errorf("version-not-served is %+v, want status 404 and two actions", missing)
	}
	if contract.Actions["update-app"] != "update the app" {
		t.Errorf("actions are %v, want the published descriptions", contract.Actions)
	}
	if len(contract.Operations) != 2 {
		t.Fatalf("operations are %+v, want two", contract.Operations)
	}
	first, second := contract.Operations[0], contract.Operations[1]
	if first.ID != "startPlayback" || first.Method != "post" || first.Path != "/api/v1/playbacks" || len(first.Refusals) != 2 {
		t.Errorf("first operation is %+v, want startPlayback's refusals", first)
	}
	if second.ID != "identity" || second.Method != "get" || second.Path != "/api" || len(second.Refusals) != 1 || second.Refusals[0] != "version-not-served" {
		t.Errorf("second operation is %+v, want identity's refusal", second)
	}
}

func TestReadFailuresAreNamed(t *testing.T) {
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	unreachable := closed.URL
	closed.Close()

	cases := []struct {
		name string
		body []byte
		want error
	}{
		{"unreachable", nil, ErrUnreachable},
		{"no reasons", []byte(`{"x-actions":{"retry":"again"},"paths":{}}`), ErrMissingRefusals},
		{"no refusals", []byte(`{"x-reasons":{"failed":{"status":500,"action":"retry"}},"x-actions":{"retry":"again"},"paths":{}}`), ErrMissingRefusals},
		{"reasons not an object", []byte(`{"x-reasons":["failed"],"x-actions":{},"paths":{}}`), ErrMalformed},
		{"actions not an object", []byte(`{"x-reasons":{"failed":{"status":500,"action":"retry"}},"x-actions":[],"paths":{}}`), ErrMalformed},
		{"refusals not a list", []byte(`{"x-reasons":{"failed":{"status":500,"action":"retry"}},"x-actions":{"retry":"again"},"paths":{"/api":{"get":{"x-refusals":"failed"}}}}`), ErrMalformed},
		{"unpublished refusal", []byte(`{"x-reasons":{"failed":{"status":500,"action":"retry"}},"x-actions":{"retry":"again"},"paths":{"/api":{"get":{"x-refusals":["less-busy"]}}}}`), ErrMalformed},
		{"unpublished action", []byte(`{"x-reasons":{"failed":{"status":500,"action":"retry"}},"x-actions":{},"paths":{"/api":{"get":{"x-refusals":["failed"]}}}}`), ErrMalformed},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			target := unreachable
			if item.body != nil {
				target, _ = serve(t, item.body, http.StatusOK)
			}
			_, err := Read(context.Background(), target)
			if !errors.Is(err, item.want) {
				t.Errorf("reading gave %v, want %v", err, item.want)
			}
		})
	}

	refused, _ := serve(t, []byte(`{"service":"jellyscale","reason":"unavailable","action":"retry"}`), http.StatusServiceUnavailable)
	if _, err := Read(context.Background(), refused); !errors.Is(err, ErrUnreachable) {
		t.Errorf("a refused contract read gave %v, want %v", err, ErrUnreachable)
	}
}

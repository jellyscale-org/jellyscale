package probeclient

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSendRecordsTheSentAction: a refusal's status, reason and the
// action the server actually sent are recorded for the caller to check
// against the live contract.
func TestSendRecordsTheSentAction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusConflict)
		_, _ = writer.Write([]byte(`{"reason":"not-ready","action":"sign-in"}`))
	}))
	defer server.Close()
	api := NewClient(server.URL)
	got, err := api.Send(context.Background(), http.MethodPost, "/api/v1/playbacks", "token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != 409 || got.Action != "sign-in" {
		t.Errorf("answer %+v, want 409 with the sent action", got)
	}
	records := api.RefusalRecords()
	if len(records) != 1 || records[0].Status != 409 || records[0].Reason != "not-ready" || records[0].Action != "sign-in" {
		t.Errorf("records %+v, want the one refusal as sent", records)
	}
}

// TestFilmsCapStopsAnEndlessCursor: a list whose next cursor never ends
// stops at the page cap instead of looping forever.
func TestFilmsCapStopsAnEndlessCursor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"films":[{"id":"f1","name":"One"}],"next":"again"}`))
	}))
	defer server.Close()
	api := NewClient(server.URL)
	api.MaxFilmPages = 3
	_, err := api.Films(context.Background(), "token")
	if err == nil || !strings.Contains(err.Error(), "more than 3 pages") {
		t.Errorf("an endless cursor gave %v, want the page cap", err)
	}
}

// TestSendBoundsTheBody: an answer larger than the bound is truncated
// at it, never read whole.
func TestSendBoundsTheBody(t *testing.T) {
	big := fmt.Sprintf(`{"blob":"%s"}`, strings.Repeat("x", 9<<20))
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(big))
	}))
	defer server.Close()
	got, err := NewClient(server.URL).Send(context.Background(), http.MethodGet, "/api/v1/films", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Body) > 8<<20 {
		t.Errorf("body read %d bytes, want at most the 8 MiB bound", len(got.Body))
	}
}

// TestVersionedPaths: the client calls at the version it was set to —
// the one source of truth its callers check against the contract.
func TestVersionedPaths(t *testing.T) {
	var sawPath string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sawPath = request.URL.Path
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"films":[],"next":null}`))
	}))
	defer server.Close()
	api := NewClient(server.URL)
	api.Version = "v9"
	if _, err := api.Films(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if sawPath != "/api/v9/films" {
		t.Errorf("the client called %s, want /api/v9/films", sawPath)
	}
	method, path, found := OperationCall("startPlayback", "v9")
	if !found || method != "POST" || path != "/api/v9/playbacks" {
		t.Errorf("OperationCall gave %s %s (%t), want POST /api/v9/playbacks", method, path, found)
	}
}

// TestLoadTokenRefusesReadableByOthers: a token file any user can read
// is refused by name; an owner-only file loads.
func TestLoadTokenRefusesReadableByOthers(t *testing.T) {
	dir := t.TempDir()
	open := filepath.Join(dir, "open.token")
	if err := os.WriteFile(open, []byte("a-credential\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(open); err == nil || !strings.Contains(err.Error(), "readable by others") {
		t.Errorf("a world-readable token file gave %v, want refusal", err)
	}
	closed := filepath.Join(dir, "closed.token")
	if err := os.WriteFile(closed, []byte("a-credential\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := LoadToken(closed)
	if err != nil || token != "a-credential" {
		t.Errorf("an owner-only token file gave %q, %v", token, err)
	}
}

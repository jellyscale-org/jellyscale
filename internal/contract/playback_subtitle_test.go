package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAskAgainWithQuietDoesNotCountUnavailableRefusal(t *testing.T) {
	var logged lockedBuffer
	captureLog(t, &logged)
	server := readyServer(t)
	server.counter = newEventCounter(countWindow, nil)

	quietRec := httptest.NewRecorder()
	server.askAgainWith(quietRec, false)
	if quietRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("quiet status = %d, want 503", quietRec.Code)
	}
	if got := quietRec.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("quiet Retry-After = %q, want 1", got)
	}
	if got := quietRec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("quiet Cache-Control = %q, want private, no-store", got)
	}
	var body struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
		Action  string `json:"action"`
	}
	if err := json.Unmarshal(quietRec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode quiet body %q: %v", quietRec.Body.String(), err)
	}
	if body.Service != "jellyscale" || body.Reason != "unavailable" || body.Action != "retry" {
		t.Fatalf("quiet body = %+v, want jellyscale unavailable retry", body)
	}

	// Trigger one counted unavailable refusal and wait for the window flush so
	// both calls share the same flushed window; only the counted one appears.
	countedRec := httptest.NewRecorder()
	server.askAgain(countedRec)
	awaitLogLine(t, &logged, "with reason unavailable in the last minute.")

	out := logged.String()
	if count := strings.Count(out, "Refused 1 with reason unavailable in the last minute."); count != 1 {
		t.Fatalf("expected exactly 1 counted unavailable refusal, got %q", out)
	}
}

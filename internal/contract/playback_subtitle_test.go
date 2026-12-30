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

func TestSubtitlePreparingAndUnavailableResponses(t *testing.T) {
	var logged lockedBuffer
	captureLog(t, &logged)
	server := readyServer(t)
	server.counter = newEventCounter(countWindow, nil)

	prepRec := httptest.NewRecorder()
	server.subtitlePreparing(prepRec)
	if prepRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("subtitlePreparing status = %d, want 503", prepRec.Code)
	}
	if got := prepRec.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("subtitlePreparing Retry-After = %q, want 1", got)
	}
	if got := prepRec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("subtitlePreparing Cache-Control = %q, want private, no-store", got)
	}
	var prepBody struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
		Action  string `json:"action"`
	}
	if err := json.Unmarshal(prepRec.Body.Bytes(), &prepBody); err != nil {
		t.Fatalf("decode subtitlePreparing body %q: %v", prepRec.Body.String(), err)
	}
	if prepBody.Service != "jellyscale" || prepBody.Reason != "subtitle-preparing" || prepBody.Action != "retry" {
		t.Fatalf("subtitlePreparing body = %+v, want jellyscale subtitle-preparing retry", prepBody)
	}

	unavailRec := httptest.NewRecorder()
	server.subtitleUnavailable(unavailRec)
	if unavailRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("subtitleUnavailable status = %d, want 503", unavailRec.Code)
	}
	if got := unavailRec.Header().Values("Retry-After"); len(got) != 0 {
		t.Fatalf("subtitleUnavailable Retry-After = %v, want header omitted", got)
	}
	if got := unavailRec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("subtitleUnavailable Cache-Control = %q, want private, no-store", got)
	}
	var unavailBody struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
		Action  string `json:"action"`
	}
	if err := json.Unmarshal(unavailRec.Body.Bytes(), &unavailBody); err != nil {
		t.Fatalf("decode subtitleUnavailable body %q: %v", unavailRec.Body.String(), err)
	}
	if unavailBody.Service != "jellyscale" || unavailBody.Reason != "unavailable" || unavailBody.Action != "retry" {
		t.Fatalf("subtitleUnavailable body = %+v, want jellyscale unavailable retry", unavailBody)
	}

	awaitLogLine(t, &logged, "with reason unavailable in the last minute.")
	out := logged.String()
	if strings.Contains(out, "subtitle-preparing") {
		t.Fatalf("expected subtitle-preparing not to be counted in refusal logs, got %q", out)
	}
	if count := strings.Count(out, "Refused 1 with reason unavailable in the last minute."); count != 1 {
		t.Fatalf("expected exactly 1 counted unavailable refusal, got %q", out)
	}
}

package contract

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A panic after part of an answer was written is answered as a refusal, not as a success
// with a refusal inside it, and the crash is logged with a place. The failure line is
// written when its window ends, so the check waits for that line before it reads the log.
func TestPanicAfterPartialWriteIsARefusalAndAFailureLine(t *testing.T) {
	var lines lockedBuffer
	captureLog(t, &lines)
	register("panic-probe", func(_ *Server, writer http.ResponseWriter, _ *http.Request, _ map[string]string) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("part-of-an-answer"))
		panic("a value that must never reach a log or an answer")
	})
	t.Cleanup(func() { delete(handlers, "panic-probe") })

	server := testServer("panic-probe", "/panic")
	server.counter = newEventCounter(countWindow, nil)
	result := httptest.NewRecorder()
	server.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/panic", nil))
	if result.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", result.Code)
	}
	if strings.Contains(result.Body.String(), "part-of-an-answer") {
		t.Errorf("the answer holds the partial success: %q", result.Body.String())
	}
	if !strings.Contains(result.Body.String(), `"reason":"failed"`) && !strings.Contains(result.Body.String(), `"reason": "failed"`) {
		t.Errorf("the answer is not a failed refusal: %q", result.Body.String())
	}

	awaitLogLine(t, &lines, "in panic-probe")
	logged := lines.String()
	if !strings.Contains(logged, "Failed a crash at ") || !strings.Contains(logged, ".go:") {
		t.Errorf("no failure line naming the crash's location:\n%s", logged)
	}
	if !strings.Contains(logged, "in panic-probe: 1 in the last minute.") {
		t.Errorf("no failure line naming the operation:\n%s", logged)
	}
	if strings.Contains(logged, "a value that must never reach a log or an answer") {
		t.Errorf("the panic value reached the log:\n%s", logged)
	}
}

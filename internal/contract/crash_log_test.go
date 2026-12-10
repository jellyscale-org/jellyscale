package contract

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// countWindow stands in for the minute a count line aggregates, so a check sees its line at once.
const countWindow = 100 * time.Millisecond

// logWait ends a wait for a line the server writes on its own; it only ends a hang.
const logWait = time.Minute

// awaitLogLine waits until the log holds a line with text. A wrong build's first line comes at once,
// so the wait ends and the check reports what that line says.
func awaitLogLine(t *testing.T, logged *lockedBuffer, text string) {
	t.Helper()
	deadline := time.Now().Add(logWait)
	for !strings.Contains(logged.String(), text) {
		if time.Now().After(deadline) {
			t.Fatalf("no log line with %q within %v:\n%s", text, logWait, logged.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// siteOf records, in site, the file and line it is called from, and returns the value the
// handler panics with. Its call sits on the panic's own line, so site names the line that
// panics without any arithmetic on line numbers.
func siteOf(site *string) string {
	_, file, line, _ := runtime.Caller(1)
	*site = fmt.Sprintf("%s:%d", filepath.Base(file), line)
	return "test probe: a crash"
}

// A server counts its log lines over a minute unless told otherwise.
func TestCountedLinesAggregateOverAMinute(t *testing.T) {
	server := readyServer(t)
	if got := server.events().window; got != time.Minute {
		t.Errorf("counted lines aggregate over %v, want a minute", got)
	}
}

// A crash is logged once a window with every crash of that window counted, and the place
// it names is the handler's line, not the Go runtime's.
func TestACrashIsLoggedOnceAWindowWithEveryCrashAndItsPlace(t *testing.T) {
	var logged lockedBuffer
	captureLog(t, &logged)
	server := probeServer(t, "crash-count-probe", "/crash")
	server.counter = newEventCounter(countWindow, nil)
	var site string
	register("crash-count-probe", func(_ *Server, _ http.ResponseWriter, _ *http.Request, _ map[string]string) {
		panic(siteOf(&site))
	})

	for range 3 {
		server.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/crash", nil))
	}
	awaitLogLine(t, &logged, "in crash-count-probe:")

	want := fmt.Sprintf("Failed a crash at %s in crash-count-probe: 3 in the last minute.", site)
	if count := strings.Count(logged.String(), want); count != 1 {
		t.Errorf("%d lines %q, want one:\n%s", count, want, logged.String())
	}
}

// Refusals are counted in one line per window without recording what was asked for.
func TestRefusalsAreCountedWithoutRequestData(t *testing.T) {
	var logged lockedBuffer
	captureLog(t, &logged)
	server := readyServer(t)
	server.counter = newEventCounter(countWindow, nil)
	marker := "logprobe-refusal-marker"
	for range 3 {
		request := httptest.NewRequest(http.MethodGet, "/"+marker, nil)
		request.Header.Set("User-Agent", marker)
		server.ServeHTTP(httptest.NewRecorder(), request)
	}
	awaitLogLine(t, &logged, "with reason unknown-address in the last minute.")

	out := logged.String()
	if count := strings.Count(out, "Refused 3 with reason unknown-address in the last minute."); count != 1 {
		t.Errorf("%d lines count the three refusals, want one:\n%s", count, out)
	}
	if strings.Contains(out, marker) {
		t.Errorf("request text reached the log:\n%s", out)
	}
}

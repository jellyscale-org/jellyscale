//go:build integration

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

// logWait ends a wait for a line the server writes on its own. A count line is written when its
// minute ends, so a right build needs about a minute; ten minutes only ends a hang.
const logWait = 10 * time.Minute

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
	return "js301 probe: a crash"
}

// A crash is logged once a minute with every crash of that minute counted, and the place
// it names is the handler's line, not the Go runtime's (docs/design/JS-301.md, Logs).
func TestACrashIsLoggedOnceAMinuteWithEveryCrashAndItsPlace(t *testing.T) {
	var logged lockedBuffer
	captureLog(t, &logged)
	server := probeServer(t, "crash-count-probe", "/crash")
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

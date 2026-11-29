//go:build integration

package main_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// offsetZone is a zone whose offset is not zero, so a local time shows in a log line.
const offsetZone = "Asia/Kolkata"

// logWait ends a wait for a line the server writes on its own. A count line is written when its
// minute ends, so a right build needs about a minute; ten minutes only ends a hang.
const logWait = 10 * time.Minute

// awaitOutputLine waits until the server's output holds a line with text, and returns that line.
// A wrong build writes its first refusal line at once, so the wait ends and the check reports it.
func awaitOutputLine(t *testing.T, process *servertest.Process, text string) string {
	t.Helper()
	deadline := time.Now().Add(logWait)
	for {
		for _, line := range strings.Split(process.Out().String(), "\n") {
			if strings.Contains(line, text) {
				return line
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no output line with %q within %v; its output:\n%s", text, logWait, process.Out().String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Log times are UTC in ISO 8601, whatever zone the server runs in (docs/design/JS-301.md, Logs).
func TestLogTimesAreUTCISO8601(t *testing.T) {
	t.Parallel()
	if _, err := time.LoadLocation(offsetZone); err != nil {
		t.Fatalf("zone %s is not installed, so the check cannot run the server in it: %v", offsetZone, err)
	}
	db := servertest.NewDatabase(t)
	process, base := servertest.Serve(t, servertest.Env(db.Password, "TZ="+offsetZone), servertest.ConfigFile(t, servertest.Settings(t, db, "127.0.0.1:0")))
	servertest.Send(t, http.MethodGet, base+"/elsewhere", nil)

	var record map[string]any
	if err := json.Unmarshal([]byte(awaitOutputLine(t, process, "with reason unknown-address in the last minute.")), &record); err != nil {
		t.Fatalf("the refusal line is not a JSON record: %v", err)
	}
	stamp, _ := record["time"].(string)
	if !strings.HasSuffix(stamp, "Z") {
		t.Errorf("the log time %q is not UTC", stamp)
	}
	if _, err := time.Parse(time.RFC3339Nano, stamp); err != nil {
		t.Errorf("the log time %q is not ISO 8601: %v", stamp, err)
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Log times are UTC in ISO 8601, whatever zone the server runs in.
func TestLogTimesAreUTCISO8601(t *testing.T) {
	zone, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("a zone whose offset is not zero is not installed, so the check cannot run in it: %v", err)
	}
	previous := time.Local
	time.Local = zone
	t.Cleanup(func() { time.Local = previous })

	var out bytes.Buffer
	newLogger(&out).Info("a line")
	var record map[string]any
	if err := json.Unmarshal(out.Bytes(), &record); err != nil {
		t.Fatalf("the line is not a JSON record: %v: %s", err, out.String())
	}
	stamp, _ := record["time"].(string)
	if !strings.HasSuffix(stamp, "Z") {
		t.Errorf("the log time %q is not UTC", stamp)
	}
	if _, err := time.Parse(time.RFC3339Nano, stamp); err != nil {
		t.Errorf("the log time %q is not ISO 8601: %v", stamp, err)
	}
}

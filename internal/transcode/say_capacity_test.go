package transcode

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"jellyscale/internal/store"
)

// The start line is where an operator reads the worker's capacity while no
// process serves /metrics: it must name the figure, where it came from and the
// processors the worker may use, and the CPU quota that bounds it (0 for none), which tells a whole-quota start from a half one.
func TestTheWorkerSaysItsCapacityAndSourceAtStart(t *testing.T) {
	for _, tc := range []struct {
		name, source             string
		ceiling                  float64
		limited                  bool
		cores, processors, quota float64
	}{
		{name: "assumed", source: sourceAssumed, cores: 4, processors: 8},
		{name: "capped", source: sourceCeiling, ceiling: 2, cores: 2, processors: 8},
		{name: "whole quota", source: sourceAssumed, limited: true, cores: 8, processors: 8, quota: 8},
		{name: "capped quota", source: sourceCeiling, ceiling: 2, limited: true, cores: 2, processors: 8, quota: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			w := &Worker{ID: "w", Kernel: &fakeKernel{cpus: tc.processors, limited: tc.limited}, Cores: tc.ceiling,
				Segments: store.NewPosix(t.TempDir()), Log: slog.New(slog.NewJSONHandler(&output, nil))}
			w.SayCapacity()
			line := capacityLine(t, output.Bytes())
			if line["cores"] != tc.cores || line["source"] != tc.source || line["processors"] != tc.processors || line["quota"] != tc.quota {
				t.Errorf("start line has cores %v, source %v, processors %v, quota %v; want %v, %s, %v, %v",
					line["cores"], line["source"], line["processors"], line["quota"], tc.cores, tc.source, tc.processors, tc.quota)
			}
		})
	}
}

// capacityLine is the one start line, read as the operator's log handler writes it.
func capacityLine(t *testing.T, output []byte) map[string]any {
	t.Helper()
	for _, raw := range bytes.Split(bytes.TrimSpace(output), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatalf("a log line is not JSON: %s: %v", raw, err)
		}
		if record["msg"] == "transcode capacity" {
			return record
		}
	}
	t.Fatalf("no transcode capacity line in:\n%s", output)
	return nil
}

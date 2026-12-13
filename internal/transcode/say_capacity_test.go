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
// processors the worker may use.
func TestTheWorkerSaysItsCapacityAndSourceAtStart(t *testing.T) {
	for _, tc := range []struct {
		name, source      string
		ceiling           float64
		cores, processors float64
	}{
		{name: "assumed", source: sourceAssumed, cores: 4, processors: 8},
		{name: "capped", source: sourceCeiling, ceiling: 2, cores: 2, processors: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			w := &Worker{ID: "w", Kernel: &fakeKernel{cpus: tc.processors}, Cores: tc.ceiling,
				Segments: store.NewPosix(t.TempDir()), Log: slog.New(slog.NewJSONHandler(&output, nil))}
			w.SayCapacity()
			line := capacityLine(t, output.Bytes())
			if line["cores"] != tc.cores || line["source"] != tc.source || line["processors"] != tc.processors {
				t.Errorf("start line has cores %v, source %v, processors %v; want %v, %s, %v",
					line["cores"], line["source"], line["processors"], tc.cores, tc.source, tc.processors)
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

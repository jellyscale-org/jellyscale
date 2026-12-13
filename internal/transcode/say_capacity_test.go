package transcode

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"jellyscale/internal/store"
)

<// The start line is where an operator always reads the worker's capacity
// (/metrics serves it only where metricsListen is set): it must name the figure, where it came from and the
// processors the worker may use, the CPU quota or set that bounds it (0 for none), which tells a whole start from a half one,
// and which of them bounds it.
func TestTheWorkerSaysItsCapacityAndSourceAtStart(t *testing.T) {
	for _, tc := range []struct {
		name, source, kernelBound, bound string
		ceiling                          float64
		cores, processors, quota         float64
	}{
		{name: "assumed", source: sourceAssumed, bound: "none", cores: 4, processors: 8},
		{name: "capped", source: sourceCeiling, bound: "none", ceiling: 2, cores: 2, processors: 8},
		{name: "whole quota", source: sourceAssumed, kernelBound: boundQuota, bound: "quota", cores: 8, processors: 8, quota: 8},
		{name: "capped quota", source: sourceCeiling, kernelBound: boundQuota, bound: "quota", ceiling: 2, cores: 2, processors: 8, quota: 8},
		{name: "whole cpuset", source: sourceAssumed, kernelBound: boundCPUSet, bound: "cpuset", cores: 3, processors: 3, quota: 3},
		{name: "capped cpuset", source: sourceCeiling, kernelBound: boundCPUSet, bound: "cpuset", ceiling: 2, cores: 2, processors: 3, quota: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			w := &Worker{ID: "w", Kernel: &fakeKernel{cpus: tc.processors, bound: tc.kernelBound}, Cores: tc.ceiling,
				Segments: store.NewPosix(t.TempDir()), Log: slog.New(slog.NewJSONHandler(&output, nil))}
			w.SayCapacity()
			line := capacityLine(t, output.Bytes())
			if line["cores"] != tc.cores || line["source"] != tc.source || line["processors"] != tc.processors || line["quota"] != tc.quota || line["bound"] != tc.bound {
				t.Errorf("start line has cores %v, source %v, processors %v, quota %v, bound %v; want %v, %s, %v, %v, %s",
					line["cores"], line["source"], line["processors"], line["quota"], line["bound"], tc.cores, tc.source, tc.processors, tc.quota, tc.bound)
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

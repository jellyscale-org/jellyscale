package transcode

import (
	"math"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	playback "jellyscale/internal/spec"
)

// unhelpedSeries collects the worker's capacity metrics and returns the unhelped_jobs_total series by their labels.
func unhelpedSeries(t *testing.T, w *Worker) map[unhelpedKey]float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	w.collectCapacity(ch)
	close(ch)
	series := map[unhelpedKey]float64{}
	for metric := range ch {
		if metric.Desc() != unhelpedDesc {
			continue
		}
		var out dto.Metric
		if err := metric.Write(&out); err != nil {
			t.Fatal(err)
		}
		labels := map[string]string{}
		for _, label := range out.Label {
			labels[label.GetName()] = label.GetValue()
		}
		series[unhelpedKey{labels["reason"], labels["capacity"]}] = out.Counter.GetValue()
	}
	return series
}

func classCoresSeries(t *testing.T, w *Worker) map[string]float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	w.collectCapacity(ch)
	close(ch)
	series := map[string]float64{}
	for metric := range ch {
		if metric.Desc() != classCoresDesc {
			continue
		}
		var out dto.Metric
		if err := metric.Write(&out); err != nil {
			t.Fatal(err)
		}
		for _, label := range out.Label {
			if label.GetName() == "class" {
				series[label.GetValue()] = out.Gauge.GetValue()
			}
		}
	}
	return series
}

func TestTheWorkerServesItsClassRatingsOnMetrics(t *testing.T) {
	w, _ := declaredWorker(t, "4000", &fakeKernel{cpus: 4})
	w.heldCapacity()
	w.capacity.mu.Lock()
	w.capacity.heldClasses["live-tonemap-4k"] = 2.64
	w.capacity.mu.Unlock()
	got := classCoresSeries(t, w)
	if len(got) != len(playback.CapacityClasses()) {
		t.Fatalf("class gauges %v, want all %d classes", got, len(playback.CapacityClasses()))
	}
	if math.Abs(got["live-tonemap-4k"]-2.64) > 1e-9 {
		t.Errorf("live-tonemap-4k gauge %g, want 2.64", got["live-tonemap-4k"])
	}
	if got["live-sdr-hd"] != 4 {
		t.Errorf("live-sdr-hd gauge %g, want its start 4", got["live-sdr-hd"])
	}
}

// A slow job is counted under the source its worker's capacity had when it was counted, and a later move of the figure
// does not relabel it: the series that tells the operator to set worker.cores is not replaced by a learned one, which a rate
// would read as a counter reset. Mutant: the label taken from the worker's source at scrape time.
func TestASlowJobStaysCountedUnderTheSourceItHadWhenCounted(t *testing.T) {
	w := &Worker{Kernel: &fakeKernel{cpus: 4}}
	w.countUnhelped("lone_worker")
	before := unhelpedSeries(t, w)
	w.capacity.mu.Lock()
	w.capacity.source = sourceLearned // The worker has learned, a moment later.
	w.capacity.mu.Unlock()
	after := unhelpedSeries(t, w)
	if len(before) != 1 || before[unhelpedKey{"lone_worker", sourceAssumed}] != 1 || len(after) != 1 || after[unhelpedKey{"lone_worker", sourceAssumed}] != 1 {
		t.Fatalf("before the move %v, after it %v: the job counted under assumed stays there", before, after)
	}
	w.countUnhelped("lone_worker")
	if got := unhelpedSeries(t, w); got[unhelpedKey{"lone_worker", sourceAssumed}] != 1 || got[unhelpedKey{"lone_worker", sourceLearned}] != 1 || len(got) != 2 {
		t.Errorf("series %v: want the assumed one unchanged and a learned one for the job counted after the move", got)
	}
}

// A declared worker says where its capacity came from and is never counted as assumed.
func TestADeclaredWorkerReportsItsSourceAndIsNotAssumed(t *testing.T) {
	w, _ := declaredWorker(t, "2000", &fakeKernel{cpus: 12})
	w.heldCapacity() // A worker's first look is what initializes its capacity.
	ch := make(chan prometheus.Metric, 64)
	w.collectCapacity(ch)
	close(ch)
	sources := map[string]float64{}
	assumed := float64(-1)
	for metric := range ch {
		var out dto.Metric
		if err := metric.Write(&out); err != nil {
			t.Fatal(err)
		}
		switch metric.Desc() {
		case sourceDesc:
			for _, label := range out.Label {
				if label.GetName() == "source" {
					sources[label.GetValue()] = out.Gauge.GetValue()
				}
			}
		case assumedDesc:
			assumed = out.Gauge.GetValue()
		}
	}
	if sources[sourceDeclared] != 1 || sources[sourceAssumed] != 0 || sources[sourceCeiling] != 0 || sources[sourceLearned] != 0 {
		t.Errorf("source series %v, want declared 1 and the others 0", sources)
	}
	if assumed != 0 {
		t.Errorf("assumed gauge %v, want 0", assumed)
	}
}

// An operator who set worker.cores at or above the processors is told it is not counted, not asked to set it.
func TestTheNoteOfAnAssumedStartDoesNotAskForTheCeilingTheOperatorSet(t *testing.T) {
	for _, bound := range []string{boundNone, boundQuota, boundCPUSet} {
		if note := assumedNote(8, bound); !strings.Contains(note, "not counted") || strings.Contains(note, "set worker.cores") {
			t.Errorf("a ceiling at or above the CPUs, bound %q: %q", bound, note)
		}
		if note := assumedNote(0, bound); !strings.Contains(note, "set worker.cores") {
			t.Errorf("no ceiling, bound %q: %q", bound, note)
		}
	}
}

// An assumed start's note says which start it is: a CPU limit or CPU set counted whole, or half the processors without one.
func TestTheNoteOfAnAssumedStartSaysWhichStartItIs(t *testing.T) {
	if note := assumedNote(0, boundQuota); !strings.Contains(note, "CPU limit is counted whole") {
		t.Errorf("a quota: %q", note)
	}
	if note := assumedNote(0, boundCPUSet); !strings.Contains(note, "CPU set is counted whole") {
		t.Errorf("a CPU set: %q", note)
	}
	if note := assumedNote(0, boundNone); !strings.Contains(note, "half the processors") || strings.Contains(note, "nothing limits it") {
		t.Errorf("no quota: %q", note)
	}
}

// A figure that comes from Worker.Slots above the processors is told it is counted as written; every other start has no such note.
func TestTheStartLineSaysSlotsAboveTheProcessorsCountAsWritten(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cores     float64
		slots     int
		allotment float64
		note      bool
	}{
		{"slots above the processors", 0, 50, 4, true},
		{"slots at the processors", 0, 4, 4, false},
		{"slots below the processors", 0, 3, 4, false},
		{"slots above the processors beside worker.cores, which wins", 2.5, 50, 4, false},
		{"nothing declared", 0, 0, 4, false},
	} {
		if note := slotsNote(tc.cores, tc.slots, tc.allotment); (note != "") != tc.note || (tc.note && !strings.Contains(note, "even above the processors")) {
			t.Errorf("%s: note %q, want one: %v", tc.name, note, tc.note)
		}
	}
}

// /metrics tells a whole start from a half one: the quota gauge is the quota or CPU set that bounds the worker, 0 without
// one, while all read cores 8 and source assumed. Its series has no label, as before a CPU set counted.
func TestTheQuotaGaugeTellsAWholeQuotaStartFromAHalfStart(t *testing.T) {
	for _, tc := range []struct {
		kernel *fakeKernel
		quota  float64
	}{{&fakeKernel{cpus: 8, bound: boundQuota}, 8}, {&fakeKernel{cpus: 8, bound: boundCPUSet}, 8}, {&fakeKernel{cpus: 16}, 0}} {
		ch := make(chan prometheus.Metric, 64)
		(&Worker{Kernel: tc.kernel}).collectCapacity(ch)
		close(ch)
		found := false
		for metric := range ch {
			if metric.Desc() != quotaDesc {
				continue
			}
			var out dto.Metric
			if err := metric.Write(&out); err != nil {
				t.Fatal(err)
			}
			found = true
			if got := out.Gauge.GetValue(); got != tc.quota || len(out.GetLabel()) != 0 {
				t.Errorf("%v CPUs, bound %q: quota gauge %v, labels %v; want %v and none", tc.kernel.cpus, tc.kernel.bound, got, out.GetLabel(), tc.quota)
			}
		}
		if !found {
			t.Error("no quota gauge")
		}
	}
}

package transcode

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// The sampler logs why its samples are ignored (the result Observe returns) without a line a sample: one line when
// the reason changes, a summary every voidSummaryEvery while it lasts, and lines at least voidLogEvery apart.

func ignoredLines(text string) []string {
	var found []string
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "transcode capacity samples ignored") {
			found = append(found, line)
		}
	}
	return found
}

func voidWorker(text *bytes.Buffer) *Worker {
	return &Worker{Log: slog.New(slog.NewTextHandler(text, &slog.HandlerOptions{Level: slog.LevelInfo}))}
}

func TestIgnoredSamplesAreLoggedWhenTheReasonChangesAndSummarisedWhileTheyLast(t *testing.T) {
	var text bytes.Buffer
	w := voidWorker(&text)
	at := learnEpoch

	for range 50 {
		w.noteVoid(voidPaused, at)
		at = at.Add(sampleEvery)
	}
	if lines := ignoredLines(text.String()); len(lines) != 1 || !strings.Contains(lines[0], "reason=paused") || !strings.Contains(lines[0], "samples=1") {
		t.Fatalf("50 paused samples: lines %v, want one line for the onset, samples=1", lines)
	}

	for range 10 {
		w.noteVoid(voidNotCPUBound, at)
		at = at.Add(sampleEvery)
	}
	lines := ignoredLines(text.String())
	if len(lines) != 3 {
		t.Fatalf("the change to not_cpu_bound: lines %v, want the paused summary, then the not_cpu_bound onset", lines)
	}
	if !strings.Contains(lines[1], "reason=paused") || !strings.Contains(lines[1], "samples=49") {
		t.Errorf("the paused summary: %q, want the 49 samples since its onset line", lines[1])
	}
	if !strings.Contains(lines[2], "reason=not_cpu_bound") || !strings.Contains(lines[2], "samples=1") {
		t.Errorf("the not_cpu_bound onset: %q, want samples=1", lines[2])
	}

	w.noteVoid("", at) // Counting again, within voidLogEvery of the last line: no closing line yet.
	at = at.Add(90 * time.Second)
	if lines := ignoredLines(text.String()); len(lines) != 3 {
		t.Fatalf("samples counting again at once: lines %v, want still three", lines)
	}

	w.noteVoid(voidWarmup, at) // A new reason, past the least time between lines.
	at = at.Add(sampleEvery)
	w.noteVoid(voidWarmup, at)
	at = at.Add(voidSummaryEvery)
	w.noteVoid(voidWarmup, at) // Five minutes since the warm-up line spoke.
	lines = ignoredLines(text.String())
	if len(lines) != 5 {
		t.Fatalf("warm-up held for the summary span: lines %v, want its onset and one summary more", lines)
	}
	if !strings.Contains(lines[3], "reason=warm_up") || !strings.Contains(lines[3], "samples=1") {
		t.Errorf("the warm-up onset: %q, want samples=1", lines[3])
	}
	if !strings.Contains(lines[4], "reason=warm_up") || !strings.Contains(lines[4], "samples=2") {
		t.Errorf("the warm-up summary: %q, want the 2 samples since its onset line", lines[4])
	}

	w.noteVoid("", at.Add(sampleEvery)) // Caught up: nothing unspoken to close with.
	if lines := ignoredLines(text.String()); len(lines) != 5 {
		t.Errorf("samples counting again after the summary: lines %v, want still five", lines)
	}
}

func TestIgnoredSamplesThatFlapBetweenReasonsStayBounded(t *testing.T) {
	var text bytes.Buffer
	w := voidWorker(&text)
	reasons := []string{voidPaused, voidNotCPUBound}
	at := learnEpoch
	for i := range 21 {
		w.noteVoid(reasons[i%2], at)
		at = at.Add(sampleEvery)
	}
	if lines := ignoredLines(text.String()); len(lines) > 3 {
		t.Errorf("21 samples flapping between two reasons: %d lines %v, want at most 3 (one onset, and one change past voidLogEvery)", len(lines), lines)
	}
}

// A young job's samples are void for warm_up, and the sampler says so: driven through sampleCapacity, so the wiring
// from Observe's answer to the log is what is checked, not noteVoid alone. The job counts from its 15th second, so
// the remaining samples count and add no line.
func TestTheSamplerLogsWhyItsSamplesAreIgnored(t *testing.T) {
	var text bytes.Buffer
	w := voidWorker(&text)
	w.Kernel = starvedKernelOn(8)
	w.initCapacity()
	at := learnEpoch
	p := &progress{
		now:     func() time.Time { return at },
		began:   at.Add(-5 * time.Second),
		firstAt: at.Add(-5 * time.Second),
		samples: []sample{{film: 0, active: 0}, {film: 5, active: 5}},
	}
	w.live = map[int64]liveJob{1: {cost: 3.2, progress: p}}
	for i := range 10 {
		w.sampleCapacity(context.Background(), at.Add(time.Duration(i)*sampleEvery))
	}
	lines := ignoredLines(text.String())
	if len(lines) != 1 || !strings.Contains(lines[0], "reason=warm_up") {
		t.Fatalf("ten samples of a job in its warm-up, then counting: lines %v, want one line, reason=warm_up", lines)
	}
}

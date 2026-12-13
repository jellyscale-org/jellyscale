package transcode

import (
	"testing"
	"time"
)

// runnable reads a process's threads from synthetic schedstat readings (time on a CPU plus on a run queue, in ns).
func TestRunnableIsTheSumAndTheBusiestThreadOverTheWindow(t *testing.T) {
	at := learnEpoch
	reading := func(s, ns int64) schedReading { return schedReading{at.Add(time.Duration(s) * time.Second), ns} }
	threads := [][]schedReading{
		{reading(0, 0), reading(5, 4e9), reading(10, 9e9)}, // 0.9 of the window
		{reading(0, 1e9), reading(10, 3e9)},                // 0.2
		{reading(10, 5e9)},                                 // one reading: no window yet
	}
	sum, busiest, ok := runnable(threads)
	if !ok {
		t.Fatal("no window read")
	}
	wantNear(t, "sum", sum, 1.1, 1e-9)
	wantNear(t, "busiest", busiest, 0.9, 1e-9)
	if _, _, ok := runnable([][]schedReading{{reading(10, 5e9)}}); ok {
		t.Error("a process whose threads were read once has a window")
	}
}

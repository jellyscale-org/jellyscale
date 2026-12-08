package contract

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// countedLine is a log line less its count, which goes between the two parts.
// Nothing of what was asked for is in it, so there are only ever a few.
type countedLine struct {
	before string
	after  string
}

type eventCounter struct {
	mu     sync.Mutex
	counts map[countedLine]int
	window time.Duration
	log    *slog.Logger
}

func newEventCounter(window time.Duration, log *slog.Logger) *eventCounter {
	if window <= 0 {
		window = time.Minute
	}
	return &eventCounter{counts: map[countedLine]int{}, window: window, log: log}
}

func (c *eventCounter) countEvent(line countedLine) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts[line] == 0 {
		time.AfterFunc(c.window, func() { c.writeCount(line) })
	}
	c.counts[line]++
}

func (c *eventCounter) writeCount(line countedLine) {
	c.mu.Lock()
	count := c.counts[line]
	delete(c.counts, line)
	c.mu.Unlock()
	logger := c.log
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info(fmt.Sprintf("%s%d%s", line.before, count, line.after))
}

func (c *eventCounter) logRefusal(reason string) {
	c.countEvent(countedLine{before: "Refused ", after: " with reason " + reason + " in the last minute."})
}

func (c *eventCounter) logFailure(operation, cause string) {
	c.countEvent(countedLine{before: "Failed " + cause + " in " + operation + ": ", after: " in the last minute."})
}

var defaultCounter = newEventCounter(time.Minute, nil)

func logRefusal(reason string) { defaultCounter.logRefusal(reason) }

// LogFailure names a failure and the operation it happened in. Causes are from
// the fixed list in the design; a caller never passes a library error or a
// value from a request.
func LogFailure(operation, cause string) { defaultCounter.logFailure(operation, cause) }

// Location names the file and line where a failure was handled.
func Location() string {
	_, file, line, ok := runtime.Caller(1)
	if !ok {
		return "an unknown location"
	}
	return fmt.Sprintf("%s:%d", filepath.Base(file), line)
}

// CrashLocation names where a recovered panic happened. Only the deferred
// function that recovered it may call this: past that function and the
// runtime's own frames, the first frame is the one that panicked.
func CrashLocation() string {
	var programCounters [16]uintptr
	// Skipped: runtime.Callers, this function and the deferred one.
	count := runtime.Callers(3, programCounters[:])
	frames := runtime.CallersFrames(programCounters[:count])
	for {
		frame, more := frames.Next()
		inRuntime := strings.HasPrefix(frame.Function, "runtime.") || strings.HasPrefix(frame.Function, "internal/runtime/")
		if frame.Function != "" && !inRuntime {
			return fmt.Sprintf("%s:%d", filepath.Base(frame.File), frame.Line)
		}
		if !more {
			return "an unknown location"
		}
	}
}

package contract

import (
	"fmt"
	"log/slog"
	"os"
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

var (
	logMu  sync.Mutex
	counts = map[countedLine]int{}
)

// countWindow returns the aggregation window for counted log lines.
func countWindow() time.Duration {
	if raw := os.Getenv("JELLYSCALE_TEST_COUNT_WINDOW"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return time.Minute
}

// countEvent counts one event of a line. The first opens a minute, and when it
// ends the line is written once with every event of that minute.
// shortcut: a process that stops loses its open minute's counts; write them out
// when the server gets a graceful shutdown.
func countEvent(line countedLine) {
	logMu.Lock()
	defer logMu.Unlock()
	if counts[line] == 0 {
		time.AfterFunc(countWindow(), func() { writeCount(line) })
	}
	counts[line]++
}

func writeCount(line countedLine) {
	logMu.Lock()
	count := counts[line]
	delete(counts, line)
	logMu.Unlock()
	slog.Default().Info(fmt.Sprintf("%s%d%s", line.before, count, line.after))
}

func logRefusal(reason string) {
	countEvent(countedLine{before: "Refused ", after: " with reason " + reason + " in the last minute."})
}

// LogFailure names a failure and the operation it happened in. Causes are from
// the fixed list in the design; a caller never passes a library error or a
// value from a request.
func LogFailure(operation, cause string) {
	countEvent(countedLine{before: "Failed " + cause + " in " + operation + ": ", after: " in the last minute."})
}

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

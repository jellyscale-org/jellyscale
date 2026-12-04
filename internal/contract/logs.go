package contract

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"jellyscale/internal/safelog"
)

// countedLine is a log line less its count, which goes between the two parts.
// Nothing of what was asked for is in it, so there are only ever a few.
type countedLine struct {
	before string
	after  string
}

var (
	logMu        sync.Mutex
	counts       = map[countedLine]int{}
	countDetails = map[countedLine]*safelog.DetailList{}
)

// countEvent counts one event of a line. The first opens a minute, and when it
// ends the line is written once with every event of that minute.
// shortcut: a process that stops loses its open minute's counts; write them out
// when the server gets a graceful shutdown.
func countEvent(line countedLine, detail string) {
	logMu.Lock()
	defer logMu.Unlock()
	if counts[line] == 0 {
		time.AfterFunc(time.Minute, func() { writeCount(line) })
	}
	counts[line]++
	if detail != "" {
		bucket := countDetails[line]
		if bucket == nil {
			bucket = &safelog.DetailList{}
			countDetails[line] = bucket
		}
		bucket.Add(detail)
	}
}

func writeCount(line countedLine) {
	logMu.Lock()
	count := counts[line]
	bucket := countDetails[line]
	delete(counts, line)
	delete(countDetails, line)
	logMu.Unlock()
	message := fmt.Sprintf("%s%d%s", line.before, count, line.after)
	if bucket != nil {
		if detail := bucket.Format(); detail != "" {
			slog.Default().Info(message, "detail", detail)
			return
		}
	}
	slog.Default().Info(message)
}

func logRefusal(reason string) {
	countEvent(countedLine{before: "Refused ", after: " with reason " + reason + " in the last minute."}, "")
}

// LogFailure names a failure and the operation it happened in. Causes are from
// the fixed list in the design; a caller never passes a library error or a
// value from a request.
func LogFailure(operation, cause string) {
	LogFailureDetail(operation, cause, "")
}

// LogFailureDetail is LogFailure with a safe detail cause (from safelog) that
// is carried on the counted line when detailed logs are enabled.
func LogFailureDetail(operation, cause, detail string) {
	countEvent(countedLine{before: "Failed " + cause + " in " + operation + ": ", after: " in the last minute."}, detail)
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

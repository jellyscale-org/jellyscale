package contract

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// A log line is written at most once per key per minute. The count in the line
// is the count since the last line for that key: only the first event in a
// minute writes a line, and none of what was asked for is in the key.
type logKey struct {
	kind      string
	name      string
	operation string
}

var (
	logMu     sync.Mutex
	lastLines = map[logKey]time.Time{}
)

func logOnce(key logKey, message string) {
	now := time.Now()
	logMu.Lock()
	first, seen := lastLines[key]
	if seen && now.Sub(first) < time.Minute {
		logMu.Unlock()
		return
	}
	lastLines[key] = now
	logMu.Unlock()
	slog.Default().Info(message)
}

func logRefusal(reason string) {
	logOnce(logKey{kind: "refusal", name: reason}, fmt.Sprintf("Refused 1 with reason %s in the last minute.", reason))
}

// LogFailure names a failure and the operation it happened in. Causes are from
// the fixed list in the design; a caller never passes a library error or a
// value from a request.
func LogFailure(operation, cause string) {
	logOnce(logKey{kind: "failure", name: cause, operation: operation}, fmt.Sprintf("Failed %s in %s: 1 in the last minute.", cause, operation))
}

// Location names the file and line where a failure was handled.
func Location() string {
	return location(1)
}

// CrashLocation names the file and line of the first frame outside the
// contract edge, so a crash reports where it happened rather than where it was
// caught.
func CrashLocation() string {
	var programCounter [16]uintptr
	count := runtime.Callers(2, programCounter[:])
	frames := runtime.CallersFrames(programCounter[:count])
	for {
		frame, more := frames.Next()
		if !edgeFile(filepath.Base(frame.File)) {
			return fmt.Sprintf("%s:%d", filepath.Base(frame.File), frame.Line)
		}
		if !more {
			break
		}
	}
	return location(1)
}

func edgeFile(name string) bool {
	switch name {
	case "logs.go", "response.go", "router.go", "refusal.go", "server.go", "contract.go":
		return true
	}
	return false
}

func location(skip int) string {
	_, file, line, ok := runtime.Caller(skip + 1)
	if !ok {
		return "an unknown location"
	}
	return fmt.Sprintf("%s:%d", filepath.Base(file), line)
}

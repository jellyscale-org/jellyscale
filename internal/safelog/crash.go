package safelog

import (
	"fmt"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
)

const maxStackFrames = 8

// TypeName returns the Go type name of value, never its contents.
func TypeName(value any) string {
	if value == nil {
		return "nil"
	}
	return reflect.TypeOf(value).String()
}

// PanicCause describes a recovered panic value for the always-on crash field:
// a Go runtime.Error's own message, or only the Go type name for anything else.
func PanicCause(recovered any) string {
	if recovered == nil {
		return ""
	}
	if runtimeErr, ok := recovered.(runtime.Error); ok {
		return runtimeErr.Error()
	}
	return TypeName(recovered)
}

// CrashFrames returns up to 8 stack frames of a recovered panic as
// "file.go:line function" using base names only, never local file paths.
// Only the deferred function that called recover() should call CrashFrames.
func CrashFrames() string {
	var counters [32]uintptr
	// Skip runtime.Callers, CrashFrames and the deferred function.
	count := runtime.Callers(3, counters[:])
	frames := runtime.CallersFrames(counters[:count])
	var lines []string
	for len(lines) < maxStackFrames {
		frame, more := frames.Next()
		inRuntime := strings.HasPrefix(frame.Function, "runtime.") || strings.HasPrefix(frame.Function, "internal/runtime/")
		if frame.Function != "" && !inRuntime {
			lines = append(lines, fmt.Sprintf("%s:%d %s", filepath.Base(frame.File), frame.Line, path.Base(frame.Function)))
		}
		if !more {
			break
		}
	}
	return strings.Join(lines, "; ")
}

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

// TypeName returns the compile-time Go type name of value, never its contents.
func TypeName(value any) string {
	if value == nil {
		return "nil"
	}
	return reflect.TypeOf(value).String()
}

// PanicCause describes a recovered panic value safely: a fixed phrase for Go
// runtime errors, Cause for an error value, and only the Go type name for
// anything else.
func PanicCause(recovered any) string {
	if recovered == nil {
		return ""
	}
	if rtErr, ok := recovered.(runtime.Error); ok {
		return runtimeErrorPhrase(rtErr)
	}
	if err, ok := recovered.(error); ok {
		return Cause(err)
	}
	return TypeName(recovered)
}

func runtimeErrorPhrase(err runtime.Error) string {
	// Match Go runtime error prefixes to fixed phrases; never echo the message.
	text := strings.TrimPrefix(err.Error(), "runtime error: ")
	for _, entry := range runtimePhrases {
		if strings.HasPrefix(text, entry.prefix) {
			return entry.phrase
		}
	}
	return "runtime error (" + TypeName(err) + ")"
}

var runtimePhrases = []struct {
	prefix string
	phrase string
}{
	{"invalid memory address or nil pointer dereference", "nil pointer dereference"},
	{"index out of range", "index out of range"},
	{"slice bounds out of range", "slice bounds out of range"},
	{"integer divide by zero", "integer divide by zero"},
	{"send on closed channel", "send on closed channel"},
	{"close of closed channel", "close of closed channel"},
	{"close of nil channel", "close of nil channel"},
	{"assignment to entry in nil map", "assignment to entry in nil map"},
	{"interface conversion:", "interface type assertion failed"},
	{"makeslice:", "slice allocation out of range"},
	{"makemap:", "map allocation out of range"},
	{"makechan:", "channel allocation out of range"},
	{"negative shift amount", "negative shift amount"},
	{"concurrent map", "concurrent map access"},
}

// CrashFrames returns up to 8 stack frames of a recovered panic as
// "file.go:line function" using base names only, never local file paths.
// Only the deferred function that called recover() should call CrashFrames.
func CrashFrames() string {
	var pcs [32]uintptr
	// Skip runtime.Callers, CrashFrames and the deferred function.
	count := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:count])
	var out []string
	for len(out) < maxStackFrames {
		frame, more := frames.Next()
		inRuntime := strings.HasPrefix(frame.Function, "runtime.") || strings.HasPrefix(frame.Function, "internal/runtime/")
		if frame.Function != "" && !inRuntime {
			out = append(out, fmt.Sprintf("%s:%d %s", filepath.Base(frame.File), frame.Line, path.Base(frame.Function)))
		}
		if !more {
			break
		}
	}
	return strings.Join(out, "; ")
}

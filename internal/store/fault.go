package store

import (
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"jellyscale/internal/safelog"
)

// fault is a store's failure at a location. Its text names no key, endpoint,
// path or credential, and none of a library's error text leaves the store.
type fault struct {
	kind        error
	location    string
	cause       string // For the log: an errno's name or an HTTP status.
	status      int    // HTTP status code for Check start failures.
	s3Code      string // Safe-shaped S3 API error code for Check start failures.
	checkReason string // Fixed words or errno name for unreachable Check start failures.
	detail      string // Detailed error text from safelog.Detail, for detailed logs.
	also        error  // A plain sentinel the fault is too, such as io.ErrUnexpectedEOF.
}

func (failed *fault) Error() string {
	if failed.location == "" {
		return failed.kind.Error()
	}
	return failed.kind.Error() + " at location " + failed.location
}

func (failed *fault) Unwrap() []error {
	if failed.also == nil {
		return []error{failed.kind}
	}
	return []error{failed.kind, failed.also}
}

// report logs a fault, and returns it. A key that is not there is an answer, not a fault.
func report(failed *fault) *fault {
	if failed.kind == ErrNotFound {
		return failed
	}
	if count, detail := lines.due(failed.location+"\x00"+failed.kind.Error(), 1, failed.detail); count > 0 {
		slog.Warn(fmt.Sprintf("Store %s at location %s: %d in the last minute; last cause %s.", faultName(failed.kind), failed.location, count, failed.cause),
			"detail", detail)
	}
	return failed
}

func faultName(kind error) string {
	switch kind {
	case ErrBadKey:
		return "bad-key"
	case ErrUnreachable:
		return "unreachable"
	case ErrTimeout:
		return "timeout"
	case ErrRefused:
		return "refused"
	case ErrInterrupted:
		return "interrupted"
	case ErrChanged:
		return "changed"
	}
	return "failed"
}

// reportSkipped logs how many entries of each kind a listing skipped.
func reportSkipped(location string, skipped []Skipped) {
	kinds := map[string]int{}
	for _, entry := range skipped {
		kinds[entry.Kind]++
	}
	for kind, found := range kinds {
		if count, _ := lines.due(location+"\x00skipped\x00"+kind, found, ""); count > 0 {
			slog.Warn(fmt.Sprintf("Skipped %d entries of kind %s in location %s.", count, kind, location))
		}
	}
}

// throttle keeps each log line to one a minute.
type throttle struct {
	mu      sync.Mutex
	tallies map[string]*tally
}

type tally struct {
	logged  time.Time
	pending int
	details safelog.DetailList
}

var lines = &throttle{tallies: map[string]*tally{}}

// due counts events under a line, and returns how many its next log is for: 0
// while one was logged within the last minute.
// shortcut: events held back are logged with the next one after the minute, not
// at its end; add a timer if an operator needs the last count of a burst.
func (limiter *throttle) due(line string, events int, detail string) (int, string) {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	counted := limiter.tallies[line]
	if counted == nil {
		counted = &tally{}
		limiter.tallies[line] = counted
	}
	counted.pending += events
	counted.details.Add(detail)
	if time.Since(counted.logged) < time.Minute {
		return 0, ""
	}
	count := counted.pending
	formatted := counted.details.Format()
	counted.logged, counted.pending, counted.details = time.Now(), 0, safelog.DetailList{}
	return count, formatted
}

// whole is a body of left bytes: it ends there, and one that ends before them
// is cut, which SeaweedFS's cut GETs would not otherwise say.
type whole struct {
	io.ReadCloser
	left     int64
	location string
}

func (body *whole) Read(buffer []byte) (int, error) {
	if body.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(buffer)) > body.left {
		buffer = buffer[:body.left]
	}
	count, err := body.ReadCloser.Read(buffer)
	body.left -= int64(count)
	if err == io.EOF && body.left > 0 {
		err = cut(body.location, io.ErrUnexpectedEOF)
	}
	return count, err
}

// cut is a body that stopped partway, which a Reader resumes. It is logged only
// if the Reader gives up on it.
func cut(location string, how error) *fault {
	return &fault{kind: ErrInterrupted, location: location, cause: "the body was cut", also: how}
}

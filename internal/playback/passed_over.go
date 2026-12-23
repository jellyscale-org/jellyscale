package playback

import (
	"context"
	"strings"
)

// notes is what a decision passed over on its way, for the record of it. The
// decision writes to it and never reads it, so keeping notes changes no Play.
// Only the goroutine deciding writes them: lock them before versions are
// weighed concurrently.
type notes struct {
	passed   map[[2]string]string        // why, by version and way
	failures map[string]reencodeFailures // by version
}

type notesKey struct{}

// explaining keeps the notes of the decision made on the context.
func explaining(ctx context.Context) context.Context {
	return context.WithValue(ctx, notesKey{}, &notes{passed: map[[2]string]string{}, failures: map[string]reencodeFailures{}})
}

// notesOn is the notes kept on the context, empty ones when none are.
func notesOn(ctx context.Context) *notes {
	if seen, ok := ctx.Value(notesKey{}).(*notes); ok {
		return seen
	}
	return &notes{}
}

// passedOver notes why a version was not sent one way.
func passedOver(ctx context.Context, versionID, way, why string) {
	if seen := notesOn(ctx); seen.passed != nil {
		seen.passed[[2]string{versionID, way}] = dashed(why)
	}
}

// dashed writes a published cause code as the record's other reasons are written.
func dashed(code string) string { return strings.ReplaceAll(code, "_", "-") }

// failuresSeen notes the re-encodes of a version the device is not sent again.
func failuresSeen(ctx context.Context, versionID string, failures reencodeFailures) {
	if seen := notesOn(ctx); seen.failures != nil {
		seen.failures[versionID] = failures
	}
}

// noted is why the way, or the family of ways it is one of, was passed over:
// "live h264 sdr 1920x1080" is also noted as "live h264 sdr" or "live".
func (seen *notes) noted(versionID, way string) string {
	for {
		if why := seen.passed[[2]string{versionID, way}]; why != "" {
			return why
		}
		cut := strings.LastIndexByte(way, ' ')
		if cut < 0 {
			return ""
		}
		way = way[:cut]
	}
}

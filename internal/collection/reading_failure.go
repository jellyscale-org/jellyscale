package collection

import (
	"errors"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

const (
	readerRetry    = time.Minute
	readerMaxRetry = 24 * time.Hour
)

// retryDelay is how long a failed reading waits: a minute, doubling to a day, so
// a file that takes its worker down is still tried without being hammered.
func retryDelay(attempts int) time.Duration {
	delay := readerRetry
	for range min(max(attempts-1, 0), 11) {
		delay = min(delay*2, readerMaxRetry)
	}
	return delay
}

// raisedLimits names each limit a build reads further within, because it raised
// it or needs less of it, with the number of that change, each higher than the
// one before. A reading that hit the limit before is read again, and a copy it
// kept from being fingerprinted is checked again.
// A build that raises what is read of a description or an index names
// "requests" or "bytes", and "keyframes" and "image cue points" with them.
var raisedLimits = map[string]int64{
	// The sound tracks of a film with many are read together, not one by one.
	"requests": 1,
}

// limitsRevision is what is stored with a reading concluded under these limits.
func limitsRevision() (latest int64) {
	for _, raise := range raisedLimits {
		latest = max(latest, raise)
	}
	return latest
}

type namedLimit interface{ Limit() string }

// readingFailure is the reason of a failure that was not the store's, and the
// limit when it was one of ours. Only a probe that says the data is invalid
// blames the file.
func readingFailure(err error) (reason, limit string) {
	var ours namedLimit
	if errors.As(err, &ours) {
		return "over-limit", ours.Limit()
	}
	if errors.Is(err, library.ErrInvalidData) {
		return "not-a-video", ""
	}
	return "read-failed", ""
}

// retriedOnItsOwn says whether a failure is tried again without the file
// changing: a tool that failed for no reason we know, and our own time and
// memory limits. A file that cannot be read is remembered until the file
// changes, and a limit that is ours until it is raised.
func retriedOnItsOwn(reason, limit string) bool {
	switch reason {
	case "read-failed":
		return true
	case "over-limit":
		return limit == "time" || limit == "memory"
	}
	return false
}

// storeReason is a store's fault in the reason a copy holds, or "" when the
// failure was not the store's.
func storeReason(err error) string {
	switch {
	case errors.Is(err, store.ErrRefused):
		return "store-refused"
	case errors.Is(err, store.ErrTimeout):
		return "store-timeout"
	case errors.Is(err, store.ErrInterrupted):
		return "cut-short"
	case errors.Is(err, store.ErrChanged), errors.Is(err, store.ErrNotFound):
		return "changed"
	case errors.Is(err, store.ErrFailed), errors.Is(err, store.ErrUnreachable):
		return "store-failed"
	}
	return ""
}

// faultLimit names the limit of a fault recorded on a file rather than on its
// reading: time is the only one of ours that ends an attempt before anything of
// the file is concluded.
func faultLimit(reason string) string {
	if reason == "over-limit" {
		return "time"
	}
	return ""
}

// storeWords are a store's fault in the operator's words.
func storeWords(reason string) string {
	switch reason {
	case "store-refused":
		return "the store refused access"
	case "store-timeout":
		return "the store did not answer in time"
	case "cut-short":
		return "the read was cut short"
	case "changed":
		return "it changed while it was read"
	}
	return "the store failed"
}

// failureWords are why a file could not be read, in the operator's words, and
// what happens next.
func failureWords(reason, limit string) (words, next string) {
	const (
		untilChanged = "It is not read again until the file changes."
		again        = "It is tried again."
	)
	switch reason {
	case "not-a-video":
		return "it is not a video that can be read", untilChanged
	case "no-picture":
		return "it has no picture", untilChanged
	case "over-limit":
		words = "reading it passes jellyscale's limit"
		if limit != "" {
			words += " on " + limit
		}
		words += "; this does not mean the file is damaged"
		if retriedOnItsOwn(reason, limit) {
			return words, again
		}
		return words, "It is read again when the limit is raised."
	case "store-refused", "store-timeout", "cut-short", "changed", "store-failed":
		return storeWords(reason), again
	}
	return "reading it failed", again
}

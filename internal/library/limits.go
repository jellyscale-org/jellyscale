package library

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"unicode/utf8"

	"jellyscale/internal/mediatool"
)

// ErrInvalidData is a reading probe that ran to its end and said the file's data
// is invalid. It is the only tool failure that is the file's doing.
var ErrInvalidData = errors.New("the file's data is invalid")

// Limit says one of jellyscale's own bounds ended a reading, and which one. It
// is never a finding that the file is damaged.
type Limit struct {
	What string
	// description marks the bound on what is read of a film's description and
	// index. An index that passes it is left out, and the film is read.
	description bool
}

func (limit *Limit) Error() string {
	return fmt.Sprintf("a reading passes jellyscale's limit on %s", limit.What)
}

// Limit names the bound for the reading the collection stores.
func (limit *Limit) Limit() string { return limit.What }

const (
	// maxTracks is the most streams, tracks and attachments together, a file
	// may hold.
	maxTracks = 1_024

	// An index past its limit is not kept, and everything else of the film is.
	keyframeLimit = "keyframes"
	imageCueLimit = "image cue points"

	// firstFrameLimit is how far in the reader looks for the picture's first
	// frame, in packets.
	firstFrameLimit = "packets before the first picture"
)

// The most entries each index may hold. Variables for the tests.
var (
	maxKeyframes      = 2_000_000
	maxImageCuePoints = 2_000_000
)

// maxNameBytes is the most of a title, name, language or attachment name that is
// kept; the rest is cut at a character boundary and reported.
const maxNameBytes = 1 << 10

// memoryWords are what a tool says when it could not allocate what it needed:
// the address-space bound a reading probe runs under, or a library it could not
// load. ffprobe may still exit 0 after one of these.
var memoryWords = []string{
	"Cannot allocate memory",
	"Out of memory",
	"failed to allocate",
	"thread_get_buffer() failed",
	"failed to map segment",
	"error while loading shared libraries",
}

// readingRun says why a run of a reading probe came to nothing. Our own bounds
// come first, then the tool's memory, and only a tool that ran to its end saying
// the data is invalid blames the file. err is nil when the tool exited 0, which
// it may do after failing to allocate.
func readingRun(tool string, res mediatool.Result, err error) error {
	switch {
	case err != nil && errors.Is(err, mediatool.ErrOutput):
		return &Limit{What: "tool output"}
	case err != nil && errors.Is(err, mediatool.ErrStalled):
		return &Limit{What: "time"}
	case strings.Contains(string(res.Stderr), "exceeds max_streams"):
		// Said before ffmpeg's "Cannot allocate memory", which is not why.
		return &Limit{What: "tracks"}
	case outOfMemory(res):
		return &Limit{What: "memory"}
	case invalidData(err, res):
		return fmt.Errorf("%w: %s", ErrInvalidData, strings.TrimSpace(string(res.Stderr)))
	case err != nil:
		return fmt.Errorf("%s: %w: %s", tool, err, strings.TrimSpace(string(res.Stderr)))
	}
	return nil
}

// pastLimit says whether err is our limit on what, and not any other bound.
func pastLimit(err error, what string) bool {
	var limit *Limit
	return errors.As(err, &limit) && limit.What == what
}

// limitName is which of our limits err is, "" for any other failure.
func limitName(err error) string {
	var limit *Limit
	if errors.As(err, &limit) {
		return limit.What
	}
	return ""
}

// pastDescriptionBounds says whether err is the bound on what an attempt reads
// of a film's description and index.
func pastDescriptionBounds(err error) bool {
	var limit *Limit
	return errors.As(err, &limit) && limit.description
}

// outOfMemory says whether the tool said it could not allocate, whatever its
// exit status.
func outOfMemory(res mediatool.Result) bool {
	for _, words := range memoryWords {
		if strings.Contains(string(res.Stderr), words) {
			return true
		}
	}
	return false
}

// invalidData says whether the tool ran to its end with exit status 1, saying
// the file's data is invalid. Any other ending, a kill by a signal included,
// says nothing about the file.
func invalidData(err error, res mediatool.Result) bool {
	var exited *exec.ExitError
	return mediatool.FileFailure(err) && errors.As(err, &exited) && exited.ExitCode() == 1 &&
		strings.Contains(string(res.Stderr), "Invalid data found when processing input")
}

// cutName makes text from a file valid and free of NUL, and cuts it to
// maxNameBytes at a character boundary. cut says the rest was dropped, so the
// reading can report it.
func cutName(name string) (string, bool) {
	if at := strings.IndexByte(name, 0); at >= 0 {
		name = name[:at]
	}
	name = strings.ToValidUTF8(name, "\uFFFD")
	if len(name) <= maxNameBytes {
		return name, false
	}
	cut := maxNameBytes
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut], true
}

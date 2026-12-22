package transcode

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// A read that failed because of the track itself ends the job for good, which the viewer is told as
// "the track is unavailable"; one the store or the database failed is tried again at the next ask.
func TestFilmsOwnMarksTheReadsTheTrackCaused(t *testing.T) {
	for _, own := range []error{library.ErrBlockTooLarge, library.ErrLookbackLimit, library.ErrUnknownPicture, library.ErrDamagedTrack, subtitles.ErrDecodedBudgetExceeded} {
		got := filmsOwn(fmt.Errorf("window 3: %w", own))
		if !errors.Is(got, subtitles.ErrBadFile) || !errors.Is(got, own) {
			t.Errorf("%v: got %v, want the film's fault (%v) that still says why", own, got, subtitles.ErrBadFile)
		}
	}
	for _, transient := range []error{store.ErrUnreachable, store.ErrTimeout, context.DeadlineExceeded, errors.New("a connection reset")} {
		if got := filmsOwn(transient); got != transient || errors.Is(got, subtitles.ErrBadFile) {
			t.Errorf("%v: got %v, want it unchanged and not the film's fault", transient, got)
		}
	}
}

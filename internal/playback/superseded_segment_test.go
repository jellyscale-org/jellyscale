package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"jellyscale/internal/transcode"
)

// A segment the player gave up on by seeking elsewhere is asked again where it
// landed, and is no segment that could not be had: seeking is no fault to warn of.
func TestASegmentTheViewerSeekedAwayFromIsAskedAgainWithoutAWarning(t *testing.T) {
	for _, row := range []struct {
		name  string
		err   error
		warns int
	}{
		{"the viewer asked for another segment", transcode.ErrSuperseded, 0},
		{"a segment that could not be had", errors.New("boom"), 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			var got error
			lines := logged(t, func() {
				got = (&Service{}).segmentFailed(context.Background(), Link{}, pictureStream, PlanStream{}, segmentAsk{begin: time.Now(), expired: make(chan struct{})}, row.err)
			})
			if !errors.Is(got, WaitAgain) {
				t.Errorf("the request ended as %v, want WaitAgain", got)
			}
			if len(lines) != row.warns {
				t.Errorf("%d lines logged %v, want %d", len(lines), lines, row.warns)
			}
		})
	}
}

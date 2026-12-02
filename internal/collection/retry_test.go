package collection

import (
	"testing"
	"time"
)

// A failed reading waits a minute, doubles, and stops at a day, so a file that
// takes its worker down is still tried without being hammered.
func TestAFailedReadWaitsFromOneMinuteDoublingToADay(t *testing.T) {
	for _, each := range []struct {
		attempts int
		want     time.Duration
	}{
		{1, time.Minute},
		{2, 2 * time.Minute},
		{3, 4 * time.Minute},
		{11, 1024 * time.Minute},
		{12, 24 * time.Hour},
		{30, 24 * time.Hour},
	} {
		if got := retryDelay(each.attempts); got != each.want {
			t.Errorf("after %d attempts a retry is %v ahead; want %v", each.attempts, got, each.want)
		}
	}
}

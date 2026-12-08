package transcode

import (
	"testing"
	"time"
)

// The made store is the cause only when the pieces reached it under real time and well behind ffmpeg's speed. Pieces
// that kept up are the machine's, whatever ffmpeg's speed says, and a job that stored nothing never met the made
// location.
func TestTheMadeStoreIsTheCauseOnlyWhenThePiecesFellBehind(t *testing.T) {
	for _, tc := range []struct {
		name    string
		made    int
		running float64
		speed   float64
		store   bool
	}{
		{"pieces at real time while ffmpeg is faster", 10, 40, 2, false},
		{"pieces under real time and well behind ffmpeg", 4, 20, 2, true},
		{"a slow machine", 4, 20, 0.8, false},
		{"nothing stored", 0, 20, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := storeIsTheCause(tc.made, tc.running, tc.speed); got != tc.store {
				t.Errorf("storeIsTheCause(%d pieces, %v s, %v speed) = %v, want %v", tc.made, tc.running, tc.speed, got, tc.store)
			}
		})
	}
}

// A job whose ffmpeg has stalled is the machine's, even when its pieces are far behind what ffmpeg had made: the store
// did not slow it, the stall did. A fast ffmpeg whose pieces linger is the made location's.
func TestAStalledFfmpegIsNotBlamedOnTheMadeStore(t *testing.T) {
	at := time.Unix(0, 0)
	stalled := &progress{now: func() time.Time { return at }, began: at}
	stalled.add(0)
	at = at.Add(5 * time.Second)
	stalled.add(20)
	at = at.Add(30 * time.Second)
	if got := (&Worker{}).storeCause(claimed{Start: 0, progress: stalled}, 1); got != "" {
		t.Errorf("a stalled ffmpeg's store cause = %q, want the machine's", got)
	}

	at = time.Unix(0, 0)
	fast := &progress{now: func() time.Time { return at }, began: at}
	fast.add(0)
	at = at.Add(5 * time.Second)
	fast.add(20)
	if got := (&Worker{}).storeCause(claimed{Start: 0, progress: fast}, 1); got != "store" {
		t.Errorf("a fast ffmpeg whose pieces linger store cause = %q, want store", got)
	}
}

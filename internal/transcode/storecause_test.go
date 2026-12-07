package transcode

import "testing"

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

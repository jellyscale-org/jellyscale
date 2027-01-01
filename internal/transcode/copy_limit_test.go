package transcode

import (
	"testing"
	"time"
)

// A job is stopped when it makes no segment for a while. A copy held to a read
// limit is allowed the time to read a far larger segment than usual on top.
func TestACopyHeldToALimitIsGivenTimeToReadASegment(t *testing.T) {
	w := &Worker{ReadLimits: map[string]int64{"nas": 1_000_000}}
	const size, segments = 90_000_000_000, 1200 // 75 MB an average segment: 75 s at 1 MB/s.
	for _, c := range []struct {
		name     string
		job      claimed
		location string
		want     time.Duration
	}{
		{"a copy on limited storage", claimed{Prepare: true}, "nas", 630 * time.Second},
		{"a copy elsewhere", claimed{Prepare: true}, "local", 30 * time.Second},
		{"a viewer's conversion", claimed{}, "nas", 30 * time.Second},
	} {
		if got := w.stallAfter(c.job, c.location, size, segments); got != c.want {
			t.Errorf("%s stalls after %v, want %v", c.name, got, c.want)
		}
	}
}

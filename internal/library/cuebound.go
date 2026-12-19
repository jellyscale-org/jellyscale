package library

import (
	"cmp"
	"math"
	"slices"

	"jellyscale/internal/media"
)

// A cuePoint is a keyframe of the picture as the Cues list it: when, in ticks,
// and where its block lies in the file.
type cuePoint struct{ at, position int64 }

// cueBound is a bound on a Matroska film's peak from its Cues alone: never under
// the packets' own peak, and often well over it. Between two cue points lie the
// bytes of every track for that stretch of the picture. A window that starts in
// a stretch ends before the first cue point a window's length past the next
// stretch, so the bytes from the cue point before the stretch to the one after
// that stand over every window that starts in it. The heaviest of those is the
// bound.
//
// The extra stretch on each side is the margin: packets are written in decode
// order, not the order they are shown; a cue point may name a cluster rather
// than the block in it; and a muxer may write an audio packet a little before or
// after the video packet of its time. A film whose packets lie further from
// their cue points than a stretch of the picture is not bounded by this, which
// docs/engine/copy.md says: the packets' own peak, read in the background,
// replaces the bound.
//
// points are in any order, and end is where the last stretch ends. Cues that
// do not give a consistent layout give the whole file as the bound, which is over
// any window of it. Cues with no points are not measured.
func cueBound(points []cuePoint, end, size int64) media.Peak {
	if len(points) == 0 || size < 0 || size > math.MaxInt64/peakBitsPerByte {
		return media.Peak{}
	}
	whole := media.Peak{Bps: size * peakBitsPerByte, VideoBps: size * peakBitsPerByte}
	if end < 0 || end > size {
		return whole
	}
	slices.SortStableFunc(points, func(a, b cuePoint) int { return cmp.Compare(a.at, b.at) })

	// Keyframes at one position share their bytes: they are one stretch, which
	// starts at the first of them.
	var times, spans []int64
	var last int64
	for _, point := range points {
		if point.at < 0 || point.at > maxPeakTicks || point.position < last || point.position > end {
			return whole
		}
		if len(times) > 0 && point.position == last {
			continue
		}
		if len(times) > 0 {
			spans = append(spans, point.position-last)
		}
		times, last = append(times, point.at), point.position
	}
	spans = append(spans, end-last)

	// before[i] is the bytes of the stretches before the i-th.
	before := make([]int64, len(spans)+1)
	for index, span := range spans {
		before[index+1] = before[index] + span
	}
	var heaviest int64
	reaching := 0 // The last stretch that begins before this one's window can end.
	for index := range times {
		limit := int64(math.MaxInt64)
		if index+1 < len(times) {
			limit = times[index+1] + peakWindow*ticksPerSecond
		}
		for reaching+1 < len(times) && times[reaching+1] < limit {
			reaching++
		}
		from, to := max(index-1, 0), min(reaching+1, len(times)-1)
		heaviest = max(heaviest, before[to+1]-before[from])
	}
	heaviest = min(heaviest, size)
	return media.Peak{Bps: heaviest * peakBitsPerByte, VideoBps: heaviest * peakBitsPerByte}
}

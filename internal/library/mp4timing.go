package library

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// ffprobe takes chapter starts from the track's rebuilt sample index, so edit
// lists move those index timestamps rather than merely offsetting the result.
func mp4ChapterIndex(trak []byte, count int, scale, movieScale int64) ([]indexedSample, error) {
	dts, err := mp4DecodeTimes(mp4SampleTable(trak), count)
	if err != nil {
		return nil, err
	}
	elst := inside(inside(trak, "edts"), "elst")
	if elst == nil {
		index := make([]indexedSample, count)
		for sample, timestamp := range dts {
			index[sample] = indexedSample{source: sample, timestamp: timestamp}
		}
		return index, nil
	}
	if movieScale <= 0 {
		return nil, errInvalidMP4
	}
	edits, err := readMP4Edits(elst)
	if err != nil {
		return nil, err
	}
	reader := newOffsets(inside(mp4SampleTable(trak), "ctts"))
	composition := make([]int64, count)
	minimum := int64(0)
	for sample := range composition {
		composition[sample] = reader.at(uint32(sample + 1))
		minimum = min(minimum, composition[sample])
	}
	shift := int64(0)
	if minimum < 0 {
		shift = -minimum
	}
	sync, err := mp4SyncSamples(mp4SampleTable(trak), count)
	if err != nil {
		return nil, err
	}
	var index []indexedSample
	var timeline int64
	for _, edit := range edits {
		start := timeline - shift
		duration, err := rescaleMedia(edit.duration, scale, movieScale)
		if err != nil {
			return nil, err
		}
		nextTimeline, ok := addMedia(timeline, duration)
		if !ok {
			return nil, errInvalidMP4
		}
		timeline = nextTimeline
		if edit.mediaTime < 0 {
			continue
		}
		editEnd, ok := addMedia(edit.mediaTime, duration)
		if !ok {
			return nil, errInvalidMP4
		}
		first, ok := previousSync(dts, composition, shift, sync, edit.mediaTime)
		if !ok {
			return nil, errInvalidMP4
		}
		counter := start
		encountered := false
		var discarded []int
		var durations []int64
		for sample := first; sample < count; sample++ {
			frameDuration := duration
			if sample+1 < count {
				frameDuration = dts[sample+1] - dts[sample]
				if frameDuration < 0 {
					return nil, errInvalidMP4
				}
			}
			cts, ok := addMedia(dts[sample], shift)
			if !ok {
				return nil, errInvalidMP4
			}
			cts, ok = addMedia(cts, composition[sample])
			if !ok {
				return nil, errInvalidMP4
			}
			insideEdit := cts >= edit.mediaTime && cts < editEnd
			if insideEdit && !encountered {
				// The samples before the edit count back from its start, and
				// leave the edit's own clock where it was.
				back := counter
				for position := len(discarded) - 1; position >= 0; position-- {
					if durations[position] > 0 && back < math.MinInt64+durations[position] {
						return nil, errInvalidMP4
					}
					back -= durations[position]
					index[discarded[position]].timestamp = back
				}
				encountered = true
			}
			if len(index) == maxChapters {
				return nil, &ChapterLimit{What: "chapters"}
			}
			index = append(index, indexedSample{source: sample, timestamp: counter})
			if !insideEdit && !encountered {
				discarded = append(discarded, len(index)-1)
				durations = append(durations, frameDuration)
			}
			if encountered {
				next, ok := addMedia(counter, frameDuration)
				if !ok {
					return nil, errInvalidMP4
				}
				counter = next
			}
			end, ok := addMedia(cts, frameDuration)
			if !ok {
				return nil, errInvalidMP4
			}
			if end >= editEnd && sync[sample] {
				break
			}
		}
	}
	return index, nil
}

func addMedia(first, second int64) (int64, bool) {
	if second > 0 && first > math.MaxInt64-second {
		return 0, false
	}
	if second < 0 && first < math.MinInt64-second {
		return 0, false
	}
	return first + second, true
}

func mp4DecodeTimes(table []byte, count int) ([]int64, error) {
	body := inside(table, "stts")
	if len(body) < 8 {
		return nil, errInvalidMP4
	}
	runs := int(binary.BigEndian.Uint32(body[4:8]))
	if runs > count || runs > (len(body)-8)/8 {
		return nil, errInvalidMP4
	}
	times := make([]int64, 0, count)
	var timestamp int64
	for run := range runs {
		samples := int64(binary.BigEndian.Uint32(body[8+8*run:]))
		delta := int64(binary.BigEndian.Uint32(body[12+8*run:]))
		if samples > int64(count)-int64(len(times)) {
			return nil, errInvalidMP4
		}
		if delta > 0 && samples > (math.MaxInt64-timestamp)/delta {
			return nil, errInvalidMP4
		}
		for range samples {
			times = append(times, timestamp)
			timestamp += delta
		}
	}
	if len(times) != count {
		return nil, errInvalidMP4
	}
	return times, nil
}

func readMP4Edits(body []byte) ([]edit, error) {
	if len(body) < 8 {
		return nil, errInvalidMP4
	}
	width := 12
	if body[0] == 1 {
		width = 20
	}
	count := int(binary.BigEndian.Uint32(body[4:8]))
	if count > maxChapters || count > (len(body)-8)/width {
		return nil, errInvalidMP4
	}
	edits := make([]edit, count)
	for index := range edits {
		at := 8 + index*width
		if width == 20 {
			edits[index] = edit{duration: int64(binary.BigEndian.Uint64(body[at:])), mediaTime: int64(binary.BigEndian.Uint64(body[at+8:]))}
		} else {
			edits[index] = edit{duration: int64(binary.BigEndian.Uint32(body[at:])), mediaTime: int64(int32(binary.BigEndian.Uint32(body[at+4:])))}
		}
	}
	return edits, nil
}

// rescaleMedia follows ffmpeg's edit-list conversion: value * track scale / movie scale.
func rescaleMedia(value, from, to int64) (int64, error) {
	if value < 0 || from <= 0 || to <= 0 || value > math.MaxInt64/from {
		return 0, errInvalidMP4
	}
	product := value * from
	quotient, remainder := product/to, product%to
	if remainder >= to/2+to%2 {
		quotient++
	}
	return quotient, nil
}

func previousSync(dts, composition []int64, shift int64, sync []bool, wanted int64) (int, bool) {
	previous := 0
	for sample, timestamp := range dts {
		cts, ok := addMedia(timestamp, shift)
		if !ok {
			return 0, false
		}
		cts, ok = addMedia(cts, composition[sample])
		if !ok {
			return 0, false
		}
		if cts > wanted {
			return previous, true
		}
		if sync[sample] {
			previous = sample
		}
	}
	return previous, true
}

func mp4SyncSamples(table []byte, count int) ([]bool, error) {
	body := inside(table, "stss")
	sync := make([]bool, count)
	if body == nil {
		for sample := range sync {
			sync[sample] = true
		}
		return sync, nil
	}
	if len(body) < 8 {
		return nil, errInvalidMP4
	}
	entries := int(binary.BigEndian.Uint32(body[4:8]))
	if entries > count || entries > (len(body)-8)/4 {
		return nil, errInvalidMP4
	}
	previous := 0
	for index := range entries {
		sample := int(binary.BigEndian.Uint32(body[8+4*index:]))
		if sample == 0 || sample > count || sample <= previous {
			return nil, errInvalidMP4
		}
		sync[sample-1] = true
		previous = sample
	}
	return sync, nil
}

func milliseconds(value, scale int64) (int64, error) {
	if scale <= 0 {
		return 0, errInvalidMP4
	}
	whole, remainder := value/scale, value%scale
	if whole > math.MaxInt64/1000 || whole < math.MinInt64/1000 {
		return 0, errInvalidMP4
	}
	fraction := scaledFraction(remainder, scale)
	result, ok := addMedia(whole*1000, fraction)
	if !ok {
		return 0, errInvalidMP4
	}
	return result, nil
}

// scaledFraction avoids overflowing remainder*1000 for a large timescale.
func scaledFraction(remainder, scale int64) int64 {
	negative := remainder < 0
	if negative {
		remainder = -remainder
	}
	high, low := bits.Mul64(uint64(remainder), 1000)
	quotient, _ := bits.Div64(high, low, uint64(scale))
	if negative {
		return -int64(quotient)
	}
	return int64(quotient)
}

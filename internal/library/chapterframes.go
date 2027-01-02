package library

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"slices"
	"time"
)

// A chapter's start is often black or a fade, and so no picture of it. The frame
// is looked for a little way in, and elsewhere in the chapter if that one shows
// nothing.
var chapterSpotsAfter = []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Second}

// chapterSpots are the times of the file to look for a chapter's frame at, best
// first. None is more than half way in, so none leaves the chapter.
func chapterSpots(start, end time.Duration) []time.Duration {
	var spots []time.Duration
	for _, after := range chapterSpotsAfter {
		spot := start + max(0, min(after, (end-start)/2))
		if !slices.Contains(spots, spot) {
			spots = append(spots, spot)
		}
	}
	return spots
}

// chapterEnds says where each chapter ends, in the order given: at the next
// start in time, and the last in time at the film's length, if that is known.
func chapterEnds(starts []time.Duration, length time.Duration) []time.Duration {
	ends := make([]time.Duration, len(starts))
	for i, start := range starts {
		next := time.Duration(math.MaxInt64)
		for _, other := range starts {
			if other > start && other < next {
				next = other
			}
		}
		if next == math.MaxInt64 {
			next = length
			if length <= 0 {
				next = start + time.Hour
			}
		}
		ends[i] = next
	}
	return ends
}

// judgeFrame says how much a JPEG shows: the spread of its brightness, and
// whether it is too dark, too bright or too flat to tell one scene from another.
func judgeFrame(frame []byte) (spread float64, poor bool, err error) {
	img, err := jpeg.Decode(bytes.NewReader(frame))
	if err != nil {
		return 0, false, err
	}
	var sum, squares, dark, n float64
	bounds := img.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			luma := float64(lumaAt(img, x, y))
			sum += luma
			squares += luma * luma
			if luma < 32 {
				dark++
			}
			n++
		}
	}
	mean := sum / n
	spread = math.Sqrt(max(0, squares/n-mean*mean))
	return spread, spread < 14 || dark/n > 0.9 || mean > 235, nil
}

func lumaAt(img image.Image, x, y int) uint8 {
	if colour, ok := img.(*image.YCbCr); ok {
		return colour.Y[colour.YOffset(x, y)]
	}
	return color.GrayModel.Convert(img.At(x, y)).(color.Gray).Y
}

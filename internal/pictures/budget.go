package pictures

import (
	"context"
	"encoding/binary"
	"errors"
	"image"

	"golang.org/x/sync/semaphore"
)

// Memory is what the pictures one process sizes at once may need together.
// Under sustained load Go's heap reaches about twice what is in use, and the
// rest of the stream has to fit beside it in its shipped memory limit.
const Memory = 200 << 20

var ErrTooLarge = errors.New("picture exceeds thumbnail bounds")

// Budget shares memory between the pictures being sized.
type Budget struct {
	most int64
	free *semaphore.Weighted
}

func NewBudget(most int64) *Budget {
	return &Budget{most: most, free: semaphore.NewWeighted(most)}
}

// Take waits, in turn, until need bytes are free and holds them until release
// is called. More than the whole budget is never free: ErrTooLarge, at once.
func (b *Budget) Take(ctx context.Context, need int64) (release func(), err error) {
	if need > b.most {
		return nil, ErrTooLarge
	}
	if err := b.free.Acquire(ctx, need); err != nil {
		return nil, err
	}
	return func() { b.free.Release(need) }, nil
}

// outputBytes is what each pixel of the sized picture takes: drawn, then encoded.
const outputBytes = 10

// Need estimates what sizing the picture in data holds at its peak, from its
// header alone. The figures for each coding are measured, not exact: decoders
// differ by an order of magnitude on pictures of one size.
func Need(format string, data []byte, source, sized image.Point, turned bool) int64 {
	pixels := int64(source.X) * int64(source.Y)
	var need int64
	switch format {
	case "jpeg":
		need = jpegNeed(data, pixels)
	case "png":
		need = pngNeed(data, pixels)
	default:
		need = 6 * pixels
	}
	if turned {
		need += 4 * pixels // Turning makes a second whole picture.
	}
	return need + outputBytes*int64(sized.X)*int64(sized.Y)
}

// A JPEG holds a byte for each sample of each plane. A progressive one also
// holds four bytes of coefficient for each until its last scan, and a
// four-colour one is converted into another picture of four bytes a pixel.
func jpegNeed(data []byte, pixels int64) int64 {
	// As liberal as image/jpeg about what lies between markers.
	for i := 2; i+4 <= len(data); {
		marker := data[i+1]
		switch {
		case data[i] != 0xff || marker == 0xff:
			i++
		case marker == 0x00 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd9):
			i += 2
		case marker >= 0xc0 && marker <= 0xc2:
			frame := data[i+4:]
			if len(frame) < 6 || len(frame) < 6+3*int(frame[5]) {
				return 24 * pixels
			}
			planes := int(frame[5])
			var samples, across, down int64 = 0, 1, 1
			for p := range planes {
				h, v := int64(frame[7+3*p]>>4), int64(frame[7+3*p]&0x0f)
				samples, across, down = samples+h*v, max(across, h), max(down, v)
			}
			need := pixels * samples / (across * down)
			if marker == 0xc2 {
				need *= 5
			}
			if planes == 4 {
				need += 4 * pixels
			}
			return need
		default:
			i += 2 + int(binary.BigEndian.Uint16(data[i+2:]))
		}
	}
	return 24 * pixels // No frame found: as the costliest there is.
}

// The depth, colour type and interlacing of a PNG are at fixed places in its
// first chunk.
func pngNeed(data []byte, pixels int64) int64 {
	if len(data) < 29 {
		return 12 * pixels
	}
	depth, colour, interlaced := data[24], data[25], data[28] != 0
	perPixel := int64(4)
	switch {
	case depth == 16:
		perPixel = 12
	case colour == 4 || colour == 6: // With transparency.
		perPixel = 6
	}
	need := perPixel * pixels
	if interlaced {
		need += need / 2 // Each pass is a picture of its own until merged.
	}
	return need
}

// Package pictures makes the sizes and formats a title's picture is sent in.
package pictures

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/kolesa-team/go-webp/v2/decoder"
	"github.com/kolesa-team/go-webp/v2/encoder"
	"github.com/kolesa-team/go-webp/v2/webp"
	"golang.org/x/image/draw"

	"jellyscale/internal/collection"
	"jellyscale/internal/store"
)

const (
	// MaxInput is the largest picture read to make something of it.
	MaxInput = 10 << 20
	// MaxOutput is the largest picture made, so that every one can be cached.
	MaxOutput    = 4 << 20
	maxDimension = 8192
	maxPixels    = 25_000_000
	webPQuality  = 80
	jpegQuality  = 85
)

// Widths are the sizes a picture is offered at, smallest first. Others are
// refused, to bound CPU, cache and storage.
var Widths = []int{300, 600, 1920}

var (
	ErrInvalid = errors.New("picture could not be decoded for thumbnail")
	jpegMatte  = color.RGBA{R: 0, G: 0, B: 0, A: 255}
)

// Format is a picture's own format, read from its bytes, never from its name. It
// is empty or unknown here for bytes that are no picture.
func Format(data []byte) string {
	format, _ := strings.CutPrefix(http.DetectContentType(data), "image/")
	return format
}

// Keep puts into made the copies of a picture that was read whole: each offered
// size smaller than it, as WebP and in its own format, and then the picture
// itself unless it is in made already. The picture goes last, so that a copy of
// it that is there has its sizes.
func Keep(ctx context.Context, made store.Store, of collection.PictureFile, data []byte) error {
	source, err := decode(ctx, data)
	if err != nil {
		return err
	}
	formats := slices.Compact([]string{Format(data), "webp"})
	for _, width := range Widths {
		if width >= source.Bounds().Dx() {
			break // That size is the picture's own.
		}
		for _, format := range formats {
			sized, err := encode(ctx, source, width, format)
			if errors.Is(err, ErrTooLarge) {
				continue // Asked for, it is refused as it is from the films.
			}
			if err != nil {
				return err
			}
			if err := made.Put(ctx, of.SizeKey(width, format), bytes.NewReader(sized)); err != nil {
				return err
			}
		}
	}
	if of.Immutable {
		return nil
	}
	return made.Put(ctx, of.CopyKey(), bytes.NewReader(data))
}

// Transform is the picture in data at a width, never enlarged, and in a format.
// admit is asked for the memory that takes, as Budget.Take, before anything is
// decoded.
func Transform(ctx context.Context, data []byte, width int, format string,
	admit func(context.Context, int64) (func(), error)) ([]byte, error) {
	shown, err := inspect(data)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Avoid pointless decode/re-encode when dimensions, format, orientation, and cache bound already match.
	if shown.width <= width && format == shown.format && shown.orientation <= 1 && len(data) <= MaxOutput {
		return data, nil
	}
	// Held until the picture is encoded: by then all it needs is at its most.
	dstW, dstH := targetDimensions(shown.width, shown.height, width)
	release, err := admit(ctx, Need(shown.format, data, image.Pt(shown.width, shown.height),
		image.Pt(dstW, dstH), shown.orientation > 1))
	if errors.Is(err, ErrTooLarge) {
		return nil, fmt.Errorf("%w: sizing this %dx%d %s would take more memory than pictures may use",
			err, shown.width, shown.height, shown.format)
	}
	if err != nil {
		return nil, err
	}
	defer release()
	source, err := shown.decode(ctx, data)
	if err != nil {
		return nil, err
	}
	return encode(ctx, source, width, format)
}

// header is what a picture says of itself before it is decoded.
type header struct {
	format        string
	width, height int // As the picture is shown.
	orientation   int
	webp          *decoder.Decoder
}

// inspect reads a picture's header and checks its bounds, so that nothing too
// large is ever decoded.
func inspect(data []byte) (header, error) {
	shown := header{format: Format(data), orientation: 1}
	if len(data) > MaxInput {
		return shown, ErrTooLarge
	}
	var cfg image.Config
	var err error
	switch shown.format {
	case "webp":
		shown.webp, err = decoder.NewDecoderBytes(data, nil)
		if err != nil {
			return shown, ErrInvalid
		}
		features := shown.webp.GetFeatures()
		if features.HasAnimation {
			return shown, ErrInvalid
		}
		cfg = image.Config{Width: features.Width, Height: features.Height}
	case "jpeg":
		cfg, err = jpeg.DecodeConfig(bytes.NewReader(data))
		shown.orientation = jpegOrientation(data)
	case "png":
		cfg, err = png.DecodeConfig(bytes.NewReader(data))
	default:
		return shown, ErrInvalid
	}
	if err != nil {
		return shown, ErrInvalid
	}
	shown.width, shown.height = cfg.Width, cfg.Height
	if shown.orientation >= 5 {
		shown.width, shown.height = cfg.Height, cfg.Width
	}
	return shown, checkPictureDimensions(cfg.Width, cfg.Height)
}

// decode is the whole picture as it is shown.
func decode(ctx context.Context, data []byte) (image.Image, error) {
	shown, err := inspect(data)
	if err != nil {
		return nil, err
	}
	return shown.decode(ctx, data)
}

func (shown header) decode(ctx context.Context, data []byte) (image.Image, error) {
	var src image.Image
	var err error
	switch shown.format {
	case "webp":
		src, err = shown.webp.DecodeIntoContext(ctx, nil)
	case "jpeg":
		src, err = jpeg.Decode(bytes.NewReader(data))
	case "png":
		src, err = png.Decode(bytes.NewReader(data))
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if shown.orientation > 1 {
		return applyOrientation(ctx, src, shown.orientation)
	}
	return src, nil
}

// encode scales src down to width, preserving its aspect ratio, and writes it
// as format, compositing transparency onto black for JPEG.
func encode(ctx context.Context, src image.Image, width int, format string) ([]byte, error) {
	dstW, dstH := targetDimensions(src.Bounds().Dx(), src.Bounds().Dy(), width)
	out := src
	if src.Bounds().Dx() != dstW || src.Bounds().Dy() != dstH {
		dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
		Scale(dst, src)
		out = dst
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if format == "jpeg" && !isOpaqueImage(out) {
		matte := image.NewRGBA(image.Rect(0, 0, out.Bounds().Dx(), out.Bounds().Dy()))
		draw.Draw(matte, matte.Bounds(), &image.Uniform{C: jpegMatte}, image.Point{}, draw.Src)
		draw.Draw(matte, matte.Bounds(), out, out.Bounds().Min, draw.Over)
		out = matte
	}

	limited := &limitedBuffer{maxBytes: MaxOutput}
	switch format {
	case "webp":
		opts, err := encoder.NewLossyEncoderOptions(encoder.PresetDefault, webPQuality)
		if err != nil {
			return nil, err
		}
		if err := webp.EncodeContext(ctx, limited, out, opts); err != nil {
			return nil, err
		}
	case "jpeg":
		if err := jpeg.Encode(limited, out, &jpeg.Options{Quality: jpegQuality}); err != nil {
			return nil, err
		}
	case "png":
		if err := png.Encode(limited, out); err != nil {
			return nil, err
		}
	default:
		return nil, ErrInvalid
	}
	return limited.buf.Bytes(), nil
}

// limitedBuffer caps encoded thumbnail output at maxBytes before allocating more memory.
type limitedBuffer struct {
	buf      bytes.Buffer
	maxBytes int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.maxBytes {
		return 0, ErrTooLarge
	}
	return b.buf.Write(p)
}

func isOpaqueImage(img image.Image) bool {
	if _, ok := img.(*image.YCbCr); ok {
		return true
	}
	if op, ok := img.(interface{ Opaque() bool }); ok {
		return op.Opaque()
	}
	return false
}

func checkPictureDimensions(w, h int) error {
	if w < 1 || h < 1 {
		return ErrInvalid
	}
	if w > maxDimension || h > maxDimension {
		return ErrTooLarge
	}
	if int64(w)*int64(h) > maxPixels {
		return ErrTooLarge
	}
	return nil
}

func targetDimensions(srcW, srcH, widthTier int) (int, int) {
	if widthTier <= 0 || srcW <= widthTier {
		return srcW, srcH
	}
	dstH := max(1, int(math.Round(float64(srcH)*float64(widthTier)/float64(srcW))))
	return widthTier, dstH
}

// jpegOrientation returns the EXIF orientation tag (1-8), or 1 when absent or unreadable.
func jpegOrientation(data []byte) int {
	for at := 2; at+4 <= len(data) && data[at] == 0xff; {
		marker := data[at+1]
		if marker == 0xff {
			at++
			continue
		}
		if marker == 0xda {
			break
		}
		length := int(binary.BigEndian.Uint16(data[at+2:]))
		end := at + 2 + length
		if length < 2 || end > len(data) {
			break
		}
		exif, found := bytes.CutPrefix(data[at+4:end], []byte("Exif\x00\x00"))
		if marker == 0xe1 && found {
			return tiffOrientation(exif)
		}
		at = end
	}
	return 1
}

func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder = binary.BigEndian
	if string(tiff[:2]) == "II" {
		order = binary.LittleEndian
	}
	dir := int64(order.Uint32(tiff[4:]))
	if dir+2 > int64(len(tiff)) {
		return 1
	}
	count := int(order.Uint16(tiff[dir:]))
	for entry := int(dir) + 2; count > 0 && entry+12 <= len(tiff); entry, count = entry+12, count-1 {
		if order.Uint16(tiff[entry:]) != 0x0112 {
			continue
		}
		val := int(order.Uint16(tiff[entry+8:]))
		if val >= 1 && val <= 8 {
			return val
		}
		break
	}
	return 1
}

func applyOrientation(ctx context.Context, src image.Image, orientation int) (image.Image, error) {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	dstW, dstH := w, h
	if orientation >= 5 {
		dstW, dstH = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		for x := range w {
			var dx, dy int
			switch orientation {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			default:
				dx, dy = x, y
			}
			dst.Set(dx, dy, src.At(bounds.Min.X+x, bounds.Min.Y+y))
		}
	}
	return dst, nil
}

package collection

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"path"
	"strings"

	"golang.org/x/image/webp"

	"jellyscale/internal/store"
)

// A picture's header is looked for in its first headerRead bytes, and only if it
// lies beyond them in its first headerLimit.
const (
	headerRead  = 64 << 10
	headerLimit = 256 << 10
)

// badHeader is a file whose width and height can't be read from what it holds.
type badHeader struct{ cause string }

func (bad badHeader) Error() string { return bad.cause }

// The decoder is the extension's: a file's content is never sniffed.
var headerDecoders = map[string]func(io.Reader) (image.Config, error){
	".jpg": jpeg.DecodeConfig, ".jpeg": jpeg.DecodeConfig, ".png": png.DecodeConfig, ".webp": webp.DecodeConfig,
}

// pictureSize reads a picture's width and height, as it is shown, from the
// version of the file that was listed. A badHeader is the file's own; any other
// error is the store's.
func pictureSize(ctx context.Context, files store.Store, object store.Object) (width, height int, err error) {
	if object.Size == 0 {
		return 0, 0, badHeader{"the file is empty"}
	}
	extension := strings.ToLower(path.Ext(object.Key))
	var data []byte
	var config image.Config
	for _, limit := range []int64{headerRead, headerLimit} {
		data, err = files.ReadRange(ctx, object.Key, 0, min(object.Size, limit), object.ETag)
		if err != nil {
			return 0, 0, err
		}
		config, err = headerDecoders[extension](bytes.NewReader(data))
		cutShort := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if !cutShort || object.Size <= limit {
			break
		}
	}
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return 0, 0, badHeader{"its header is not within the first 256 KiB or the file ends before it"}
	case err != nil:
		return 0, 0, badHeader{err.Error()}
	case config.Width < 1 || config.Height < 1:
		return 0, 0, badHeader{"its header gives no size"}
	}
	// EXIF orientations 5 to 8 turn the picture a quarter.
	if (extension == ".jpg" || extension == ".jpeg") && jpegOrientation(data) >= 5 {
		return config.Height, config.Width, nil
	}
	return config.Width, config.Height, nil
}

// jpegOrientation is the EXIF orientation of a JPEG's start, 1 (as stored) when
// it gives none that can be read.
func jpegOrientation(data []byte) int {
	for at := 2; at+4 <= len(data) && data[at] == 0xff; {
		marker := data[at+1]
		if marker == 0xff { // A fill byte.
			at++
			continue
		}
		if marker == 0xda { // The picture's data starts: no more headers.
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

// tiffOrientation reads tag 0x0112 of the first directory of EXIF's TIFF form.
func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder = binary.BigEndian
	if string(tiff[:2]) == "II" {
		order = binary.LittleEndian
	}
	directory := int64(order.Uint32(tiff[4:]))
	if directory+2 > int64(len(tiff)) {
		return 1
	}
	count := int(order.Uint16(tiff[directory:]))
	for entry := int(directory) + 2; count > 0 && entry+12 <= len(tiff); entry, count = entry+12, count-1 {
		if order.Uint16(tiff[entry:]) != 0x0112 {
			continue
		}
		value := int(order.Uint16(tiff[entry+8:]))
		if value >= 1 && value <= 8 {
			return value
		}
		break
	}
	return 1
}

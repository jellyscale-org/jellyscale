package subtitles

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
)

// supHeaderLen is what a .sup file puts before each segment: "PG", a time and a
// decoding time of 4 bytes each at 90 kHz, then the segment's own type and size,
// which are all a Matroska block holds.
const supHeaderLen = 13

// readSup hands feed each display set of a .sup file in order, in the form a
// Matroska block holds it: the segments from a composition to its end segment,
// without the file's headers, and when the composition takes effect. It holds one
// display set at a time. A file that ends inside a segment, or whose segments are
// not those of display sets, is damaged; the set an end segment is missing from
// is handed on as it is, as a block may be.
func readSup(r io.Reader, feed func(ptsMs int64, set []byte) error) error {
	in := bufio.NewReaderSize(r, 64<<10)
	var set []byte
	var ptsMs int64
	flush := func() error {
		defer func() { set = set[:0] }()
		if len(set) == 0 {
			return nil
		}
		return feed(ptsMs, set)
	}
	for {
		var header [supHeaderLen]byte
		_, err := io.ReadFull(in, header[:])
		if errors.Is(err, io.EOF) {
			return flush()
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return damaged("the file ends inside a segment header")
		}
		if err != nil {
			return err
		}
		if header[0] != 'P' || header[1] != 'G' {
			return damaged("a segment does not begin with PG")
		}
		kind, size := header[10], int(binary.BigEndian.Uint16(header[11:13]))
		if kind == pgsSegPCS {
			if err := flush(); err != nil {
				return err
			}
			ptsMs = (int64(binary.BigEndian.Uint32(header[2:6])) + 45) / 90
		}
		if len(set) == 0 && kind != pgsSegPCS {
			return damaged("a display set begins with segment %#x, not a composition", kind)
		}
		if len(set)+3+size > maxPGSDecoderBytes {
			return damaged("a display set holds more than %d bytes", maxPGSDecoderBytes)
		}
		set = append(set, header[10:13]...)
		at := len(set)
		set = append(set, make([]byte, size)...)
		if _, err := io.ReadFull(in, set[at:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return damaged("the file ends inside a segment of %d bytes", size)
			}
			return err
		}
		if kind == pgsSegEND {
			if err := flush(); err != nil {
				return err
			}
		}
	}
}

package subtitles

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"

	"jellyscale/internal/library"
)

const (
	pgsSegPDS = 0x14
	pgsSegODS = 0x15
	pgsSegPCS = 0x16
	pgsSegWDS = 0x17
	pgsSegEND = 0x80

	maxPGSObjectBytes  = 4 << 20  // 4 MiB per object RLE payload
	maxPGSLiveObjects  = 64       // max simultaneous live objects in one epoch
	maxPGSDecoderBytes = 16 << 20 // 16 MiB aggregate buffered + decoded object bytes per decoder
)

type pgsCompObj struct {
	id     uint16
	x, y   int
	forced bool
	crop   bool
	cropX  int
	cropY  int
	cropW  int
	cropH  int
}

type pgsObject struct {
	w, h       int
	pix        []byte
	rleBuf     []byte
	expected   int
	assembling bool
}

type pgsDecoder struct {
	decodeBudget
	canvas      BitmapCanvas
	canvasKnown bool
	palettes    map[uint8]color.Palette
	objects     map[uint16]*pgsObject
	liveBytes   int
	lastComp    []pgsCompObj

	// Pending state for the display set currently being parsed.
	hasPCS        bool
	palUpdateOnly bool
	paletteID     uint8
	comp          []pgsCompObj

	openCue      *DecodedCue
	openEmit     bool
	cues         []DecodedCue
	defaultTrack BitmapCanvas
}

func (d *pgsDecoder) dropObject(id uint16) {
	if old, ok := d.objects[id]; ok {
		d.liveBytes -= len(old.pix) + len(old.rleBuf)
		delete(d.objects, id)
	}
}

// decodePGSPackets decodes Matroska (or .sup) PGS packets in a window.
// contextPackets warm the decoder's epoch state without emitting cues.
// nextPtsMs is the timestamp of the next display set after windowPackets (-1 if none).
func decodePGSPackets(contextPackets, windowPackets []library.ImagePacket, nextPtsMs, filmEndFileMs int64, fallbackCanvas BitmapCanvas, budget decodeBudget) ([]DecodedCue, BitmapCanvas, bool, error) {
	dec := &pgsDecoder{
		decodeBudget: budget,
		canvasKnown:  fallbackCanvas.Width > 0 && fallbackCanvas.Height > 0,
		palettes:     make(map[uint8]color.Palette),
		objects:      make(map[uint16]*pgsObject),
		defaultTrack: fallbackCanvas,
	}
	defer dec.warnDrops("pgs")
	// Only the second batch emits cues. Context seeds the decoder state.
	for i, packets := range [][]library.ImagePacket{contextPackets, windowPackets} {
		emit := i == 1
		for _, pkt := range packets {
			if err := dec.feedPacket(pkt, emit); err != nil {
				return nil, BitmapCanvas{}, false, err
			}
		}
	}
	dec.finish(nextPtsMs, filmEndFileMs)
	canvas := dec.canvas
	if canvas.Width <= 0 || canvas.Height <= 0 {
		canvas = fallbackCanvas
	}
	return dec.cues, canvas, dec.canvasKnown, nil
}

func (d *pgsDecoder) feedPacket(pkt library.ImagePacket, emit bool) error {
	d.hasPCS = false
	d.palUpdateOnly = false
	d.comp = nil

	b := pkt.Data
	for len(b) >= 3 {
		// Support optional 10-byte .sup framing ("PG" + 4B PTS + 4B DTS).
		if len(b) >= 13 && b[0] == 'P' && b[1] == 'G' && isPGSSegment(b[10]) {
			b = b[10:]
		}
		segType := b[0]
		segLen := int(binary.BigEndian.Uint16(b[1:3]))
		if 3+segLen > len(b) {
			break
		}
		payload := b[3 : 3+segLen]
		b = b[3+segLen:]

		switch segType {
		case pgsSegPCS:
			d.parsePCS(payload)
		case pgsSegPDS:
			d.parsePDS(payload)
		case pgsSegODS:
			d.parseODS(payload)
		case pgsSegWDS:
			// Window rectangles are informational; object positions are canvas-relative.
		case pgsSegEND:
			if d.hasPCS {
				d.hasPCS = false
				if err := d.commitDisplaySet(pkt.PtsMs, emit); err != nil {
					return err
				}
			}
		}
	}
	// Handle Matroska blocks that omit trailing 0x80 END segment.
	if d.hasPCS {
		d.hasPCS = false
		return d.commitDisplaySet(pkt.PtsMs, emit)
	}
	return nil
}

func isPGSSegment(t byte) bool {
	return t == pgsSegPDS || t == pgsSegODS || t == pgsSegPCS || t == pgsSegWDS || t == pgsSegEND
}

func (d *pgsDecoder) parsePCS(p []byte) {
	if len(p) < 11 {
		return
	}
	w := int(binary.BigEndian.Uint16(p[0:2]))
	h := int(binary.BigEndian.Uint16(p[2:4]))
	if w > 0 && h > 0 && w <= MaxBitmapSide && h <= MaxBitmapSide {
		d.canvas = BitmapCanvas{Width: w, Height: h}
		d.canvasKnown = true
	}
	compState := p[7]
	if compState == 0x80 {
		// Epoch Start resets object and palette tables.
		clear(d.objects)
		d.liveBytes = 0
		clear(d.palettes)
		d.lastComp = nil
	}
	d.hasPCS = true
	d.palUpdateOnly = p[8] == 0x80
	d.paletteID = p[9]
	numObjects := int(p[10])

	if d.palUpdateOnly {
		d.comp = d.lastComp
		return
	}
	d.comp = make([]pgsCompObj, 0, numObjects)
	off := 11
	for range numObjects {
		if off+8 > len(p) {
			break
		}
		flags := p[off+3]
		obj := pgsCompObj{
			id:     binary.BigEndian.Uint16(p[off : off+2]),
			forced: flags&0x40 != 0,
			crop:   flags&0x80 != 0,
			x:      int(binary.BigEndian.Uint16(p[off+4 : off+6])),
			y:      int(binary.BigEndian.Uint16(p[off+6 : off+8])),
		}
		off += 8
		if obj.crop {
			if off+8 > len(p) {
				break
			}
			obj.cropX = int(binary.BigEndian.Uint16(p[off : off+2]))
			obj.cropY = int(binary.BigEndian.Uint16(p[off+2 : off+4]))
			obj.cropW = int(binary.BigEndian.Uint16(p[off+4 : off+6]))
			obj.cropH = int(binary.BigEndian.Uint16(p[off+6 : off+8]))
			off += 8
		}
		d.comp = append(d.comp, obj)
	}
	d.lastComp = d.comp
}

func (d *pgsDecoder) parsePDS(p []byte) {
	if len(p) < 2 {
		return
	}
	palID := p[0]
	pal := d.palettes[palID]
	if pal == nil {
		pal = make(color.Palette, 256)
		for i := range pal {
			pal[i] = color.NRGBA{}
		}
		d.palettes[palID] = pal
	}
	hd := true
	if d.canvas.Width > 0 && d.canvas.Height > 0 {
		hd = d.canvas.Width >= 1280 || d.canvas.Height > 576
	}
	for off := 2; off+5 <= len(p); off += 5 {
		entryID := p[off]
		pal[entryID] = ycbcrToNRGBA(p[off+1], p[off+2], p[off+3], p[off+4], hd)
	}
}

func (d *pgsDecoder) parseODS(p []byte) {
	if len(p) < 4 {
		return
	}
	objID := binary.BigEndian.Uint16(p[0:2])
	seqFlag := p[3]
	isFirst := seqFlag&0x80 != 0
	isLast := seqFlag&0x40 != 0

	var obj *pgsObject
	if isFirst {
		if len(p) < 11 {
			return
		}
		dataLen := int(p[4])<<16 | int(p[5])<<8 | int(p[6])
		w := int(binary.BigEndian.Uint16(p[7:9]))
		h := int(binary.BigEndian.Uint16(p[9:11]))
		d.dropObject(objID)
		if dataLen < 4 {
			return
		}
		if !validBitmapDims(w, h) || dataLen > maxPGSObjectBytes {
			d.dropped++
			return
		}
		if len(d.objects) >= maxPGSLiveObjects {
			d.dropped++
			return
		}
		rleExpected := dataLen - 4
		chunk := p[11:]
		if d.liveBytes+len(chunk) > maxPGSDecoderBytes {
			d.dropped++
			return
		}
		// Allocate only the bytes actually received; grow incrementally on
		// continuation segments so declared lengths cannot reserve heap up front.
		buf := bytes.Clone(chunk)
		obj = &pgsObject{
			w:          w,
			h:          h,
			rleBuf:     buf,
			expected:   rleExpected,
			assembling: true,
		}
		d.objects[objID] = obj
		d.liveBytes += len(buf)
	} else {
		obj = d.objects[objID]
		if obj == nil || !obj.assembling {
			return
		}
		chunk := p[4:]
		if len(obj.rleBuf)+len(chunk) > maxPGSObjectBytes || d.liveBytes+len(chunk) > maxPGSDecoderBytes {
			d.dropped++
			d.dropObject(objID)
			return
		}
		obj.rleBuf = append(obj.rleBuf, chunk...)
		d.liveBytes += len(chunk)
	}

	if isLast && obj != nil && obj.assembling {
		rleLen := len(obj.rleBuf)
		pixLen := obj.w * obj.h
		if d.liveBytes-rleLen+pixLen > maxPGSDecoderBytes {
			d.dropped++
			d.dropObject(objID)
			return
		}
		obj.pix = decodePGSRLE(obj.rleBuf, obj.w, obj.h)
		d.liveBytes = d.liveBytes - rleLen + len(obj.pix)
		obj.rleBuf = nil
		obj.assembling = false
	}
}

func decodePGSRLE(rle []byte, w, h int) []byte {
	pix := make([]byte, w*h)
	x, y := 0, 0
	for i := 0; i < len(rle) && y < h; {
		b := rle[i]
		i++
		if b != 0 {
			if x < w {
				pix[y*w+x] = b
				x++
			}
			continue
		}
		if i >= len(rle) {
			break
		}
		c := rle[i]
		i++
		if c == 0 {
			y++
			x = 0
			continue
		}
		var count int
		var colorIdx byte
		switch c & 0xC0 {
		case 0x00:
			count = int(c & 0x3F)
			colorIdx = 0
		case 0x40:
			if i >= len(rle) {
				return pix
			}
			count = int(c&0x3F)<<8 | int(rle[i])
			i++
			colorIdx = 0
		case 0x80:
			if i >= len(rle) {
				return pix
			}
			count = int(c & 0x3F)
			colorIdx = rle[i]
			i++
		case 0xC0:
			if i+1 >= len(rle) {
				return pix
			}
			count = int(c&0x3F)<<8 | int(rle[i])
			colorIdx = rle[i+1]
			i += 2
		}
		if count <= 0 {
			continue
		}
		if x < w {
			fill := min(count, w-x)
			if colorIdx != 0 {
				row := pix[y*w+x : y*w+x+fill]
				for k := range row {
					row[k] = colorIdx
				}
			}
			x += fill
		}
	}
	return pix
}

func (d *pgsDecoder) commitDisplaySet(ptsMs int64, emit bool) error {
	// Close any open cue at the exact start of this display set (handles both
	// clear display sets and back-to-back cues with no intervening clear).
	if d.openCue != nil {
		if d.openEmit && ptsMs > d.openCue.StartMs {
			d.openCue.EndMs = ptsMs
			d.cues = append(d.cues, *d.openCue)
		}
		d.openCue = nil
		d.openEmit = false
	}

	if !emit || len(d.comp) == 0 {
		return nil
	}
	pal := d.palettes[d.paletteID]
	if pal == nil {
		return nil
	}

	canvas := d.canvas
	if canvas.Width <= 0 || canvas.Height <= 0 {
		canvas = d.defaultTrack
	}

	var decoded []DecodedObject
	cueForced := false
	for _, ref := range d.comp {
		if ref.forced {
			cueForced = true
		}
		obj := d.objects[ref.id]
		if obj == nil || len(obj.pix) != obj.w*obj.h {
			continue
		}
		img := &image.Paletted{
			Pix:     obj.pix,
			Stride:  obj.w,
			Rect:    image.Rect(0, 0, obj.w, obj.h),
			Palette: pal,
		}
		if ref.crop {
			cropRect := image.Rect(ref.cropX, ref.cropY, ref.cropX+ref.cropW, ref.cropY+ref.cropH).Intersect(img.Rect)
			if cropRect.Empty() {
				continue
			}
			img = img.SubImage(cropRect).(*image.Paletted)
		}
		cropped, err := d.cropTransparent(ref.x, ref.y, img, canvas)
		if err != nil {
			return err
		}
		if cropped.Image != nil {
			decoded = append(decoded, cropped)
		}
	}
	if len(decoded) == 0 {
		return nil
	}
	d.openCue = &DecodedCue{
		StartMs: ptsMs,
		Forced:  cueForced,
		Objects: decoded,
	}
	d.openEmit = true
	return nil
}

func (d *pgsDecoder) finish(nextPtsMs, filmEndFileMs int64) {
	if d.openCue == nil || !d.openEmit {
		return
	}
	var endMs int64
	switch {
	case nextPtsMs > d.openCue.StartMs:
		endMs = nextPtsMs
	case filmEndFileMs > d.openCue.StartMs:
		endMs = filmEndFileMs
	default:
		endMs = d.openCue.StartMs + defaultMaxCueDurationMs
	}
	if endMs > d.openCue.StartMs {
		d.openCue.EndMs = endMs
		d.cues = append(d.cues, *d.openCue)
	}
	d.openCue = nil
	d.openEmit = false
}

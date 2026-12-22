package subtitles

import (
	"encoding/binary"
	"image"
	"image/color"

	"jellyscale/internal/library"
)

const (
	dvbSegPCS = 0x10
	dvbSegRCS = 0x11
	dvbSegCDS = 0x12
	dvbSegODS = 0x13
	dvbSegDDS = 0x14
	dvbSegEDS = 0x80

	maxDVBLiveRegions  = 16       // max simultaneous regions per DVB page
	maxDVBDecoderBytes = 16 << 20 // 16 MiB aggregate region pixel bytes per decoder
)

type dvbPageRegion struct {
	id   uint8
	x, y int
}

type dvbRegionObj struct {
	id   uint16
	x, y int
}

type dvbRegion struct {
	id      uint8
	w, h    int
	depth   uint8 // 1=2-bit, 2=4-bit, 3=8-bit
	clutID  uint8
	pix     []byte
	objects []dvbRegionObj
}

type dvbCLUT struct {
	c2 [4]color.NRGBA
	c4 [16]color.NRGBA
	c8 [256]color.NRGBA
}

type dvbDecoder struct {
	decodeBudget
	hasCompPage bool
	compPageID  uint16
	ancPageID   uint16

	canvas      BitmapCanvas
	canvasKnown bool
	winX        int
	winY        int

	cluts       map[uint8]*dvbCLUT
	regions     map[uint8]*dvbRegion
	liveBytes   int
	pageRegions []dvbPageRegion
	pageTimeout int
	hasPCS      bool

	openCue      *DecodedCue
	openMaxEndMs int64
	openEmit     bool
	cues         []DecodedCue
}

// decodeDVBPackets decodes ETSI EN 300 743 DVB subtitle packets.
func decodeDVBPackets(contextPackets, windowPackets []library.ImagePacket, codecPrivate []byte, nextPtsMs, filmEndFileMs int64, fallbackCanvas BitmapCanvas, budget decodeBudget) ([]DecodedCue, BitmapCanvas, bool, error) {
	canvas := fallbackCanvas
	canvasKnown := canvas.Width > 0 && canvas.Height > 0
	if !canvasKnown {
		canvas = BitmapCanvas{Width: 720, Height: 576}
	}
	dec := &dvbDecoder{
		decodeBudget: budget,
		canvas:       canvas,
		canvasKnown:  canvasKnown,
		cluts:        make(map[uint8]*dvbCLUT),
		regions:      make(map[uint8]*dvbRegion),
	}
	if len(codecPrivate) >= 4 {
		dec.hasCompPage = true
		dec.compPageID = binary.BigEndian.Uint16(codecPrivate[0:2])
		dec.ancPageID = binary.BigEndian.Uint16(codecPrivate[2:4])
	} else if len(codecPrivate) >= 2 {
		dec.hasCompPage = true
		dec.compPageID = binary.BigEndian.Uint16(codecPrivate[0:2])
		dec.ancPageID = dec.compPageID
	}

	defer dec.warnDrops("dvb")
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
	return dec.cues, dec.canvas, dec.canvasKnown, nil
}

func (d *dvbDecoder) acceptsPage(pageID uint16, segType byte) bool {
	if !d.hasCompPage {
		return true
	}
	if pageID == d.compPageID {
		return true
	}
	// Ancillary page may provide shared CLUTs and object bitmaps.
	return pageID == d.ancPageID && (segType == dvbSegCDS || segType == dvbSegODS)
}

func (d *dvbDecoder) feedPacket(pkt library.ImagePacket, emit bool) error {
	b := pkt.Data
	if len(b) >= 2 && b[0] == 0x20 && b[1] == 0x00 {
		b = b[2:]
	}
	d.hasPCS = false
	for len(b) >= 6 {
		if b[0] == 0xFF {
			break // End of PES data field.
		}
		if b[0] != 0x0F {
			break
		}
		segType := b[1]
		pageID := binary.BigEndian.Uint16(b[2:4])
		segLen := int(binary.BigEndian.Uint16(b[4:6]))
		if 6+segLen > len(b) {
			break
		}
		payload := b[6 : 6+segLen]
		b = b[6+segLen:]

		if !d.acceptsPage(pageID, segType) {
			continue
		}
		switch segType {
		case dvbSegDDS:
			d.parseDDS(payload)
		case dvbSegPCS:
			d.parsePCS(payload)
		case dvbSegRCS:
			d.parseRCS(payload)
		case dvbSegCDS:
			d.parseCDS(payload)
		case dvbSegODS:
			d.parseODS(payload)
		case dvbSegEDS:
			if d.hasPCS {
				d.hasPCS = false
				if err := d.commitDisplaySet(pkt.PtsMs, pkt.DurationMs, emit); err != nil {
					return err
				}
			}
		}
	}
	if d.hasPCS {
		d.hasPCS = false
		return d.commitDisplaySet(pkt.PtsMs, pkt.DurationMs, emit)
	}
	return nil
}

func (d *dvbDecoder) parseDDS(p []byte) {
	if len(p) < 5 {
		return
	}
	w := int(binary.BigEndian.Uint16(p[1:3])) + 1
	h := int(binary.BigEndian.Uint16(p[3:5])) + 1
	if w > 0 && h > 0 && w <= MaxBitmapSide && h <= MaxBitmapSide {
		d.canvas = BitmapCanvas{Width: w, Height: h}
		d.canvasKnown = true
	}
	d.winX, d.winY = 0, 0
	if p[0]&0x08 != 0 && len(p) >= 13 {
		d.winX = int(binary.BigEndian.Uint16(p[5:7]))
		d.winY = int(binary.BigEndian.Uint16(p[9:11]))
	}
}

func (d *dvbDecoder) dropRegion(id uint8) {
	if old, ok := d.regions[id]; ok {
		d.liveBytes -= len(old.pix)
		delete(d.regions, id)
	}
}

func (d *dvbDecoder) parsePCS(p []byte) {
	if len(p) < 2 {
		return
	}
	d.pageTimeout = int(p[0])
	pageState := (p[1] >> 2) & 0x03
	if pageState == 2 {
		// Mode change resets all page state.
		clear(d.regions)
		d.liveBytes = 0
		clear(d.cluts)
	}
	d.pageRegions = d.pageRegions[:0]
	for off := 2; off+6 <= len(p); off += 6 {
		d.pageRegions = append(d.pageRegions, dvbPageRegion{
			id: p[off],
			x:  int(binary.BigEndian.Uint16(p[off+2 : off+4])),
			y:  int(binary.BigEndian.Uint16(p[off+4 : off+6])),
		})
	}
	d.hasPCS = true
}

func (d *dvbDecoder) parseRCS(p []byte) {
	if len(p) < 10 {
		return
	}
	regID := p[0]
	fillFlag := p[1]&0x08 != 0
	w := int(binary.BigEndian.Uint16(p[2:4]))
	h := int(binary.BigEndian.Uint16(p[4:6]))
	depth := (p[6] >> 2) & 0x07
	if depth < 1 || depth > 3 {
		depth = 2
	}
	clutID := p[7]
	bg8 := p[8]
	bg4 := p[9] >> 4
	bg2 := (p[9] >> 2) & 0x03

	if !validBitmapDims(w, h) {
		d.dropped++
		d.dropRegion(regID)
		return
	}
	pixLen := w * h
	reg := d.regions[regID]
	switch {
	case reg == nil:
		if len(d.regions) >= maxDVBLiveRegions || d.liveBytes+pixLen > maxDVBDecoderBytes {
			d.dropped++
			return
		}
		reg = &dvbRegion{
			id:  regID,
			w:   w,
			h:   h,
			pix: make([]byte, pixLen),
		}
		d.regions[regID] = reg
		d.liveBytes += pixLen
	case reg.w != w || reg.h != h:
		if d.liveBytes-len(reg.pix)+pixLen > maxDVBDecoderBytes {
			d.dropped++
			d.dropRegion(regID)
			return
		}
		d.liveBytes = d.liveBytes - len(reg.pix) + pixLen
		reg.w, reg.h = w, h
		reg.pix = make([]byte, pixLen)
	}
	reg.depth = depth
	reg.clutID = clutID
	if fillFlag {
		bg := bg4
		switch depth {
		case 1:
			bg = bg2
		case 3:
			bg = bg8
		}
		for i := range reg.pix {
			reg.pix[i] = bg
		}
	}
	reg.objects = reg.objects[:0]
	for off := 10; off+6 <= len(p); {
		objID := binary.BigEndian.Uint16(p[off : off+2])
		objType := (p[off+2] >> 6) & 0x03
		objX := int(binary.BigEndian.Uint16(p[off+2:off+4]) & 0x0FFF)
		objY := int(binary.BigEndian.Uint16(p[off+4:off+6]) & 0x0FFF)
		off += 6
		if objType == 1 || objType == 2 {
			if off+2 > len(p) {
				break
			}
			off += 2 // Character foreground/background pixel codes.
			continue
		}
		reg.objects = append(reg.objects, dvbRegionObj{id: objID, x: objX, y: objY})
	}
}

func (d *dvbDecoder) getCLUT(id uint8) *dvbCLUT {
	if c, ok := d.cluts[id]; ok {
		return c
	}
	c := defaultDVBCLUT()
	d.cluts[id] = c
	return c
}

func defaultDVBCLUT() *dvbCLUT {
	c := &dvbCLUT{}
	// Standard ETSI EN 300 743 Section 10 default 2-bit CLUT.
	c.c2[0] = color.NRGBA{}
	c.c2[1] = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	c.c2[2] = color.NRGBA{R: 0, G: 0, B: 0, A: 255}
	c.c2[3] = color.NRGBA{R: 127, G: 127, B: 127, A: 255}
	// Standard default 4-bit CLUT.
	c.c4[0] = color.NRGBA{}
	for i := 1; i < 16; i++ {
		scale := uint8(255)
		if i >= 8 {
			scale = 127
		}
		var r, g, b uint8
		if i&1 != 0 {
			r = scale
		}
		if i&2 != 0 {
			g = scale
		}
		if i&4 != 0 {
			b = scale
		}
		c.c4[i] = color.NRGBA{R: r, G: g, B: b, A: 255}
	}
	// Basic 8-bit fallback (entry 0 transparent, others grayscale/color).
	c.c8[0] = color.NRGBA{}
	for i := 1; i < 256; i++ {
		c.c8[i] = color.NRGBA{R: uint8(i), G: uint8(i), B: uint8(i), A: 255}
	}
	return c
}

func (d *dvbDecoder) parseCDS(p []byte) {
	if len(p) < 2 {
		return
	}
	clut := d.getCLUT(p[0])
	hd := d.canvas.Width >= 1280 || d.canvas.Height > 576
	for off := 2; off+2 <= len(p); {
		entryID := p[off]
		flags := p[off+1]
		off += 2
		var yVal, crVal, cbVal, tVal uint8
		if flags&0x01 != 0 {
			if off+4 > len(p) {
				break
			}
			yVal, crVal, cbVal, tVal = p[off], p[off+1], p[off+2], p[off+3]
			off += 4
		} else {
			if off+2 > len(p) {
				break
			}
			b0, b1 := p[off], p[off+1]
			off += 2
			yVal = b0 & 0xFC
			crVal = ((b0 & 0x03) << 6) | ((b1 & 0xC0) >> 2)
			cbVal = (b1 & 0x3C) << 2
			tVal = (b1 & 0x03) * 85
		}
		var col color.NRGBA
		if yVal == 0 || tVal == 255 {
			col = color.NRGBA{}
		} else {
			col = ycbcrToNRGBA(yVal, crVal, cbVal, 255-tVal, hd)
		}
		if flags&0x80 != 0 && entryID < 4 {
			clut.c2[entryID] = col
		}
		if flags&0x40 != 0 && entryID < 16 {
			clut.c4[entryID] = col
		}
		if flags&0x20 != 0 {
			clut.c8[entryID] = col
		}
	}
}

func (d *dvbDecoder) parseODS(p []byte) {
	if len(p) < 7 {
		return
	}
	objID := binary.BigEndian.Uint16(p[0:2])
	codingMethod := (p[2] >> 2) & 0x03
	if codingMethod != 0 {
		return // Only pixel bitmap objects are decoded.
	}
	nonModifying := p[2]&0x02 != 0
	topLen := int(binary.BigEndian.Uint16(p[3:5]))
	botLen := int(binary.BigEndian.Uint16(p[5:7]))
	if 7+topLen+botLen > len(p) {
		return
	}
	topData := p[7 : 7+topLen]
	botData := p[7+topLen : 7+topLen+botLen]
	if botLen == 0 {
		botData = topData // Per ETSI EN 300 743: missing bottom field repeats top field.
	}

	for _, reg := range d.regions {
		for _, ref := range reg.objects {
			if ref.id != objID {
				continue
			}
			drawDVBField(reg, ref.x, ref.y, topData, nonModifying)
			drawDVBField(reg, ref.x, ref.y+1, botData, nonModifying)
		}
	}
}

type dvbBitReader struct {
	data   []byte
	bitPos int
	bitEnd int
}

func (br *dvbBitReader) read(n int) (int, bool) {
	if br.bitPos+n > br.bitEnd {
		return 0, false
	}
	val := 0
	for range n {
		b := (br.data[br.bitPos>>3] >> (7 - (br.bitPos & 7))) & 1
		val = (val << 1) | int(b)
		br.bitPos++
	}
	return val, true
}

func (br *dvbBitReader) bytePos() int { return (br.bitPos + 7) >> 3 }

func (br *dvbBitReader) alignByte() {
	if rem := br.bitPos & 7; rem != 0 {
		br.bitPos += 8 - rem
	}
}

func drawDVBField(reg *dvbRegion, startX, startY int, data []byte, nonModifying bool) {
	map2to4 := [4]byte{0, 7, 8, 15}
	map2to8 := [4]byte{0, 119, 136, 255}
	var map4to8 [16]byte
	for i := range 16 {
		map4to8[i] = byte(i * 17)
	}

	put := func(x, y int, col byte, srcDepth uint8) {
		if x < 0 || x >= reg.w || y < 0 || y >= reg.h {
			return
		}
		if nonModifying && col == 1 {
			return
		}
		switch {
		case srcDepth == 1 && reg.depth == 2:
			col = map2to4[col&3]
		case srcDepth == 1 && reg.depth == 3:
			col = map2to8[col&3]
		case srcDepth == 2 && reg.depth == 3:
			col = map4to8[col&15]
		}
		reg.pix[y*reg.w+x] = col
	}

	x, y := startX, startY
	for pos := 0; pos < len(data) && y < reg.h; {
		kind := data[pos]
		pos++
		switch kind {
		case 0x10: // 2-bit/pixel code string
			br := dvbBitReader{data: data, bitPos: pos * 8, bitEnd: len(data) * 8}
		loop2:
			for {
				code, ok := br.read(2)
				if !ok {
					return
				}
				if code != 0 {
					put(x, y, byte(code), 1)
					x++
					continue
				}
				sw, ok := br.read(1)
				if !ok {
					return
				}
				if sw == 1 {
					rl, ok1 := br.read(3)
					col, ok2 := br.read(2)
					if !ok1 || !ok2 {
						return
					}
					for range rl + 3 {
						put(x, y, byte(col), 1)
						x++
					}
					continue
				}
				sw2, ok := br.read(1)
				if !ok {
					return
				}
				if sw2 == 1 {
					put(x, y, 0, 1)
					x++
					continue
				}
				sw3, ok := br.read(2)
				if !ok {
					return
				}
				switch sw3 {
				case 0: // End of 2-bit string.
					br.alignByte()
					pos = br.bytePos()
					break loop2
				case 1:
					for range 2 {
						put(x, y, 0, 1)
						x++
					}
				case 2:
					rl, ok1 := br.read(4)
					col, ok2 := br.read(2)
					if !ok1 || !ok2 {
						return
					}
					for range rl + 12 {
						put(x, y, byte(col), 1)
						x++
					}
				case 3:
					rl, ok1 := br.read(8)
					col, ok2 := br.read(2)
					if !ok1 || !ok2 {
						return
					}
					for range rl + 29 {
						put(x, y, byte(col), 1)
						x++
					}
				}
			}
		case 0x11: // 4-bit/pixel code string
			br := dvbBitReader{data: data, bitPos: pos * 8, bitEnd: len(data) * 8}
		loop4:
			for {
				code, ok := br.read(4)
				if !ok {
					return
				}
				if code != 0 {
					put(x, y, byte(code), 2)
					x++
					continue
				}
				sw, ok := br.read(1)
				if !ok {
					return
				}
				if sw == 0 {
					rl, ok := br.read(3)
					if !ok {
						return
					}
					if rl == 0 {
						br.alignByte()
						pos = br.bytePos()
						break loop4
					}
					for range rl + 2 {
						put(x, y, 0, 2)
						x++
					}
					continue
				}
				sw2, ok := br.read(1)
				if !ok {
					return
				}
				if sw2 == 0 {
					rl, ok1 := br.read(2)
					col, ok2 := br.read(4)
					if !ok1 || !ok2 {
						return
					}
					for range rl + 4 {
						put(x, y, byte(col), 2)
						x++
					}
					continue
				}
				sw3, ok := br.read(2)
				if !ok {
					return
				}
				switch sw3 {
				case 0:
					put(x, y, 0, 2)
					x++
				case 1:
					for range 2 {
						put(x, y, 0, 2)
						x++
					}
				case 2:
					rl, ok1 := br.read(4)
					col, ok2 := br.read(4)
					if !ok1 || !ok2 {
						return
					}
					for range rl + 9 {
						put(x, y, byte(col), 2)
						x++
					}
				case 3:
					rl, ok1 := br.read(8)
					col, ok2 := br.read(4)
					if !ok1 || !ok2 {
						return
					}
					for range rl + 25 {
						put(x, y, byte(col), 2)
						x++
					}
				}
			}
		case 0x12: // 8-bit/pixel code string
			for pos < len(data) {
				b := data[pos]
				pos++
				if b != 0 {
					put(x, y, b, 3)
					x++
					continue
				}
				if pos >= len(data) {
					return
				}
				c := data[pos]
				pos++
				if c == 0 {
					break // End of 8-bit string.
				}
				if c&0x80 == 0 {
					for range int(c & 0x7F) {
						put(x, y, 0, 3)
						x++
					}
				} else {
					if pos >= len(data) {
						return
					}
					col := data[pos]
					pos++
					for range int(c & 0x7F) {
						put(x, y, col, 3)
						x++
					}
				}
			}
		case 0x20: // 2-to-4-bit map table (2 bytes)
			if pos+2 > len(data) {
				return
			}
			map2to4[0] = data[pos] >> 4
			map2to4[1] = data[pos] & 0x0F
			map2to4[2] = data[pos+1] >> 4
			map2to4[3] = data[pos+1] & 0x0F
			pos += 2
		case 0x21: // 2-to-8-bit map table (4 bytes)
			if pos+4 > len(data) {
				return
			}
			copy(map2to8[:], data[pos:pos+4])
			pos += 4
		case 0x22: // 4-to-8-bit map table (16 bytes)
			if pos+16 > len(data) {
				return
			}
			copy(map4to8[:], data[pos:pos+16])
			pos += 16
		case 0xF0: // End of object line
			x = startX
			y += 2
		default:
			return
		}
	}
}

func (d *dvbDecoder) commitDisplaySet(ptsMs, durMs int64, emit bool) error {
	if d.openCue != nil {
		if d.openEmit {
			endMs := ptsMs
			if d.openMaxEndMs > d.openCue.StartMs && d.openMaxEndMs < endMs {
				endMs = d.openMaxEndMs
			}
			if endMs > d.openCue.StartMs {
				d.openCue.EndMs = endMs
				d.cues = append(d.cues, *d.openCue)
			}
		}
		d.openCue = nil
		d.openEmit = false
		d.openMaxEndMs = 0
	}

	if !emit || len(d.pageRegions) == 0 {
		return nil
	}
	var decoded []DecodedObject
	for _, pr := range d.pageRegions {
		reg := d.regions[pr.id]
		if reg == nil || len(reg.pix) != reg.w*reg.h {
			continue
		}
		clut := d.getCLUT(reg.clutID)
		var pal color.Palette
		switch reg.depth {
		case 1:
			pal = make(color.Palette, 4)
			for i := range 4 {
				pal[i] = clut.c2[i]
			}
		case 2:
			pal = make(color.Palette, 16)
			for i := range 16 {
				pal[i] = clut.c4[i]
			}
		default:
			pal = make(color.Palette, 256)
			for i := range 256 {
				pal[i] = clut.c8[i]
			}
		}
		img := &image.Paletted{
			Pix:     reg.pix,
			Stride:  reg.w,
			Rect:    image.Rect(0, 0, reg.w, reg.h),
			Palette: pal,
		}
		cropped, err := d.cropTransparent(d.winX+pr.x, d.winY+pr.y, img, d.canvas)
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
	var maxEnd int64
	if durMs > 0 {
		maxEnd = ptsMs + durMs
	} else if d.pageTimeout > 0 {
		maxEnd = ptsMs + int64(d.pageTimeout)*1000
	}
	d.openCue = &DecodedCue{
		StartMs: ptsMs,
		Objects: decoded,
	}
	d.openMaxEndMs = maxEnd
	d.openEmit = true
	return nil
}

func (d *dvbDecoder) finish(nextPtsMs, filmEndFileMs int64) {
	if d.openCue == nil || !d.openEmit {
		return
	}
	endMs := nextPtsMs
	if endMs <= d.openCue.StartMs {
		if d.openMaxEndMs > d.openCue.StartMs {
			endMs = d.openMaxEndMs
		} else if filmEndFileMs > d.openCue.StartMs {
			endMs = filmEndFileMs
		} else {
			endMs = d.openCue.StartMs + defaultMaxCueDurationMs
		}
	} else if d.openMaxEndMs > d.openCue.StartMs && d.openMaxEndMs < endMs {
		endMs = d.openMaxEndMs
	}
	if endMs > d.openCue.StartMs {
		d.openCue.EndMs = endMs
		d.cues = append(d.cues, *d.openCue)
	}
	d.openCue = nil
	d.openEmit = false
}

package subtitles

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"strconv"
	"strings"

	"jellyscale/internal/library"
)

// maxVobSubStartDelayMs is how far before a window's start DecodeWindow widens
// VobSub packet selection so an SPU whose STA_DSP delay pushes its display time
// across a window boundary is never missed.
const maxVobSubStartDelayMs int64 = 10_000

// defaultVobSubPalette is a neutral 16-entry RGB fallback palette used only
// when Matroska CodecPrivate omits a palette: line.
var defaultVobSubPalette = [16]color.NRGBA{
	{R: 0x00, G: 0x00, B: 0x00, A: 255},
	{R: 0xFF, G: 0xFF, B: 0xFF, A: 255},
	{R: 0x00, G: 0x00, B: 0x00, A: 255},
	{R: 0x80, G: 0x80, B: 0x80, A: 255},
	{R: 0xFF, G: 0xFF, B: 0x00, A: 255},
	{R: 0xFF, G: 0x00, B: 0x00, A: 255},
	{R: 0x00, G: 0xFF, B: 0x00, A: 255},
	{R: 0x00, G: 0x00, B: 0xFF, A: 255},
	{R: 0xC0, G: 0xC0, B: 0xC0, A: 255},
	{R: 0x40, G: 0x40, B: 0x40, A: 255},
	{R: 0xE0, G: 0xE0, B: 0xE0, A: 255},
	{R: 0x20, G: 0x20, B: 0x20, A: 255},
	{R: 0xA0, G: 0xA0, B: 0xA0, A: 255},
	{R: 0x60, G: 0x60, B: 0x60, A: 255},
	{R: 0xD0, G: 0xD0, B: 0xD0, A: 255},
	{R: 0x10, G: 0x10, B: 0x10, A: 255},
}

// parseVobSubCodecPrivate extracts canvas dimensions and the 16-color RGB
// palette from Matroska S_VOBSUB CodecPrivate (.idx header text).
func parseVobSubCodecPrivate(codecPrivate []byte, fallback BitmapCanvas) (BitmapCanvas, [16]color.NRGBA, bool) {
	canvas := fallback
	known := canvas.Width > 0 && canvas.Height > 0
	pal := defaultVobSubPalette
	if len(codecPrivate) == 0 {
		if !known {
			canvas = BitmapCanvas{Width: 720, Height: 480}
		}
		return canvas, pal, known
	}
	sc := bufio.NewScanner(bytes.NewReader(codecPrivate))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		lower := strings.ToLower(line)
		switch {
		case strings.HasPrefix(lower, "size:"):
			rest := strings.TrimSpace(line[5:])
			if parts := strings.SplitN(strings.ToLower(rest), "x", 2); len(parts) == 2 {
				w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
				h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
				if errW == nil && errH == nil && w > 0 && h > 0 && w <= MaxBitmapSide && h <= MaxBitmapSide {
					canvas = BitmapCanvas{Width: w, Height: h}
					known = true
				}
			}
		case strings.HasPrefix(lower, "palette:"):
			rest := strings.TrimSpace(line[8:])
			entries := strings.Split(rest, ",")
			for i := 0; i < len(entries) && i < 16; i++ {
				hexStr := strings.TrimPrefix(strings.TrimSpace(entries[i]), "#")
				if len(hexStr) != 6 {
					continue
				}
				v, err := strconv.ParseUint(hexStr, 16, 32)
				if err != nil {
					continue
				}
				pal[i] = color.NRGBA{
					R: uint8(v >> 16),
					G: uint8(v >> 8),
					B: uint8(v),
					A: 255,
				}
			}
		}
	}
	if !known {
		canvas = BitmapCanvas{Width: 720, Height: 480}
	}
	return canvas, pal, known
}

// decodeVobSubPackets decodes Matroska S_VOBSUB SPU packets using CodecPrivate
// palette/size, DCSQ control commands, interlaced 2-bit RLE, BlockDuration
// fallback, and tight transparent cropping.
func decodeVobSubPackets(packets []library.ImagePacket, codecPrivate []byte, nextPtsMs, filmEndFileMs int64, fallbackCanvas BitmapCanvas, budget decodeBudget) ([]DecodedCue, BitmapCanvas, bool, error) {
	defer budget.warnDrops("vobsub")
	canvas, pal16, known := parseVobSubCodecPrivate(codecPrivate, fallbackCanvas)
	if len(packets) == 0 {
		return nil, canvas, known, nil
	}
	var cues []DecodedCue
	for i, pkt := range packets {
		next := nextPtsMs
		if i+1 < len(packets) {
			next = packets[i+1].PtsMs
		}
		cue, err := decodeVobSubPacket(pkt, pal16, canvas, next, filmEndFileMs, &budget)
		if err != nil {
			return nil, BitmapCanvas{}, false, err
		}
		if len(cue.Objects) > 0 {
			cues = append(cues, cue)
		}
	}
	return cues, canvas, known, nil
}

func decodeVobSubPacket(pkt library.ImagePacket, pal16 [16]color.NRGBA, canvas BitmapCanvas, nextPtsMs, filmEndFileMs int64, budget *decodeBudget) (DecodedCue, error) {
	data := pkt.Data
	if len(data) < 4 {
		return DecodedCue{}, nil
	}
	spuSize := int(binary.BigEndian.Uint16(data[0:2]))
	ctrlOff := int(binary.BigEndian.Uint16(data[2:4]))
	if spuSize > 0 && spuSize < len(data) {
		data = data[:spuSize]
	}
	if ctrlOff < 4 || ctrlOff+4 > len(data) {
		return DecodedCue{}, nil
	}

	var (
		forced       bool
		hasStart     bool
		startDelayMs int64
		hasStop      bool
		stopDelayMs  int64
		colorIdx     = [4]uint8{0, 1, 2, 3}
		alpha        = [4]uint8{0, 255, 255, 255}
		hasArea      bool
		x1, y1       int
		x2, y2       int
		hasFields    bool
		topOff       int
		botOff       int
	)

	// Walk Display Control Sequence Table (DCSQ) chain, bounded to avoid loops.
	pos := ctrlOff
	for range 64 {
		if pos < 4 || pos+4 > len(data) {
			break
		}
		delay := int64(binary.BigEndian.Uint16(data[pos : pos+2]))
		delayMs := (delay*1024 + 45) / 90 // units of 1024/90000 s
		nextOff := int(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
		cmd := pos + 4
		for cmd < len(data) {
			op := data[cmd]
			cmd++
			switch op {
			case 0x00: // FSTA_DSP (forced start)
				forced = true
				if !hasStart {
					hasStart = true
					startDelayMs = delayMs
				}
			case 0x01: // STA_DSP (start)
				if !hasStart {
					hasStart = true
					startDelayMs = delayMs
				}
			case 0x02: // STP_DSP (stop)
				hasStop = true
				stopDelayMs = delayMs
			case 0x03: // SET_COLOR: [e2:4|e1:4], [p:4|b:4]
				if cmd+2 > len(data) {
					cmd = len(data)
					break
				}
				b0, b1 := data[cmd], data[cmd+1]
				cmd += 2
				colorIdx[3] = b0 >> 4
				colorIdx[2] = b0 & 0x0F
				colorIdx[1] = b1 >> 4
				colorIdx[0] = b1 & 0x0F
			case 0x04: // SET_CONTR: [a3:4|a2:4], [a1:4|a0:4]
				if cmd+2 > len(data) {
					cmd = len(data)
					break
				}
				b0, b1 := data[cmd], data[cmd+1]
				cmd += 2
				alpha[3] = (b0 >> 4) * 17
				alpha[2] = (b0 & 0x0F) * 17
				alpha[1] = (b1 >> 4) * 17
				alpha[0] = (b1 & 0x0F) * 17
			case 0x05: // SET_DAREA: 6 bytes
				if cmd+6 > len(data) {
					cmd = len(data)
					break
				}
				b := data[cmd : cmd+6]
				cmd += 6
				x1 = int(b[0])<<4 | int(b[1]>>4)
				x2 = int(b[1]&0x0F)<<8 | int(b[2])
				y1 = int(b[3])<<4 | int(b[4]>>4)
				y2 = int(b[4]&0x0F)<<8 | int(b[5])
				hasArea = true
			case 0x06: // SET_DSPXA: 2-byte top field offset, 2-byte bottom field offset
				if cmd+4 > len(data) {
					cmd = len(data)
					break
				}
				topOff = int(binary.BigEndian.Uint16(data[cmd : cmd+2]))
				botOff = int(binary.BigEndian.Uint16(data[cmd+2 : cmd+4]))
				cmd += 4
				hasFields = true
			case 0x07: // CHG_COLCON: 2-byte parameter length (includes the 2 length bytes)
				if cmd+2 > len(data) {
					cmd = len(data)
					break
				}
				paramLen := int(binary.BigEndian.Uint16(data[cmd : cmd+2]))
				if paramLen < 2 || cmd+paramLen > len(data) {
					cmd = len(data)
					break
				}
				cmd += paramLen
			case 0xFF: // CMD_END
				cmd = len(data)
			default:
				cmd = len(data)
			}
		}
		if nextOff <= pos || nextOff >= len(data) {
			break
		}
		pos = nextOff
	}

	if !hasArea || !hasFields {
		return DecodedCue{}, nil
	}
	w := x2 - x1 + 1
	h := y2 - y1 + 1
	if !validBitmapDims(w, h) {
		budget.dropped++
		return DecodedCue{}, nil
	}

	pal4 := make(color.Palette, 4)
	for i := range 4 {
		c := pal16[colorIdx[i]&0x0F]
		c.A = alpha[i]
		if c.A == 0 {
			c = color.NRGBA{}
		}
		pal4[i] = c
	}

	pix := make([]byte, w*h)
	decodeVobSubField(data, topOff, ctrlOff, pix, w, h, 0)
	decodeVobSubField(data, botOff, ctrlOff, pix, w, h, 1)

	img := &image.Paletted{
		Pix:     pix,
		Stride:  w,
		Rect:    image.Rect(0, 0, w, h),
		Palette: pal4,
	}
	cropped, err := budget.cropTransparent(x1, y1, img, canvas)
	if err != nil || cropped.Image == nil {
		return DecodedCue{}, err
	}

	if startDelayMs > maxVobSubStartDelayMs && budget.logger != nil {
		budget.logger.Warn("vobsub start delay exceeds window lookback", "ptsMs", pkt.PtsMs, "startDelayMs", startDelayMs, "maxStartDelayMs", maxVobSubStartDelayMs)
	}
	startMs := pkt.PtsMs + startDelayMs
	var endMs int64
	switch {
	case hasStop && stopDelayMs > startDelayMs:
		endMs = pkt.PtsMs + stopDelayMs
	case pkt.DurationMs > 0 && pkt.PtsMs+pkt.DurationMs > startMs:
		endMs = pkt.PtsMs + pkt.DurationMs
	case nextPtsMs > startMs:
		endMs = min(nextPtsMs, startMs+defaultMaxCueDurationMs)
	case filmEndFileMs > startMs:
		endMs = min(filmEndFileMs, startMs+defaultMaxCueDurationMs)
	default:
		endMs = startMs + defaultMaxCueDurationMs
	}
	if endMs <= startMs {
		return DecodedCue{}, nil
	}

	return DecodedCue{
		StartMs: startMs,
		EndMs:   endMs,
		Forced:  forced,
		Objects: []DecodedObject{cropped},
	}, nil
}

type nibbleReader struct {
	data   []byte
	nibPos int
	nibEnd int
}

func (nr *nibbleReader) next() (int, bool) {
	if nr.nibPos >= nr.nibEnd {
		return 0, false
	}
	b := nr.data[nr.nibPos>>1]
	var v int
	if nr.nibPos&1 == 0 {
		v = int(b >> 4)
	} else {
		v = int(b & 0x0F)
	}
	nr.nibPos++
	return v, true
}

func (nr *nibbleReader) alignByte() {
	if nr.nibPos&1 != 0 {
		nr.nibPos++
	}
}

func decodeVobSubField(data []byte, fieldOff, limit int, pix []byte, w, h, startRow int) {
	if fieldOff < 0 || fieldOff >= limit || limit > len(data) {
		return
	}
	nr := nibbleReader{
		data:   data,
		nibPos: fieldOff * 2,
		nibEnd: limit * 2,
	}
	for y := startRow; y < h; y += 2 {
		x := 0
		rowOff := y * w
		for x < w {
			n, ok := nr.next()
			if !ok {
				return
			}
			var v int
			if n >= 4 {
				v = n
			} else {
				n2, ok := nr.next()
				if !ok {
					return
				}
				v = (n << 4) | n2
				if v < 16 {
					n3, ok := nr.next()
					if !ok {
						return
					}
					v = (v << 4) | n3
					if v < 64 {
						n4, ok := nr.next()
						if !ok {
							return
						}
						v = (v << 4) | n4
					}
				}
			}
			count := v >> 2
			col := byte(v & 3)
			if count == 0 {
				count = w - x // 0 means fill to end of line.
			}
			fill := min(count, w-x)
			if col != 0 {
				row := pix[rowOff+x : rowOff+x+fill]
				for k := range row {
					row[k] = col
				}
			}
			x += fill
		}
		nr.alignByte()
	}
}

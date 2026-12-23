package subtitles

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

func beBytes(vals ...any) []byte {
	var b bytes.Buffer
	for _, v := range vals {
		_ = binary.Write(&b, binary.BigEndian, v)
	}
	return b.Bytes()
}

func pgsSeg(segType byte, payload []byte) []byte {
	return append(beBytes(segType, uint16(len(payload))), payload...)
}

// buildPGSPacket constructs a Matroska-framed PGS display set (no "PG"+PTS+DTS header).
func buildPGSPacket(segs ...[]byte) []byte {
	return bytes.Join(segs, nil)
}

func TestPGSDecoderMultiObjectMultiSegmentCroppedCanvasAndBackToBack(t *testing.T) {
	// Non-1080 cropped Blu-ray active-area canvas (1920x1038), matching real-media findings.
	const canvasW, canvasH = 1920, 1038

	// Palette: entry 0 transparent, entry 1 opaque yellow, entry 2 half-alpha white (soft edge).
	pds := pgsSeg(pgsSegPDS, []byte{
		0, 0, // palette ID 0, version 0
		1, 219, 138, 16, 255, // yellow opaque
		2, 235, 128, 128, 128, // white half-alpha
	})

	// Object 0: 40x20 with transparent 4px padding on all sides, inner 32x12 yellow+edge,
	// split across TWO multi-segment ODS segments (0x80 first, 0x40 last).
	var rle0 bytes.Buffer
	for row := range 20 {
		if row < 4 || row >= 16 {
			// 40 transparent pixels + EOL
			rle0.Write([]byte{0, 40, 0, 0})
		} else {
			// 4 transparent, 1 soft-edge (2), 30 yellow (1), 1 soft-edge (2), 4 transparent, EOL
			rle0.Write([]byte{0, 4, 2, 0, 0x80 | 30, 1, 2, 0, 4, 0, 0})
		}
	}
	rleBytes0 := rle0.Bytes()
	mid := len(rleBytes0) / 2
	dataLen0 := len(rleBytes0) + 4
	ods0First := pgsSeg(pgsSegODS, append(beBytes(
		uint16(0), byte(0), byte(0x80), // id=0, ver=0, first-in-sequence
		byte(dataLen0>>16), byte(dataLen0>>8), byte(dataLen0),
		uint16(40), uint16(20),
	), rleBytes0[:mid]...))
	ods0Last := pgsSeg(pgsSegODS, append(beBytes(
		uint16(0), byte(0), byte(0x40), // id=0, ver=0, last-in-sequence
	), rleBytes0[mid:]...))

	// Object 1: 60x10 solid yellow rectangle.
	row1 := []byte{0, 0x80 | 60, 1, 0, 0}
	rle1 := bytes.Repeat(row1, 10)
	dataLen1 := len(rle1) + 4
	ods1 := pgsSeg(pgsSegODS, append(beBytes(
		uint16(1), byte(0), byte(0xC0),
		byte(dataLen1>>16), byte(dataLen1>>8), byte(dataLen1),
		uint16(60), uint16(10),
	), rle1...))

	// PCS helper.
	pcs := func(state byte, objs ...[]byte) []byte {
		body := beBytes(uint16(canvasW), uint16(canvasH), byte(0x10), uint16(0), state, byte(0), byte(0), byte(len(objs)))
		return pgsSeg(pgsSegPCS, append(body, bytes.Join(objs, nil)...))
	}
	compObj := func(id uint16, flags byte, x, y uint16) []byte {
		return beBytes(id, byte(0), flags, x, y)
	}
	endSeg := pgsSeg(pgsSegEND, nil)

	// Cue 1 at 10,000 ms (file clock, fileStartMs=7500 -> cue clock 2500 ms):
	// Two objects (top forced + bottom) with multi-segment ODS0 and ODS1.
	pkt1 := library.ImagePacket{
		PtsMs: 10_000,
		Data: buildPGSPacket(
			pcs(0x80, compObj(0, 0x40, 100, 60), compObj(1, 0x00, 800, 900)),
			pds, ods0First, ods0Last, ods1, endSeg,
		),
	}
	// Cue 2 at 13,000 ms (back-to-back replacement with NO intervening clear DS!):
	// Normal-case update reusing Object 1 without resending ODS1, plus cropping Object 1 to 20x6 at (10,2).
	croppedObj1 := append(beBytes(uint16(1), byte(0), byte(0x80), uint16(500), uint16(500)), beBytes(uint16(10), uint16(2), uint16(20), uint16(6))...)
	pkt2 := library.ImagePacket{
		PtsMs: 13_000,
		Data:  buildPGSPacket(pcs(0x00, croppedObj1), endSeg),
	}
	// Clear DS at 16,500 ms.
	pkt3 := library.ImagePacket{
		PtsMs: 16_500,
		Data:  buildPGSPacket(pcs(0x80), endSeg),
	}
	// Cue 3 starting in window 0 at 306,500 ms file clock (299,000 ms cue clock) and ending at 309,000 ms (301,500 ms cue clock).
	pkt4 := library.ImagePacket{
		PtsMs: 306_500,
		Data:  buildPGSPacket(pcs(0x80, compObj(1, 0x00, 800, 900)), pds, ods1, endSeg),
	}

	rawCues, canvas, _, err := decodePGSPackets(nil, []library.ImagePacket{pkt1, pkt2, pkt3, pkt4}, 309_000, 600_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes})
	if err != nil {
		t.Fatal(err)
	}
	if canvas.Width != canvasW || canvas.Height != canvasH {
		t.Fatalf("canvas = %+v, want %dx%d", canvas, canvasW, canvasH)
	}
	cues := normalizeCues(rawCues, 7500, 0, BitmapWindowMs)
	if len(cues) != 3 {
		t.Fatalf("got %d cues, want 3: %+v", len(cues), cues)
	}

	// Cue 0: [2500, 5500), forced=true, 2 objects; object 0 tightly cropped from 40x20@(100,60) to 32x12@(104,64).
	c0 := cues[0]
	if c0.StartMs != 2500 || c0.EndMs != 5500 || !c0.Forced || len(c0.Objects) != 2 {
		t.Fatalf("cue 0 = start:%d end:%d forced:%v objs:%d", c0.StartMs, c0.EndMs, c0.Forced, len(c0.Objects))
	}
	if o0 := c0.Objects[0]; o0.X != 104 || o0.Y != 64 || o0.Image.Bounds().Dx() != 32 || o0.Image.Bounds().Dy() != 12 {
		t.Errorf("cue 0 obj 0 = pos(%d,%d) size(%dx%d), want (104,64) 32x12", o0.X, o0.Y, o0.Image.Bounds().Dx(), o0.Image.Bounds().Dy())
	}
	// Verify half-alpha edge pixel preserved straight NRGBA without premultiplication loss.
	edgeCol := color.NRGBAModel.Convert(c0.Objects[0].Image.At(0, 0)).(color.NRGBA)
	if edgeCol.A != 128 || edgeCol.R < 250 || edgeCol.G < 250 || edgeCol.B < 250 {
		t.Errorf("soft edge color = %+v, want straight white at alpha 128", edgeCol)
	}

	// Cue 1: back-to-back [5500, 9000), not forced, 1 cropped object 20x6 at (500,500).
	c1 := cues[1]
	if c1.StartMs != 5500 || c1.EndMs != 9000 || c1.Forced || len(c1.Objects) != 1 {
		t.Fatalf("cue 1 = start:%d end:%d forced:%v objs:%d", c1.StartMs, c1.EndMs, c1.Forced, len(c1.Objects))
	}
	if o := c1.Objects[0]; o.X != 500 || o.Y != 500 || o.Image.Bounds().Dx() != 20 || o.Image.Bounds().Dy() != 6 {
		t.Errorf("cue 1 obj 0 = pos(%d,%d) size(%dx%d), want (500,500) 20x6", o.X, o.Y, o.Image.Bounds().Dx(), o.Image.Bounds().Dy())
	}

	// Cue 2: starts at 299,000 ms (window 0), ends at 301,500 ms (window 1).
	c2 := cues[2]
	if c2.StartMs != 299_000 || c2.EndMs != 301_500 {
		t.Errorf("cue 2 = [%d, %d), want [299000, 301500)", c2.StartMs, c2.EndMs)
	}

	// Verify both bitmap-cues-png output AND OCR PGM conversion from the same DecodedCue!
	pack, manifestCues, err := BuildBitmapWindow(cues, 0)
	if err != nil {
		t.Fatalf("BuildBitmapWindow: %v", err)
	}
	manifest := BuildBitmapManifest(canvas, 600_000, false, []int{0}, false, manifestCues)
	assertPacksDecodeCleanly(t, manifest, map[int][]byte{0: pack})

	// OCR-style consumer: render DecodedCue.Objects[0].Image directly to P5 PGM grayscale bytes.
	pgm := palettedToPGM(c0.Objects[0].Image)
	if !bytes.HasPrefix(pgm, []byte("P5\n32 12\n255\n")) {
		t.Errorf("OCR PGM header mismatch: got %q", pgm[:min(len(pgm), 20)])
	}
}

func TestVobSubDecoderTightCropBlockDurationAndForced(t *testing.T) {
	// Build an SPU whose SET_DAREA spans almost the full 720x480 frame (like real DVD rips),
	// with only a 64x24 yellow rectangle at (200, 360) and NO STP_DSP (relying on Matroska 0x9B BlockDuration).
	codecPrivate := []byte("# VobSub index file, v7\nsize: 720x480\npalette: 000000, ffeb00, 000000, ffffff\n")
	const areaX, areaY, areaW, areaH = 0, 2, 720, 476

	// Encode RLE runs per row: transparent rows use 00 00 (EOL color 0); active rows [358..381] have
	// 200 transparent (color 0), 64 yellow (color 1), rest transparent (00 00).
	encodeRun := func(buf *bytes.Buffer, nibbles *[]byte, count int, col byte) {
		for count > 0 {
			chunk := min(count, 255)
			switch {
			case chunk <= 3:
				*nibbles = append(*nibbles, byte((chunk<<2)|int(col)))
			case chunk <= 15:
				v := (chunk << 2) | int(col)
				*nibbles = append(*nibbles, byte(v>>4), byte(v&0xF))
			case chunk <= 63:
				v := (chunk << 2) | int(col)
				*nibbles = append(*nibbles, byte(v>>8), byte((v>>4)&0xF), byte(v&0xF))
			default:
				v := (chunk << 2) | int(col)
				*nibbles = append(*nibbles, byte(v>>12), byte((v>>8)&0xF), byte((v>>4)&0xF), byte(v&0xF))
			}
			count -= chunk
		}
	}
	buildField := func(startRow int) []byte {
		var out bytes.Buffer
		for row := startRow; row < areaH; row += 2 {
			y := areaY + row
			var nibs []byte
			if y >= 360 && y < 384 {
				encodeRun(&out, &nibs, 200, 0)
				encodeRun(&out, &nibs, 64, 1)
				nibs = append(nibs, 0, 0, 0, 0) // EOL color 0
			} else {
				nibs = append(nibs, 0, 0, 0, 0) // whole row color 0
			}
			if len(nibs)%2 != 0 {
				nibs = append(nibs, 0)
			}
			for i := 0; i < len(nibs); i += 2 {
				out.WriteByte((nibs[i] << 4) | nibs[i+1])
			}
		}
		return out.Bytes()
	}
	topField := buildField(0)
	botField := buildField(1)
	const head = 4
	ctrlOff := head + len(topField) + len(botField)
	x1, y1, x2, y2 := areaX, areaY, areaX+areaW-1, areaY+areaH-1

	var spu bytes.Buffer
	spu.Write(beBytes(uint16(0), uint16(ctrlOff)))
	spu.Write(topField)
	spu.Write(botField)
	// Single DCSQ with FSTA_DSP (0x00 forced), SET_COLOR (color 1 -> pal 1), SET_CONTR (color 1 -> alpha 15),
	// CHG_COLCON (empty 2-byte param to verify skip), SET_DAREA, SET_DSPXA, CMD_END — NO STP_DSP!
	spu.Write(beBytes(
		uint16(0), uint16(ctrlOff), // delay=0, next=self (last DCSQ)
		byte(0x00), // FSTA_DSP (forced)
		byte(0x03), byte(0x00), byte(0x10),
		byte(0x04), byte(0x00), byte(0xF0),
		byte(0x07), uint16(2), // CHG_COLCON (2-byte length = no extra bytes)
		byte(0x05), byte(x1>>4), byte((x1&0xF)<<4|x2>>8), byte(x2), byte(y1>>4), byte((y1&0xF)<<4|y2>>8), byte(y2),
		byte(0x06), uint16(head), uint16(head+len(topField)),
		byte(0xFF),
	))
	raw := spu.Bytes()
	binary.BigEndian.PutUint16(raw[0:2], uint16(len(raw)))

	pkt := library.ImagePacket{PtsMs: 12_000, DurationMs: 2800, Data: raw}
	cues, canvas, _, err := decodeVobSubPackets([]library.ImagePacket{pkt}, codecPrivate, -1, 60_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes})
	if err != nil {
		t.Fatal(err)
	}
	if canvas.Width != 720 || canvas.Height != 480 {
		t.Fatalf("canvas = %+v, want 720x480", canvas)
	}
	if len(cues) != 1 {
		t.Fatalf("got %d cues, want 1", len(cues))
	}
	cue := cues[0]
	if cue.StartMs != 12_000 || cue.EndMs != 14_800 || !cue.Forced || len(cue.Objects) != 1 {
		t.Fatalf("cue = start:%d end:%d forced:%v objs:%d; want 12000/14800/true/1", cue.StartMs, cue.EndMs, cue.Forced, len(cue.Objects))
	}
	obj := cue.Objects[0]
	// Tight transparent crop MUST shrink full-frame 720x476 down to exact 64x24 at (200, 360)!
	if obj.X != 200 || obj.Y != 360 || obj.Image.Bounds().Dx() != 64 || obj.Image.Bounds().Dy() != 24 {
		t.Errorf("cropped object = pos(%d,%d) size(%dx%d), want (200,360) 64x24", obj.X, obj.Y, obj.Image.Bounds().Dx(), obj.Image.Bounds().Dy())
	}
	gotColor := color.NRGBAModel.Convert(obj.Image.At(0, 0)).(color.NRGBA)
	wantColor := color.NRGBA{R: 0xFF, G: 0xEB, B: 0x00, A: 255}
	if gotColor != wantColor {
		t.Errorf("decoded pixel = %+v, want %+v", gotColor, wantColor)
	}
}

func TestDVBDecoderDDSCLUTRegionsAndPixelEncodings(t *testing.T) {
	// 5-byte Matroska S_DVBSUB CodecPrivate: composition_page_id=1, ancillary_page_id=2, type=0x10.
	codecPrivate := []byte{0x00, 0x01, 0x00, 0x02, 0x10}
	dvbSeg := func(segType byte, pageID uint16, payload []byte) []byte {
		return append(beBytes(byte(0x0F), segType, pageID, uint16(len(payload))), payload...)
	}

	// DDS (0x14): 1280x720 canvas with display window offset (10, 20).
	dds := dvbSeg(dvbSegDDS, 1, beBytes(
		byte(0x08),                // display_window_flag = 1
		uint16(1279), uint16(719), // 1280x720
		uint16(10), uint16(1269), // winXMin=10, winXMax=1269
		uint16(20), uint16(709), // winYMin=20, winYMax=709
	))
	// CDS (0x12) on ancillary page 2: 4-bit entry 1 = bright white opaque (full-range Y=235, Cr=128, Cb=128, T=0),
	// entry 0 = transparent (Y=0).
	cds := dvbSeg(dvbSegCDS, 2, []byte{
		0, 0, // clut_id=0, ver=0
		0, 0x41, 0, 128, 128, 255, // entry 0: 4-bit, full-range, transparent
		1, 0x41, 235, 128, 128, 0, // entry 1: 4-bit, full-range, opaque white
	})
	// PCS (0x10): timeout=4s, state=mode_change(2 -> 0x08), 1 region (id=0 at x=100, y=500).
	pcs := dvbSeg(dvbSegPCS, 1, beBytes(byte(4), byte(0x08), byte(0), byte(0), uint16(100), uint16(500)))
	// RCS (0x11): region 0, fill=1, 40x16, 4-bit depth (2<<2=0x08), clut=0, bg=0, object id=1 at (4,2).
	rcs := dvbSeg(dvbSegRCS, 1, beBytes(
		byte(0), byte(0x08), uint16(40), uint16(16),
		byte(0x08), byte(0), byte(0), byte(0),
		uint16(1), uint16(4), uint16(2),
	))
	// ODS (0x13) on ancillary page 2: object 1, 4-bit pixel string drawing 16 pixels of color 1 per line across 4 pairs of lines (height 8),
	// with bottom_field_len=0 so top field duplicates onto odd lines per ETSI EN 300 743!
	// 4-bit run of 16 pixels of color 1:
	//   code 0 (0000), sw=1, sw2=1, sw3=10 (run 9..24: 4-bit len = 16-9 = 7 = 0111), color = 0001 -> bits: 0000 1110 0111 0001 = 0x0E 0x71
	//   end of 4-bit string: 0000 0000 = 0x00
	line4Bit := []byte{0x11, 0x0E, 0x71, 0x00, 0xF0}
	topField := bytes.Repeat(line4Bit, 4)
	ods := dvbSeg(dvbSegODS, 2, append(beBytes(uint16(1), byte(0), uint16(len(topField)), uint16(0)), topField...))
	eds := dvbSeg(dvbSegEDS, 1, nil)

	// Ignored segment for unrelated page 99 to prove page filtering works.
	ignoredPCS := dvbSeg(dvbSegPCS, 99, beBytes(byte(1), byte(0x08)))

	pkt1 := library.ImagePacket{
		PtsMs:      5_000,
		DurationMs: -1,
		Data:       append([]byte{0x20, 0x00}, bytes.Join([][]byte{dds, pcs, rcs, cds, ods, ignoredPCS, eds}, nil)...),
	}
	// Clear PCS arrives 10s later (15,000 ms), so pageTimeout=4s caps cue end at 9,000 ms!
	pkt2 := library.ImagePacket{
		PtsMs:      15_000,
		DurationMs: -1,
		Data:       bytes.Join([][]byte{dvbSeg(dvbSegPCS, 1, beBytes(byte(2), byte(0x08))), eds}, nil),
	}

	cues, canvas, _, err := decodeDVBPackets(nil, []library.ImagePacket{pkt1, pkt2}, codecPrivate, -1, 60_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes})
	if err != nil {
		t.Fatal(err)
	}
	if canvas.Width != 1280 || canvas.Height != 720 {
		t.Fatalf("canvas = %+v, want 1280x720", canvas)
	}
	if len(cues) != 1 {
		t.Fatalf("got %d cues, want 1", len(cues))
	}
	cue := cues[0]
	if cue.StartMs != 5_000 || cue.EndMs != 9_000 || len(cue.Objects) != 1 {
		t.Fatalf("cue = start:%d end:%d objs:%d; want 5000/9000/1", cue.StartMs, cue.EndMs, len(cue.Objects))
	}
	obj := cue.Objects[0]
	// Position: win(10,20) + reg(100,500) + obj(4,2) = (114, 522), size 16x8.
	if obj.X != 114 || obj.Y != 522 || obj.Image.Bounds().Dx() != 16 || obj.Image.Bounds().Dy() != 8 {
		t.Errorf("DVB object = pos(%d,%d) size(%dx%d), want (114,522) 16x8", obj.X, obj.Y, obj.Image.Bounds().Dx(), obj.Image.Bounds().Dy())
	}
	pix := color.NRGBAModel.Convert(obj.Image.At(0, 1)).(color.NRGBA) // odd row duplicated from top field
	if pix.A != 255 || pix.R < 250 || pix.G < 250 || pix.B < 250 {
		t.Errorf("DVB odd-row pixel = %+v, want opaque white", pix)
	}
}

// Complete, valid packets exceeding MaxBitmapArea or MaxBitmapSide must be
// rejected across all three codecs (PGS, VobSub, DVB), while an identical
// control packet within limits decodes to 1 visible cue.
func TestPixelBombRejectedSafelyAcrossAllCodecs(t *testing.T) {
	t.Run("PGS", func(t *testing.T) {
		buildCompletePGS := func(w, h int) library.ImagePacket {
			pds := pgsSeg(pgsSegPDS, []byte{0, 0, 1, 219, 138, 16, 255})
			pcs := pgsSeg(pgsSegPCS, beBytes(
				uint16(min(w, MaxBitmapSide)), uint16(min(h, MaxBitmapSide)),
				byte(0x10), uint16(0), byte(0x80), byte(0), byte(0), byte(1),
				uint16(0), byte(0), byte(0), uint16(0), uint16(0),
			))
			// Complete RLE: 1 non-transparent pixel on row 0, then EOL.
			rle := []byte{1, 0, 0}
			dl := len(rle) + 4
			ods := pgsSeg(pgsSegODS, append(beBytes(
				uint16(0), byte(0), byte(0xC0),
				byte(dl>>16), byte(dl>>8), byte(dl),
				uint16(w), uint16(h),
			), rle...))
			return library.ImagePacket{PtsMs: 1000, Data: buildPGSPacket(pcs, pds, ods, pgsSeg(pgsSegEND, nil))}
		}
		if cues, _, _, err := decodePGSPackets(nil, []library.ImagePacket{buildCompletePGS(2000, 2000)}, 3000, 10_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes}); err != nil {
			t.Fatal(err)
		} else if len(cues) != 0 {
			t.Errorf("PGS over MaxBitmapArea (2000x2000) emitted %d cues, want 0", len(cues))
		}
		if cues, _, _, err := decodePGSPackets(nil, []library.ImagePacket{buildCompletePGS(MaxBitmapSide+1, 2)}, 3000, 10_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes}); err != nil {
			t.Fatal(err)
		} else if len(cues) != 0 {
			t.Errorf("PGS over MaxBitmapSide (%dx2) emitted %d cues, want 0", MaxBitmapSide+1, len(cues))
		}
		if cues, _, _, err := decodePGSPackets(nil, []library.ImagePacket{buildCompletePGS(64, 32)}, 3000, 10_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes}); err != nil {
			t.Fatal(err)
		} else if len(cues) != 1 {
			t.Fatalf("PGS within-limit control (64x32) emitted %d cues, want 1", len(cues))
		}
	})

	t.Run("VobSub", func(t *testing.T) {
		codecPrivate := []byte("size: 4096x2048\npalette: 000000, ffeb00\n")
		buildCompleteVobSub := func(w, h int) library.ImagePacket {
			// Single 2-byte row command (00 01 = fill whole line with color 1) for top field.
			top := []byte{0, 1}
			bot := []byte{0, 1}
			const head = 4
			ctrl := head + len(top) + len(bot)
			x2, y2 := w-1, h-1
			var spu bytes.Buffer
			spu.Write(beBytes(uint16(0), uint16(ctrl)))
			spu.Write(top)
			spu.Write(bot)
			spu.Write(beBytes(
				uint16(0), uint16(ctrl),
				byte(0x01),
				byte(0x03), byte(0x00), byte(0x10),
				byte(0x04), byte(0x00), byte(0xF0),
				byte(0x05), byte(0), byte(x2>>8), byte(x2), byte(0), byte(y2>>8), byte(y2),
				byte(0x06), uint16(head), uint16(head+len(top)),
				byte(0xFF),
			))
			raw := spu.Bytes()
			binary.BigEndian.PutUint16(raw[0:2], uint16(len(raw)))
			return library.ImagePacket{PtsMs: 1000, DurationMs: 2000, Data: raw}
		}
		// 2000x1040 = 2,080,000 > MaxBitmapArea (2,073,600) while fitting 12-bit SET_DAREA.
		if cues, _, _, err := decodeVobSubPackets([]library.ImagePacket{buildCompleteVobSub(2000, 1040)}, codecPrivate, -1, 10_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes}); err != nil {
			t.Fatal(err)
		} else if len(cues) != 0 {
			t.Errorf("VobSub over MaxBitmapArea (2000x1040) emitted %d cues, want 0", len(cues))
		}
		if cues, _, _, err := decodeVobSubPackets([]library.ImagePacket{buildCompleteVobSub(64, 32)}, codecPrivate, -1, 10_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes}); err != nil {
			t.Fatal(err)
		} else if len(cues) != 1 {
			t.Fatalf("VobSub within-limit control (64x32) emitted %d cues, want 1", len(cues))
		}
	})

	t.Run("DVB", func(t *testing.T) {
		dvbSeg := func(segType byte, payload []byte) []byte {
			return append(beBytes(byte(0x0F), segType, uint16(1), uint16(len(payload))), payload...)
		}
		buildCompleteDVB := func(w, h int) library.ImagePacket {
			dds := dvbSeg(dvbSegDDS, beBytes(byte(0), uint16(min(w, MaxBitmapSide)-1), uint16(min(h, MaxBitmapSide)-1)))
			pcs := dvbSeg(dvbSegPCS, beBytes(byte(4), byte(0x08), byte(0), byte(0), uint16(0), uint16(0)))
			// RCS fills entire region with color 1 (opaque white in default 4-bit CLUT).
			rcs := dvbSeg(dvbSegRCS, beBytes(byte(0), byte(0x08), uint16(w), uint16(h), byte(0x08), byte(0), byte(0), byte(0x10)))
			eds := dvbSeg(dvbSegEDS, nil)
			return library.ImagePacket{PtsMs: 1000, DurationMs: 2000, Data: bytes.Join([][]byte{dds, pcs, rcs, eds}, nil)}
		}
		if cues, _, _, err := decodeDVBPackets(nil, []library.ImagePacket{buildCompleteDVB(2000, 2000)}, nil, -1, 10_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes}); err != nil {
			t.Fatal(err)
		} else if len(cues) != 0 {
			t.Errorf("DVB over MaxBitmapArea (2000x2000) emitted %d cues, want 0", len(cues))
		}
		if cues, _, _, err := decodeDVBPackets(nil, []library.ImagePacket{buildCompleteDVB(MaxBitmapSide+1, 2)}, nil, -1, 10_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes}); err != nil {
			t.Fatal(err)
		} else if len(cues) != 0 {
			t.Errorf("DVB over MaxBitmapSide (%dx2) emitted %d cues, want 0", MaxBitmapSide+1, len(cues))
		}
		if cues, _, _, err := decodeDVBPackets(nil, []library.ImagePacket{buildCompleteDVB(64, 32)}, nil, -1, 10_000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes}); err != nil {
			t.Fatal(err)
		} else if len(cues) != 1 {
			t.Fatalf("DVB within-limit control (64x32) emitted %d cues, want 1", len(cues))
		}
	})
}

// Per-decoder caps bound live objects/regions and aggregate pixel/buffer bytes
// deterministically without relying on runtime RSS or MemStats.
func TestDecoderMemoryCapsPGSAndDVB(t *testing.T) {
	t.Run("PGS live object count cap", func(t *testing.T) {
		dec := &pgsDecoder{palettes: map[uint8]color.Palette{}, objects: map[uint16]*pgsObject{}}
		rle := []byte{1, 0, 0}
		dl := len(rle) + 4
		for id := range maxPGSLiveObjects + 5 {
			ods := append(beBytes(uint16(id), byte(0), byte(0xC0), byte(dl>>16), byte(dl>>8), byte(dl), uint16(8), uint16(8)), rle...)
			dec.parseODS(ods)
		}
		if len(dec.objects) != maxPGSLiveObjects {
			t.Fatalf("PGS live objects = %d, want capped at %d", len(dec.objects), maxPGSLiveObjects)
		}
		if _, exists := dec.objects[uint16(maxPGSLiveObjects)]; exists {
			t.Errorf("object ID %d past maxPGSLiveObjects was accepted", maxPGSLiveObjects)
		}
	})

	t.Run("PGS aggregate byte cap", func(t *testing.T) {
		dec := &pgsDecoder{palettes: map[uint8]color.Palette{}, objects: map[uint16]*pgsObject{}}
		// Each 1920x1000 object is 1,920,000 bytes (< MaxBitmapArea); 10 of them exceed 16 MiB.
		rle := []byte{1, 0, 0}
		dl := len(rle) + 4
		for id := range 12 {
			ods := append(beBytes(uint16(id), byte(0), byte(0xC0), byte(dl>>16), byte(dl>>8), byte(dl), uint16(1920), uint16(1000)), rle...)
			dec.parseODS(ods)
		}
		wantMaxObjs := maxPGSDecoderBytes / (1920 * 1000)
		if len(dec.objects) != wantMaxObjs {
			t.Fatalf("PGS stored %d large objects, want %d under %d-byte cap", len(dec.objects), wantMaxObjs, maxPGSDecoderBytes)
		}
		if dec.liveBytes > maxPGSDecoderBytes {
			t.Fatalf("PGS liveBytes = %d, exceeds cap %d", dec.liveBytes, maxPGSDecoderBytes)
		}
	})

	t.Run("PGS does not pre-allocate declared ODS length", func(t *testing.T) {
		dec := &pgsDecoder{palettes: map[uint8]color.Palette{}, objects: map[uint16]*pgsObject{}}
		declaredLen := maxPGSObjectBytes - 16
		tinyChunk := []byte{1, 2, 3, 4}
		for id := range maxPGSLiveObjects {
			ods := append(beBytes(uint16(id), byte(0), byte(0x80), byte(declaredLen>>16), byte(declaredLen>>8), byte(declaredLen), uint16(16), uint16(16)), tinyChunk...)
			dec.parseODS(ods)
			if obj := dec.objects[uint16(id)]; obj != nil && cap(obj.rleBuf) > 64 {
				t.Fatalf("object %d pre-allocated cap=%d from declaredLen=%d, want incremental allocation from %d received bytes", id, cap(obj.rleBuf), declaredLen, len(tinyChunk))
			}
		}
		if dec.liveBytes != maxPGSLiveObjects*len(tinyChunk) {
			t.Errorf("liveBytes = %d, want %d", dec.liveBytes, maxPGSLiveObjects*len(tinyChunk))
		}
	})

	t.Run("PGS maxPGSObjectBytes rejects oversized multi-segment RLE", func(t *testing.T) {
		dec := &pgsDecoder{palettes: map[uint8]color.Palette{}, objects: map[uint16]*pgsObject{}}
		chunk := bytes.Repeat([]byte{1}, 1<<20) // 1 MiB chunks
		dl := maxPGSObjectBytes
		first := append(beBytes(uint16(0), byte(0), byte(0x80), byte(dl>>16), byte(dl>>8), byte(dl), uint16(16), uint16(16)), chunk...)
		dec.parseODS(first)
		cont := append(beBytes(uint16(0), byte(0), byte(0x00)), chunk...)
		for range 4 {
			dec.parseODS(cont)
		}
		if _, exists := dec.objects[0]; exists {
			t.Fatalf("oversized multi-segment ODS (> %d bytes) was not dropped", maxPGSObjectBytes)
		}
		if dec.liveBytes != 0 {
			t.Errorf("liveBytes after dropping oversized ODS = %d, want 0", dec.liveBytes)
		}
	})

	t.Run("DVB live region count cap", func(t *testing.T) {
		dec := &dvbDecoder{canvas: BitmapCanvas{Width: 1920, Height: 1080}, cluts: map[uint8]*dvbCLUT{}, regions: map[uint8]*dvbRegion{}}
		for id := range maxDVBLiveRegions + 5 {
			rcs := beBytes(byte(id), byte(0x08), uint16(16), uint16(16), byte(0x08), byte(0), byte(0), byte(0x10))
			dec.parseRCS(rcs)
		}
		if len(dec.regions) != maxDVBLiveRegions {
			t.Fatalf("DVB live regions = %d, want capped at %d", len(dec.regions), maxDVBLiveRegions)
		}
		if _, exists := dec.regions[uint8(maxDVBLiveRegions)]; exists {
			t.Errorf("DVB region %d past maxDVBLiveRegions was accepted", maxDVBLiveRegions)
		}
	})

	t.Run("DVB aggregate byte cap", func(t *testing.T) {
		dec := &dvbDecoder{canvas: BitmapCanvas{Width: 1920, Height: 1080}, cluts: map[uint8]*dvbCLUT{}, regions: map[uint8]*dvbRegion{}}
		for id := range 12 {
			rcs := beBytes(byte(id), byte(0x08), uint16(1920), uint16(1000), byte(0x08), byte(0), byte(0), byte(0x10))
			dec.parseRCS(rcs)
		}
		wantMaxRegs := maxDVBDecoderBytes / (1920 * 1000)
		if len(dec.regions) != wantMaxRegs {
			t.Fatalf("DVB stored %d large regions, want %d under %d-byte cap", len(dec.regions), wantMaxRegs, maxDVBDecoderBytes)
		}
		if dec.liveBytes > maxDVBDecoderBytes {
			t.Fatalf("DVB liveBytes = %d, exceeds cap %d", dec.liveBytes, maxDVBDecoderBytes)
		}
	})
}

// VobSub SPU at PtsMs=299,990 with STA_DSP delay=2 (+23 ms -> decoded StartMs=300,013)
// crosses the window 0/1 boundary: window 0 must not emit it, and window 1 must
// widen packet selection backward so it is decoded and emitted in window 1.
func TestVobSubStartDelayCrossingWindowBoundary(t *testing.T) {
	codecPrivate := []byte("size: 720x480\npalette: 000000, ffeb00\n")
	buildDelayedVobSub := func(startDelayTicks uint16) []byte {
		top, bot := []byte{0, 1}, []byte{0, 1}
		const head = 4
		ctrl := head + len(top) + len(bot)
		x1, y1, x2, y2 := 100, 300, 163, 315
		var spu bytes.Buffer
		spu.Write(beBytes(uint16(0), uint16(ctrl)))
		spu.Write(top)
		spu.Write(bot)
		spu.Write(beBytes(
			startDelayTicks, uint16(ctrl),
			byte(0x01),
			byte(0x03), byte(0x00), byte(0x10),
			byte(0x04), byte(0x00), byte(0xF0),
			byte(0x05), byte(x1>>4), byte((x1&0xF)<<4|x2>>8), byte(x2), byte(y1>>4), byte((y1&0xF)<<4|y2>>8), byte(y2),
			byte(0x06), uint16(head), uint16(head+len(top)),
			byte(0xFF),
		))
		raw := spu.Bytes()
		binary.BigEndian.PutUint16(raw[0:2], uint16(len(raw)))
		return raw
	}

	// delay=2 -> (2*1024+45)/90 = 23 ms -> 299,990 + 23 = 300,013 ms (window 1).
	pkt := library.ImagePacket{PtsMs: 299_990, DurationMs: 2500, Data: buildDelayedVobSub(2)}
	reader := &ImageTrackReader{
		track:         library.ImageTrack{Codec: "vobsub", CodecPrivate: codecPrivate},
		cachedPackets: []library.ImagePacket{{PtsMs: 295_000, DurationMs: 2000, Data: buildDelayedVobSub(0)}, pkt},
		useCached:     true,
		lengthMs:      600_000,
	}

	w0, err := reader.DecodeWindow(context.Background(), 0, BitmapWindowMs)
	if err != nil {
		t.Fatalf("DecodeWindow(0): %v", err)
	}
	if len(w0.Cues) != 1 || w0.Cues[0].StartMs != 295_000 {
		t.Errorf("window 0 cues = %+v, want only the earlier SPU", w0.Cues)
	}
	w1, err := reader.DecodeWindow(context.Background(), BitmapWindowMs, 2*BitmapWindowMs)
	if err != nil {
		t.Fatalf("DecodeWindow(1): %v", err)
	}
	if len(w1.Cues) != 1 || w1.Cues[0].StartMs != 300_013 || w1.Cues[0].EndMs != 302_490 {
		t.Fatalf("window 1 cues = %+v, want 1 cue [300013, 302490)", w1.Cues)
	}

	// Delay exceeding maxVobSubStartDelayMs logs a warning instead of failing silently.
	var logBuf bytes.Buffer
	reader.logger = slog.New(slog.NewTextHandler(&logBuf, nil))
	reader.cachedPackets = []library.ImagePacket{{PtsMs: 1_000, DurationMs: 20_000, Data: buildDelayedVobSub(1000)}} // ~11,378 ms > 10s
	if _, err := reader.DecodeWindow(context.Background(), 0, BitmapWindowMs); err != nil {
		t.Fatalf("DecodeWindow(large delay): %v", err)
	}
	if !strings.Contains(logBuf.String(), "vobsub start delay exceeds window lookback") {
		t.Errorf("expected warning for delay > maxVobSubStartDelayMs, got log: %q", logBuf.String())
	}
}

func TestOpenImageTrackRequiresEnsureImagesOrExistingAsset(t *testing.T) {
	ctx := context.Background()
	assets := store.NewPosix(t.TempDir())
	films := store.NewPosix(t.TempDir())
	src := media.Source{
		ID: "cueless-unit", Key: "film.ts", Size: 100, ETag: "v1",
		Streams: []media.MediaStream{
			{Index: 1, Type: "Subtitle", Codec: "PGSSUB", IsImageSubtitleStream: media.Ptr(true)},
		},
	}

	if reader, err := OpenImageTrack(ctx, films, nil, src, library.ImageCues{}, 1, ImageTrackOptions{}); reader != nil || !errors.Is(err, ErrStoredImagesUnavailable) {
		t.Fatalf("no asset store: reader=%v err=%v, want nil and ErrStoredImagesUnavailable", reader, err)
	}

	// With EnsureImages == nil and no stored ImageKey, OpenImageTrack must NOT run
	// FillImages in-process and must return ErrStoredImagesUnavailable.
	if _, err := OpenImageTrack(ctx, films, assets, src, library.ImageCues{}, 1, ImageTrackOptions{}); !errors.Is(err, ErrStoredImagesUnavailable) {
		t.Fatalf("missing stored asset with nil EnsureImages err = %v, want ErrStoredImagesUnavailable", err)
	}

	// If EnsureImages succeeds without storing stream 1 (e.g., stream was left out),
	// OpenImageTrack returns ErrStoredImagesUnavailable.
	called := 0
	if _, err := OpenImageTrack(ctx, films, assets, src, library.ImageCues{}, 1, ImageTrackOptions{
		EnsureImages: func(context.Context, media.Source) error {
			called++
			return nil
		},
	}); !errors.Is(err, ErrStoredImagesUnavailable) || called != 1 {
		t.Fatalf("EnsureImages leaving stream missing: called=%d err=%v, want 1 and ErrStoredImagesUnavailable", called, err)
	}
}

func TestReadBitmapManifestRejectsCorruptJSON(t *testing.T) {
	ctx := context.Background()
	assets := store.NewPosix(t.TempDir())

	if _, ok, err := ReadBitmapManifest(ctx, assets, "subtitles/missing/h/1.bitmap.json"); err != nil || ok {
		t.Fatalf("missing manifest = (%v, %v), want (false, nil)", ok, err)
	}
	const key = "subtitles/bad/h/1.bitmap.json"
	if err := assets.Put(ctx, key, strings.NewReader(`{"canvas": {"width": 1920, "height":`)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadBitmapManifest(ctx, assets, key); err == nil || ok {
		t.Fatalf("corrupt manifest = (%v, %v), want (false, non-nil error)", ok, err)
	}
}

func TestCachedPacketsBoundedLookbackMatchesRanged(t *testing.T) {
	makePCS := func(state byte) []byte {
		return []byte{0x16, 0, 11, 7, 128, 4, 56, 0x10, 0, 0, state, 0, 0, 1}
	}
	track := library.ImageTrack{Codec: "pgs"}

	// 100 epoch-start packets: window starting at packet 80 needs 0 context packets (not O(n) prefix).
	epochs := make([]library.ImagePacket, 100)
	for i := range epochs {
		epochs[i] = library.ImagePacket{PtsMs: int64(i) * 1000, Data: makePCS(0x80)}
	}
	win, err := sliceCachedPackets(track, epochs, 80_000, 90_000)
	if err != nil {
		t.Fatalf("sliceCachedPackets(epochs): %v", err)
	}
	if len(win.Context) != 0 || len(win.Packets) != 10 {
		t.Fatalf("epoch-start window got ctx=%d pkts=%d, want 0 and 10", len(win.Context), len(win.Packets))
	}

	// Continuation chain exceeding library.MaxImageLookbackPackets returns ErrLookbackLimit.
	cont := make([]library.ImagePacket, library.MaxImageLookbackPackets+2)
	cont[0] = library.ImagePacket{PtsMs: 0, Data: makePCS(0x80)}
	for i := 1; i < len(cont); i++ {
		cont[i] = library.ImagePacket{PtsMs: int64(i) * 1000, Data: makePCS(0x00)}
	}
	at := int64(library.MaxImageLookbackPackets+1) * 1000
	if _, err := sliceCachedPackets(track, cont, at, at+5000); !errors.Is(err, library.ErrLookbackLimit) {
		t.Fatalf("cached lookback past limit err = %v, want ErrLookbackLimit", err)
	}
}

// Virtual 50 GB 4K UHD Matroska store: stores real EBML headers, Tracks, 1,240
// realistic PGS subtitle blocks (31 windows * 40 cues/window, with 600 KiB
// relative offsets inside ~40 MiB clusters across 2.5 hours), and Cues at exact
// 64-bit offsets without allocating 50 GB of disk or RAM.
type virtualSparseMKVStore struct {
	store.Store
	totalSize  int64
	etag       string
	segments   []virtualSegment // sorted, non-overlapping real byte slices
	rangeCalls atomic.Int64
	openCalls  atomic.Int64
	bytesRead  atomic.Int64
}

type virtualSegment struct {
	from int64
	data []byte
}

func (v *virtualSparseMKVStore) readSlice(from, length int64) ([]byte, error) {
	if from < 0 || length < 0 || from > v.totalSize || length > v.totalSize-from {
		return nil, store.ErrInterrupted
	}
	out := make([]byte, length)
	end := from + length
	idx, _ := slices.BinarySearchFunc(v.segments, from, func(seg virtualSegment, target int64) int {
		if seg.from+int64(len(seg.data)) <= target {
			return -1
		}
		if seg.from > target {
			return 1
		}
		return 0
	})
	for i := idx; i < len(v.segments) && v.segments[i].from < end; i++ {
		seg := v.segments[i]
		lo := max(from, seg.from)
		hi := min(end, seg.from+int64(len(seg.data)))
		if hi > lo {
			copy(out[lo-from:hi-from], seg.data[lo-seg.from:hi-seg.from])
		}
	}
	return out, nil
}

func (v *virtualSparseMKVStore) ReadRange(_ context.Context, _ string, from, length int64, version string) ([]byte, error) {
	if version != "" && version != v.etag {
		return nil, store.ErrChanged
	}
	v.rangeCalls.Add(1)
	v.bytesRead.Add(length)
	return v.readSlice(from, length)
}

func (v *virtualSparseMKVStore) Open(_ context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	if version != "" && version != v.etag {
		return nil, store.Object{}, store.ErrChanged
	}
	v.openCalls.Add(1)
	return &virtualReader{v: v, pos: from}, store.Object{Key: key, Size: v.totalSize, ETag: v.etag}, nil
}

type virtualReader struct {
	v   *virtualSparseMKVStore
	pos int64
}

func (vr *virtualReader) Read(p []byte) (int, error) {
	if vr.pos >= vr.v.totalSize {
		return 0, io.EOF
	}
	n := min(int64(len(p)), vr.v.totalSize-vr.pos)
	chunk, err := vr.v.readSlice(vr.pos, n)
	if err != nil {
		return 0, err
	}
	copy(p, chunk)
	vr.pos += n
	vr.v.bytesRead.Add(n)
	return int(n), nil
}

func (vr *virtualReader) Close() error { return nil }

// Measures and asserts the first-window extraction cost on a 50 GB 4K-sized
// multi-window Matroska film (1,240 PGS cues across 31 five-minute windows):
// reading window 0 reads only window 0's blocks (< 0.01% of the 50 GB file)
// and produces a valid #625-compatible progressive manifest and window-0 .pack.
func TestFirstWindowCostOn4KSizedMKVWithoutWholeFileRead(t *testing.T) {
	ebmlEl := func(id uint32, body ...[]byte) []byte {
		idBytes := []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
		for len(idBytes) > 1 && idBytes[0] == 0 {
			idBytes = idBytes[1:]
		}
		content := bytes.Join(body, nil)
		size := 0x10000000 | len(content)
		return append(append(idBytes, byte(size>>24), byte(size>>16), byte(size>>8), byte(size)), content...)
	}
	u8 := func(v int64) []byte {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(v))
		return b[:]
	}
	simpleBlock := func(track byte, payload []byte) []byte {
		blk := make([]byte, 4+len(payload))
		blk[0] = 0x80 | track
		copy(blk[4:], payload)
		return ebmlEl(0xA3, blk)
	}

	// Build a realistic 300x48 PGS subtitle display set (~1.2 KiB compressed).
	pds := pgsSeg(pgsSegPDS, []byte{0, 0, 1, 235, 128, 128, 255})
	row := []byte{0, 0xC0 | byte(300>>8), byte(300 & 0xFF), 1, 0, 0}
	rle := bytes.Repeat(row, 48)
	dl := len(rle) + 4
	ods := pgsSeg(pgsSegODS, append(beBytes(uint16(0), byte(0), byte(0xC0), byte(dl>>16), byte(dl>>8), byte(dl), uint16(300), uint16(48)), rle...))
	showDS := buildPGSPacket(
		pgsSeg(pgsSegPCS, beBytes(uint16(1920), uint16(1080), byte(0x10), uint16(0), byte(0x80), byte(0), byte(0), byte(1), uint16(0), byte(0), byte(0), uint16(810), uint16(920))),
		pds, ods, pgsSeg(pgsSegEND, nil),
	)
	clearDS := buildPGSPacket(
		pgsSeg(pgsSegPCS, beBytes(uint16(1920), uint16(1080), byte(0x10), uint16(0), byte(0x80), byte(0), byte(0), byte(0))),
		pgsSeg(pgsSegEND, nil),
	)
	var compShow, compClear bytes.Buffer
	zw := zlib.NewWriter(&compShow)
	_, _ = zw.Write(showDS)
	_ = zw.Close()
	zw = zlib.NewWriter(&compClear)
	_, _ = zw.Write(clearDS)
	_ = zw.Close()
	showBlock := simpleBlock(2, compShow.Bytes())
	clearBlock := simpleBlock(2, compClear.Bytes())

	// Layout: 31 windows * 40 cues/window = 1,240 cues = 2,480 display sets,
	// spaced across a 50 GiB virtual 4K film (~21 MiB per display-set cluster).
	const (
		totalWindows   = 31
		cuesPerWindow  = 40
		clusterStride  = 21 << 20 // 21 MiB between clusters -> ~52 GiB total
		relBlockOffset = 600 << 10
		filmLengthMs   = totalWindows * BitmapWindowMs
	)

	encodings := ebmlEl(0x6D80, ebmlEl(0x6240, ebmlEl(0x5034, ebmlEl(0x4254, []byte{0}))))
	tracks := ebmlEl(0x1654AE6B,
		ebmlEl(0xAE, ebmlEl(0xD7, []byte{1}), ebmlEl(0x83, []byte{1})),
		ebmlEl(0xAE, ebmlEl(0xD7, []byte{2}), ebmlEl(0x83, []byte{17}), ebmlEl(0x86, []byte("S_HDMV/PGS")), encodings),
	)

	ebmlHead := ebmlEl(0x1A45DFA3, ebmlEl(0x4282, []byte("matroska")))
	// Segment with unknown size (0x01FFFFFFFFFFFFFF = 8-byte VINT) so 50 GiB is valid EBML.
	segHeader := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	base := int64(len(ebmlHead) + len(segHeader))

	seekHead := func(tracksAt, cuesAt int64) []byte {
		seek := func(id uint32, at int64) []byte {
			return ebmlEl(0x4DBB, ebmlEl(0x53AB, beBytes(id)), ebmlEl(0x53AC, u8(at)))
		}
		return ebmlEl(0x114D9B74, seek(0x1654AE6B, tracksAt), seek(0x1C53BB6B, cuesAt))
	}
	shLen := int64(len(seekHead(0, 0)))
	tracksAt := shLen
	firstClusterRel := (tracksAt + int64(len(tracks)) + 4095) &^ 4095

	const totalDS = totalWindows * cuesPerWindow * 2
	cuesRel := firstClusterRel + int64(totalDS)*clusterStride
	headBytes := bytes.Join([][]byte{ebmlHead, segHeader, seekHead(tracksAt, cuesRel), tracks}, nil)

	segs := make([]virtualSegment, 0, totalDS*2+2)
	segs = append(segs, virtualSegment{from: 0, data: headBytes})

	// Cluster header (12 bytes: 4-byte ID + 8-byte unknown size).
	clusterHdr := []byte{0x1F, 0x43, 0xB6, 0x75, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	var cueEntries [][]byte
	dsIdx := 0
	for w := range totalWindows {
		for c := range cuesPerWindow {
			startMs := int64(w)*BitmapWindowMs + int64(c)*7_000 + 1_000
			endMs := startMs + 3_500
			for step, pts := range []int64{startMs, endMs} {
				clRel := firstClusterRel + int64(dsIdx)*clusterStride
				clAbs := base + clRel
				blk := showBlock
				if step == 1 {
					blk = clearBlock
				}
				segs = append(segs,
					virtualSegment{from: clAbs, data: clusterHdr},
					virtualSegment{from: clAbs + int64(len(clusterHdr)) + relBlockOffset, data: blk},
				)
				cueEntries = append(cueEntries, ebmlEl(0xBB,
					ebmlEl(0xB3, u8(pts)),
					ebmlEl(0xB7, ebmlEl(0xF7, []byte{2}), ebmlEl(0xF1, u8(clRel)), ebmlEl(0xF0, u8(relBlockOffset))),
				))
				dsIdx++
			}
		}
	}
	cuesEl := ebmlEl(0x1C53BB6B, cueEntries...)
	cuesAbs := base + cuesRel
	segs = append(segs, virtualSegment{from: cuesAbs, data: cuesEl})

	totalSize := cuesAbs + int64(len(cuesEl))
	st := &virtualSparseMKVStore{totalSize: totalSize, etag: "uhd-4k-v1", segments: segs}
	src := media.Source{
		ID:   "uhd-4k-source",
		Key:  "4k-film.mkv",
		Size: totalSize,
		ETag: "uhd-4k-v1",
		Streams: []media.MediaStream{
			{Index: 0, Type: "Video", Width: 3840, Height: 2160},
			{Index: 1, Type: "Subtitle", Codec: "PGSSUB", IsImageSubtitleStream: media.Ptr(true)},
		},
	}

	// Read Cues index once (head + Cues, as the scanner does).
	cuesIndex, err := library.ReadImageCuesVersion(context.Background(), st, src.Key, src.Size, src.ETag)
	if err != nil {
		t.Fatalf("ReadImageCuesVersion: %v", err)
	}
	indexBytes := st.bytesRead.Load()
	st.bytesRead.Store(0)
	st.rangeCalls.Store(0)
	st.openCalls.Store(0)

	var memBefore, memAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&memBefore)
	t0 := time.Now()

	reader, err := OpenImageTrack(context.Background(), st, nil, src, cuesIndex, 1, ImageTrackOptions{LengthMs: filmLengthMs})
	if err != nil {
		t.Fatalf("OpenImageTrack: %v", err)
	}
	win0, err := reader.DecodeWindow(context.Background(), 0, BitmapWindowMs)
	if err != nil {
		t.Fatalf("DecodeWindow(0): %v", err)
	}
	pack0, manifestCues0, err := BuildBitmapWindow(win0.Cues, 0)
	if err != nil {
		t.Fatalf("BuildBitmapWindow(0): %v", err)
	}
	manifest := BuildBitmapManifest(win0.Canvas, filmLengthMs, win0.Forced, []int{0}, false, manifestCues0)
	wall := time.Since(t0)
	runtime.ReadMemStats(&memAfter)

	winBytes := st.bytesRead.Load()
	winRangeCalls := st.rangeCalls.Load()
	pct := float64(winBytes) * 100.0 / float64(totalSize)

	t.Logf("4K synthetic MKV (%.2f GiB, %d cues across %d windows): index=%d B; window-0 bytes=%d B (%.5f%% of file), ReadRange calls=%d, wall=%s, pack0=%d B, totalAllocDelta=%d KiB",
		float64(totalSize)/(1<<30), totalWindows*cuesPerWindow, totalWindows, indexBytes, winBytes, pct, winRangeCalls, wall, len(pack0), (memAfter.TotalAlloc-memBefore.TotalAlloc)>>10)

	if len(win0.Cues) != cuesPerWindow {
		t.Fatalf("window 0 decoded %d cues, want %d", len(win0.Cues), cuesPerWindow)
	}
	if st.openCalls.Load() != 0 {
		t.Errorf("window 0 performed %d full Open calls, want 0", st.openCalls.Load())
	}
	// Window 0 (80 display sets out of 2,480) must read well under 2 MiB (< 0.005% of the 52 GiB file).
	if winBytes > 2<<20 {
		t.Errorf("window 0 read %d bytes (%.4f%% of file), want <= 2 MiB", winBytes, pct)
	}
	// Each of 80 blocks has 1 cluster header + 1 initial window = at most 160 range calls.
	if winRangeCalls == 0 || winRangeCalls > 160 {
		t.Errorf("window 0 made %d ReadRange calls, want in (0, 160]", winRangeCalls)
	}
	if manifest.Complete || !slices.Equal(manifest.ReadyWindows, []int{0}) || manifest.WindowCount != totalWindows {
		t.Errorf("progressive manifest header = complete:%v ready:%v count:%d", manifest.Complete, manifest.ReadyWindows, manifest.WindowCount)
	}
	assertPacksDecodeCleanly(t, manifest, map[int][]byte{0: pack0})
}

// palettedToPGM demonstrates how OCR consumes DecodedCue.Objects[i].Image
// directly into a Go-written P5 PGM grayscale slab without re-decoding media.
func palettedToPGM(img *image.Paletted) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "P5\n%d %d\n255\n", w, h)
	for y := range h {
		for x := range w {
			c := color.NRGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			if c.A == 0 {
				buf.WriteByte(255) // white background for dark-text OCR slab
			} else {
				luma := uint8((299*int(c.R) + 587*int(c.G) + 114*int(c.B)) / 1000)
				buf.WriteByte(255 - luma)
			}
		}
	}
	return buf.Bytes()
}

// assertPacksDecodeCleanly verifies every encoded object slice decodes as an
// 8-bit indexed PNG matching its manifest bounds. Full v1 contract schema
// conformance is verified directly in internal/contract.
func assertPacksDecodeCleanly(t *testing.T, m BitmapManifest, packs map[int][]byte) {
	t.Helper()
	laidOut := make(map[int]int)
	for i, cue := range m.Cues {
		pack, ok := packs[cue.Window]
		if !ok {
			t.Fatalf("missing pack for window %d", cue.Window)
		}
		for j, obj := range cue.Objects {
			if obj.Off != laidOut[cue.Window] {
				t.Errorf("cue %d obj %d off=%d, want contiguous %d", i, j, obj.Off, laidOut[cue.Window])
			}
			laidOut[cue.Window] += obj.Len
			pngBytes := pack[obj.Off : obj.Off+obj.Len]
			if len(pngBytes) < 26 {
				t.Fatalf("cue %d object %d has truncated PNG header (%d bytes)", i, j, len(pngBytes))
			}
			if pngBytes[24] != 8 || pngBytes[25] != 3 {
				t.Errorf("cue %d object %d PNG header bitDepth=%d colorType=%d, want 8 and 3", i, j, pngBytes[24], pngBytes[25])
			}
			cfg, err := png.DecodeConfig(bytes.NewReader(pngBytes))
			if err != nil {
				t.Fatalf("cue %d obj %d DecodeConfig: %v", i, j, err)
			}
			if _, indexed := cfg.ColorModel.(color.Palette); !indexed || cfg.Width != obj.Width || cfg.Height != obj.Height {
				t.Errorf("cue %d obj %d decoded config %dx%d indexed=%v, want %dx%d indexed", i, j, cfg.Width, cfg.Height, indexed, obj.Width, obj.Height)
			}
			if _, err := png.Decode(bytes.NewReader(pngBytes)); err != nil {
				t.Fatalf("cue %d obj %d png.Decode: %v", i, j, err)
			}
		}
	}
	for win, pack := range packs {
		if laidOut[win] != len(pack) {
			t.Errorf("window %d pack length %d != laid out %d", win, len(pack), laidOut[win])
		}
	}
}

// A window far below a negative file start stays bounded instead of turning
// into a read of the whole track.
func TestDecodeWindowCannotTurnANegativeFileStartIntoWholeTrack(t *testing.T) {
	reader := &ImageTrackReader{
		track:         library.ImageTrack{Codec: "pgs"},
		useCached:     true,
		cachedPackets: []library.ImagePacket{{PtsMs: 100_000, Data: solidPGS(1, 1, 1)}},
		fileStartMs:   -350_000,
		lengthMs:      600_000,
	}
	first, err := reader.DecodeWindow(t.Context(), 0, BitmapWindowMs)
	if err != nil {
		t.Fatalf("window 0: %v", err)
	}
	if len(first.Cues) != 0 {
		t.Fatalf("window 0 decoded %d cues from a later window: %+v", len(first.Cues), first.Cues)
	}
	second, err := reader.DecodeWindow(t.Context(), BitmapWindowMs, 2*BitmapWindowMs)
	if err != nil {
		t.Fatalf("window 1: %v", err)
	}
	if len(second.Cues) != 1 || second.Cues[0].StartMs != 450_000 {
		t.Fatalf("window 1 cues = %+v, want one at 450000 ms", second.Cues)
	}
}

func TestCanvasKnownOnlyFromMetadataOrPacketHeader(t *testing.T) {
	for codec, want := range map[string]BitmapCanvas{
		"pgs":    {Width: 1920, Height: 1080},
		"dvb":    {Width: 720, Height: 576},
		"vobsub": {Width: 720, Height: 480},
	} {
		reader := &ImageTrackReader{track: library.ImageTrack{Codec: codec}, useCached: true}
		win, err := reader.DecodeWindow(t.Context(), 0, BitmapWindowMs)
		if err != nil {
			t.Fatalf("%s empty window: %v", codec, err)
		}
		if win.Canvas != want || win.CanvasKnown {
			t.Errorf("%s empty window canvas = %+v (known %v), want default %+v not known", codec, win.Canvas, win.CanvasKnown, want)
		}
	}

	reader := &ImageTrackReader{track: library.ImageTrack{Codec: "pgs"}, useCached: true}
	reader.cachedPackets = []library.ImagePacket{{PtsMs: 1000, Data: solidPGS(1280, 720, 1)}}
	win, err := reader.DecodeWindow(t.Context(), 0, BitmapWindowMs)
	if err != nil {
		t.Fatal(err)
	}
	if win.Canvas != (BitmapCanvas{Width: 1280, Height: 720}) || !win.CanvasKnown {
		t.Errorf("PGS packet canvas = %+v (known %v), want 1280x720 known", win.Canvas, win.CanvasKnown)
	}

	_, dvbCanvas, dvbKnown, err := decodeDVBPackets(nil, []library.ImagePacket{{
		PtsMs: 1000,
		Data:  pageSegment(dvbSegDDS, beBytes(byte(0), uint16(1919), uint16(1079))),
	}}, nil, -1, 5000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes})
	if err != nil || dvbCanvas != (BitmapCanvas{Width: 1920, Height: 1080}) || !dvbKnown {
		t.Errorf("DVB DDS canvas = %+v (known %v, err %v), want 1920x1080 known", dvbCanvas, dvbKnown, err)
	}

	_, vobCanvas, vobKnown, err := decodeVobSubPackets(nil, []byte("size: 720x480\npalette: 000000, ffeb00\n"), -1, 5000, BitmapCanvas{}, decodeBudget{remaining: MaxWindowDecodedBytes})
	if err != nil || vobCanvas != (BitmapCanvas{Width: 720, Height: 480}) || !vobKnown {
		t.Errorf("VobSub idx canvas = %+v (known %v, err %v), want 720x480 known", vobCanvas, vobKnown, err)
	}
}

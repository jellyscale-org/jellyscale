package subtitles

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"jellyscale/internal/library"
)

func pgsFirst(id uint16, flag byte, declared, w, h int, chunk []byte) []byte {
	return append(beBytes(id, byte(0), flag, byte(declared>>16), byte(declared>>8), byte(declared), uint16(w), uint16(h)), chunk...)
}

func solidPGS(w, h, refs int) []byte {
	pcs := beBytes(uint16(w), uint16(h), byte(0x10), uint16(0), byte(0x80), byte(0), byte(0), byte(refs))
	pcs = append(pcs, make([]byte, 8*refs)...)
	rle := bytes.Repeat([]byte{0, 0xc0 | byte(w>>8), byte(w), 1, 0, 0}, h)
	return buildPGSPacket(pgsSeg(pgsSegPCS, pcs),
		pgsSeg(pgsSegPDS, []byte{0, 0, 1, 235, 128, 128, 255}),
		pgsSeg(pgsSegODS, pgsFirst(0, 0xc0, len(rle)+4, w, h, rle)), pgsSeg(pgsSegEND, nil))
}

func regionPayload(id byte, w, h int) []byte {
	return beBytes(id, byte(8), uint16(w), uint16(h), byte(8), byte(0), byte(0), byte(0x10))
}

func pageSegment(kind byte, p []byte) []byte {
	return append(beBytes(byte(0x0f), kind, uint16(1), uint16(len(p))), p...)
}

func solidSPU(w, h int) []byte {
	// Each field contains one fill-to-end command per line.
	ctrl := 4 + 2*h
	spu := beBytes(uint16(0), uint16(ctrl))
	spu = append(spu, bytes.Repeat([]byte{0, 1}, h)...)
	x, y := w-1, h-1
	spu = append(spu, beBytes(uint16(0), uint16(ctrl), byte(1),
		byte(5), byte(0), byte(x>>8), byte(x), byte(0), byte(y>>8), byte(y),
		byte(6), uint16(4), uint16(4+2*((h+1)/2)), byte(0xff))...)
	binary.BigEndian.PutUint16(spu, uint16(len(spu)))
	return spu
}

func TestDecodedPixelBudget(t *testing.T) {
	// Keep the reference counts of full-frame streams but shrink the frames
	// and allowance together so the boundary costs only a few hundred KiB.
	const w, h = 64, 32
	packets := func(n int, data []byte) []library.ImagePacket {
		out := make([]library.ImagePacket, n)
		for i := range out {
			out[i] = library.ImagePacket{PtsMs: int64(i) * 1000, DurationMs: 1000, Data: data}
		}
		return out
	}
	updates := packets(101, buildPGSPacket(
		pgsSeg(pgsSegPCS, []byte{0, w, 0, h, 0x10, 0, 0, 0, 0x80, 0, 0}),
		pgsSeg(pgsSegPDS, []byte{0, 0, 1, 235, 128, 128, 230}), pgsSeg(pgsSegEND, nil)))
	updates[0].Data = solidPGS(w, h, 1)
	page := append(pageSegment(dvbSegPCS, append([]byte{4, 8}, make([]byte, 256*6)...)), pageSegment(dvbSegRCS, regionPayload(0, w, h))...)
	for _, tc := range []struct {
		name, codec string
		packets     []library.ImagePacket
		objects     int
	}{
		{"repeated references", "pgs", packets(1, solidPGS(w, h, 255)), 255},
		{"palette updates", "pgs", updates, 1},
		{"repeated regions", "dvb", packets(1, page), 256},
		{"many SPUs", "vobsub", packets(200, solidSPU(w, h)), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := ImageTrackReader{track: library.ImageTrack{Codec: tc.codec}, useCached: true, cachedPackets: tc.packets}
			size := len(tc.packets) * tc.objects * w * h
			win, err := reader.decode(t.Context(), 0, BitmapWindowMs, size)
			if err != nil || len(win.Cues) != len(tc.packets) {
				t.Fatalf("exact budget: %d cues, err=%v, want %d cues", len(win.Cues), err, len(tc.packets))
			}
			for i, cue := range win.Cues {
				if len(cue.Objects) != tc.objects {
					t.Fatalf("cue %d: got %d objects, want %d", i, len(cue.Objects), tc.objects)
				}
				for _, obj := range cue.Objects {
					if len(obj.Image.Pix) != w*h {
						t.Fatalf("unexpected crop %v", obj.Image.Bounds())
					}
				}
			}
			win, err = reader.decode(t.Context(), 0, BitmapWindowMs, size-1)
			if !errors.Is(err, ErrDecodedBudgetExceeded) || win.Cues != nil {
				t.Fatalf("one byte over: %d cues, err=%v, want nil cues and ErrDecodedBudgetExceeded", len(win.Cues), err)
			}
		})
	}
}

func TestDecodedWindowAndTrackBudgets(t *testing.T) {
	const side = 1024
	reader := ImageTrackReader{track: library.ImageTrack{Codec: "pgs"}, useCached: true}
	for _, tc := range []struct {
		limit  int
		decode func() (DecodedWindow, error)
	}{
		{MaxWindowDecodedBytes, func() (DecodedWindow, error) { return reader.DecodeWindow(t.Context(), 0, BitmapWindowMs) }},
		{MaxTrackDecodedBytes, func() (DecodedWindow, error) { return reader.DecodeAll(t.Context()) }},
	} {
		refs := tc.limit / (side * side)
		reader.cachedPackets = []library.ImagePacket{{Data: solidPGS(side, side, refs)}}
		win, err := tc.decode()
		if err != nil || len(win.Cues) != 1 || len(win.Cues[0].Objects) != refs {
			t.Fatalf("exact limit %d: %d cues, err=%v", tc.limit, len(win.Cues), err)
		}
		reader.cachedPackets = append(reader.cachedPackets, library.ImagePacket{PtsMs: 1000, Data: solidPGS(1, 1, 1)})
		win, err = tc.decode()
		if !errors.Is(err, ErrDecodedBudgetExceeded) || win.Cues != nil {
			t.Fatalf("limit %d: %d cues, err=%v", tc.limit, len(win.Cues), err)
		}
	}
}

func TestLiveLimitWarningOncePerDecode(t *testing.T) {
	var pgs, dvb []byte
	for i := range maxPGSLiveObjects + 2 {
		pgs = append(pgs, pgsSeg(pgsSegODS, pgsFirst(uint16(i), 0xc0, 5, 1, 1, []byte{1}))...)
	}
	for i := range maxDVBLiveRegions + 2 {
		dvb = append(dvb, pageSegment(dvbSegRCS, regionPayload(byte(i), 1, 1))...)
	}
	for codec, data := range map[string][]byte{"pgs": pgs, "dvb": dvb} {
		var logs bytes.Buffer
		reader := ImageTrackReader{track: library.ImageTrack{Codec: codec}, useCached: true,
			cachedPackets: []library.ImagePacket{{Data: data}}, logger: slog.New(slog.NewTextHandler(&logs, nil))}
		if _, err := reader.DecodeAll(t.Context()); err != nil {
			t.Fatal(err)
		}
		if strings.Count(logs.String(), "level=WARN") != 1 || !strings.Contains(logs.String(), "codec="+codec+" dropped=2") {
			t.Errorf("%s: want one warning with both drops, got %q", codec, logs.String())
		}
	}
}

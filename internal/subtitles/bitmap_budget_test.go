package subtitles

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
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

func richPalettePGS() []byte {
	// 255 occupied indices, with the first repeated to fill a 16x16 bitmap.
	pds := []byte{0, 0}
	for i := 1; i <= 255; i++ {
		pds = append(pds, byte(i), byte(i), 128, 128, 255)
	}
	var rle []byte
	for y := range 16 {
		for x := range 16 {
			rle = append(rle, byte(1+(y*16+x)%255))
		}
		rle = append(rle, 0, 0)
	}
	pcs := append([]byte{0, 16, 0, 16, 0x10, 0, 0, 0x80, 0, 0, 1}, make([]byte, 8)...)
	return buildPGSPacket(pgsSeg(pgsSegPCS, pcs), pgsSeg(pgsSegPDS, pds),
		pgsSeg(pgsSegODS, pgsFirst(0, 0xc0, len(rle)+4, 16, 16, rle)), pgsSeg(pgsSegEND, nil))
}

func TestDecodedObjectBudget(t *testing.T) {
	// Keep the reference counts of full-frame streams but shrink the frames
	// and allowance together to exercise both sides of the limit cheaply.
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
	tiny := packets(8, buildPGSPacket(
		pgsSeg(pgsSegPCS, []byte{0, 1, 0, 1, 0x10, 0, 0, 0, 0x80, 0, 0}),
		pgsSeg(pgsSegPDS, []byte{0, 0, 1, 235, 128, 128, 230}), pgsSeg(pgsSegEND, nil)))
	tiny[0].Data = solidPGS(1, 1, 255)
	tinyPage := bytes.Join([][]byte{pageSegment(dvbSegPCS, append([]byte{4, 8}, make([]byte, 10000*6)...)),
		pageSegment(dvbSegRCS, regionPayload(0, 1, 1)), pageSegment(dvbSegEDS, nil)}, nil)
	noEnd := solidPGS(1, 1, 1)
	for _, tc := range []struct {
		name, codec              string
		packets                  []library.ImagePacket
		objects, pixels, entries int
	}{
		{"repeated references", "pgs", packets(1, solidPGS(w, h, 255)), 255, w * h, 17},
		{"palette updates", "pgs", updates, 1, w * h, 17},
		{"repeated regions", "dvb", packets(1, page), 256, w * h, 17},
		{"many SPUs", "vobsub", packets(200, solidSPU(w, h)), 1, w * h, 17},
		{"tiny PGS updates", "pgs", tiny, 255, 1, 17},
		{"tiny DVB regions with EDS", "dvb", packets(1, tinyPage), 10000, 1, 17},
		{"tiny SPUs", "vobsub", packets(200, solidSPU(1, 1)), 1, 1, 17},
		{"rich palette", "pgs", packets(1, richPalettePGS()), 1, 256, 255},
		{"PGS without END", "pgs", packets(1, noEnd[:len(noEnd)-3]), 1, 1, 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := ImageTrackReader{track: library.ImageTrack{Codec: tc.codec}, useCached: true, cachedPackets: tc.packets}
			size := len(tc.packets) * tc.objects * (tc.pixels + 24*tc.entries + 128)
			win, err := reader.decode(t.Context(), 0, BitmapWindowMs, size, 0)
			if err != nil || len(win.Cues) != len(tc.packets) {
				t.Fatalf("exact budget: %d cues, err=%v, want %d cues", len(win.Cues), err, len(tc.packets))
			}
			for i, cue := range win.Cues {
				if len(cue.Objects) != tc.objects {
					t.Fatalf("cue %d: got %d objects, want %d", i, len(cue.Objects), tc.objects)
				}
				for _, obj := range cue.Objects {
					if len(obj.Image.Pix) != tc.pixels || len(obj.Image.Palette) != tc.entries {
						t.Fatalf("unexpected crop %v with %d entries", obj.Image.Bounds(), len(obj.Image.Palette))
					}
				}
			}
			win, err = reader.decode(t.Context(), 0, BitmapWindowMs, size-1, 0)
			if !errors.Is(err, ErrDecodedBudgetExceeded) || win.Cues != nil {
				t.Fatalf("one byte over: %d cues, err=%v, want nil cues and ErrDecodedBudgetExceeded", len(win.Cues), err)
			}
		})
	}
}

func TestDecodeWindowFitsWorkerSlot(t *testing.T) {
	// Each padded one-colour product costs 1 MiB, so the slot arithmetic is exact bytes.
	const w, h = 1064, 985
	data := solidPGS(w, h, 2)
	retained := int64(len(data))
	reserve := int64(max(maxPGSDecoderBytes, maxDVBDecoderBytes))
	reader := ImageTrackReader{track: library.ImageTrack{Codec: "pgs"}, useCached: true, cachedPackets: []library.ImagePacket{{Data: data}}}

	// The slot must hold the retained packets, the decoder reserve and both pictures.
	reader.slotBytes = retained + reserve + 2<<20
	win, err := reader.DecodeWindow(t.Context(), 0, BitmapWindowMs)
	if err != nil || len(win.Cues) != 1 || len(win.Cues[0].Objects) != 2 {
		t.Fatalf("exact slot: %d cues, err=%v, want 1 cue of 2 objects", len(win.Cues), err)
	}
	reader.slotBytes--
	win, err = reader.DecodeWindow(t.Context(), 0, BitmapWindowMs)
	if !errors.Is(err, ErrDecodedBudgetExceeded) || win.Cues != nil {
		t.Fatalf("one byte over the slot: %d cues, err=%v, want no cues and ErrDecodedBudgetExceeded", len(win.Cues), err)
	}
	// The whole-track decode keeps its own budget and is not held to a window slot.
	win, err = reader.DecodeAll(t.Context())
	if err != nil || len(win.Cues) != 1 || len(win.Cues[0].Objects) != 2 {
		t.Fatalf("whole track under a small slot: %d cues, err=%v, want 1 cue of 2 objects", len(win.Cues), err)
	}
	// A slot with nothing left after packets and reserve refuses before decoding.
	reader.slotBytes = retained + reserve
	if win, err = reader.DecodeWindow(t.Context(), 0, BitmapWindowMs); !errors.Is(err, ErrDecodedBudgetExceeded) || win.Cues != nil {
		t.Fatalf("slot without room for pictures: %d cues, err=%v, want ErrDecodedBudgetExceeded", len(win.Cues), err)
	}
}

func TestDecodeWindowSlotCountsRangedPackets(t *testing.T) {
	// Ranged reads keep only this window's packets, including its lookback context.
	const w, h = 1064, 985
	contextPkt := library.ImagePacket{PtsMs: 0, Data: solidPGS(w, h, 1)}
	windowPkt := library.ImagePacket{PtsMs: 1000, Data: solidPGS(w, h, 2)}
	retained := int64(len(contextPkt.Data) + len(windowPkt.Data))
	reserve := int64(max(maxPGSDecoderBytes, maxDVBDecoderBytes))
	reader := ImageTrackReader{track: library.ImageTrack{Codec: "pgs"}, slotBytes: retained + reserve + 2<<20}
	pktWin := library.ImagePacketWindow{Context: []library.ImagePacket{contextPkt}, Packets: []library.ImagePacket{windowPkt}}
	// The decode path calls ReadImageWindow for a ranged reader; the helper is the
	// exact quantity the slot subtracts, so check it on that window directly.
	if got := retainedPacketBytes(&reader, pktWin); got != retained {
		t.Fatalf("retained ranged packets: %d bytes, want %d", got, retained)
	}
}

func TestDecodedWindowAndTrackBudgets(t *testing.T) {
	// Each padded one-colour object costs exactly 1 MiB (1064*985 + 536).
	const w, h = 1064, 985
	reader := ImageTrackReader{track: library.ImageTrack{Codec: "pgs"}, useCached: true}
	for _, tc := range []struct {
		limit  int
		decode func() (DecodedWindow, error)
	}{
		{MaxWindowDecodedBytes, func() (DecodedWindow, error) { return reader.DecodeWindow(t.Context(), 0, BitmapWindowMs) }},
		{MaxTrackDecodedBytes, func() (DecodedWindow, error) { return reader.DecodeAll(t.Context()) }},
	} {
		refs := tc.limit / (1 << 20)
		reader.cachedPackets = []library.ImagePacket{{Data: solidPGS(w, h, refs)}}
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

func TestDecodeImageTrackWholeTrackBudget(t *testing.T) {
	// One MiB more than a window can hold, but within the whole-track allowance.
	const refs = MaxWindowDecodedBytes/(1<<20) + 1
	payload := solidPGS(1064, 985, refs)
	// Unknown-size Cluster with one SimpleBlock, track 1, timestamp 0.
	data := beBytes(uint32(0x1f43b675), byte(0xff), byte(0xa3), uint16(0x4000|(len(payload)+4)), uint32(0x81000000))
	data = append(data, payload...)
	film := &virtualSparseMKVStore{totalSize: int64(len(data)), segments: []virtualSegment{{data: data}}}
	src := media.Source{Key: "film.mkv", Size: film.totalSize}
	cues := library.ImageCues{0: {Codec: "pgs", HasRelativePos: true, TrackNumber: 1, Points: [][4]int64{{}}}}
	win, err := DecodeImageTrack(t.Context(), film, nil, src, cues, 0, 0, 0, ImageTrackOptions{})
	if err != nil || len(win.Cues) != 1 || len(win.Cues[0].Objects) != refs {
		t.Fatalf("whole track: %d cues, err=%v", len(win.Cues), err)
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
	spu := solidSPU(2048, 1024)
	for codec, data := range map[string][]byte{"pgs": pgs, "dvb": dvb, "vobsub": spu} {
		var logs bytes.Buffer
		reader := ImageTrackReader{track: library.ImageTrack{Codec: codec}, useCached: true,
			cachedPackets: []library.ImagePacket{{Data: data}}, logger: slog.New(slog.NewTextHandler(&logs, nil))}
		if codec == "vobsub" {
			reader.cachedPackets = append(reader.cachedPackets, library.ImagePacket{Data: spu})
		}
		if _, err := reader.DecodeAll(t.Context()); err != nil {
			t.Fatal(err)
		}
		if strings.Count(logs.String(), "level=WARN") != 1 || !strings.Contains(logs.String(), "codec="+codec+" dropped=2") {
			t.Errorf("%s: want one warning with both drops, got %q", codec, logs.String())
		}
	}
}

func TestCleanBitmapDecodeDoesNotWarn(t *testing.T) {
	for codec, data := range map[string][]byte{"pgs": solidPGS(1, 1, 1), "dvb": pageSegment(dvbSegRCS, regionPayload(0, 1, 1)), "vobsub": solidSPU(1, 1)} {
		var logs bytes.Buffer
		reader := ImageTrackReader{track: library.ImageTrack{Codec: codec}, useCached: true,
			cachedPackets: []library.ImagePacket{{Data: data}}, logger: slog.New(slog.NewTextHandler(&logs, nil))}
		if _, err := reader.DecodeAll(t.Context()); err != nil || logs.Len() != 0 {
			t.Errorf("%s: err=%v logs=%q", codec, err, logs.String())
		}
	}
}

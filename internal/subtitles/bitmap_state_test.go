package subtitles

import "testing"

func TestPGSDeclaredLengthLimit(t *testing.T) {
	d := pgsDecoder{objects: make(map[uint16]*pgsObject)}
	d.parseODS(pgsFirst(1, 0x80, maxPGSObjectBytes, 8, 8, []byte{1}))
	if d.objects[1] == nil || d.liveBytes != 1 {
		t.Fatalf("at cap: objects=%d bytes=%d", len(d.objects), d.liveBytes)
	}
	d.parseODS(pgsFirst(1, 0x80, maxPGSObjectBytes+1, 8, 8, []byte{1}))
	if len(d.objects) != 0 || d.liveBytes != 0 {
		t.Fatalf("oversized replacement retained: objects=%d bytes=%d", len(d.objects), d.liveBytes)
	}
}

func TestPGSSegmentAggregateLimit(t *testing.T) {
	for _, part := range []string{"first", "continuation"} {
		t.Run(part, func(t *testing.T) {
			d := pgsDecoder{objects: make(map[uint16]*pgsObject)}
			// Leave 1024 bytes for the assembling object.
			for id := range 8 {
				d.parseODS(pgsFirst(uint16(id), 0xc0, 5, 1920, 1080, []byte{1}))
			}
			d.parseODS(pgsFirst(8, 0xc0, 5, 1024, 183, []byte{1}))
			const base = maxPGSDecoderBytes - 1024
			if d.liveBytes != base {
				t.Fatalf("fixture uses %d bytes, want %d", d.liveBytes, base)
			}
			for _, size := range []int{1024, 1025} {
				if part == "first" {
					d.parseODS(pgsFirst(9, 0x80, 1030, 64, 32, make([]byte, size)))
				} else {
					d.parseODS(pgsFirst(9, 0x80, 1030, 64, 32, []byte{1}))
					d.parseODS(append([]byte{0, 9, 0, 0}, make([]byte, size-1)...))
				}
				if size == 1024 {
					if d.objects[9] == nil || len(d.objects[9].rleBuf) != size || d.liveBytes != maxPGSDecoderBytes {
						t.Fatalf("at cap: object kept=%v bytes=%d", d.objects[9] != nil, d.liveBytes)
					}
				} else if d.objects[9] != nil || d.liveBytes != base {
					t.Fatalf("over cap: object retained=%v bytes=%d", d.objects[9] != nil, d.liveBytes)
				}
			}
		})
	}
}

func TestDVBResizeAggregateLimit(t *testing.T) {
	d := dvbDecoder{regions: make(map[byte]*dvbRegion)}
	for id := range 8 {
		d.parseRCS(regionPayload(byte(id), 1920, 1080))
	}
	d.parseRCS(regionPayload(8, 1024, 183))
	d.parseRCS(regionPayload(9, 1, 1))
	d.parseRCS(regionPayload(9, 1024, 1))
	if d.regions[9] == nil || len(d.regions[9].pix) != 1024 || d.liveBytes != maxDVBDecoderBytes {
		t.Fatalf("at cap: region kept=%v bytes=%d", d.regions[9] != nil, d.liveBytes)
	}
	d.parseRCS(regionPayload(9, 1025, 1))
	if d.regions[9] != nil || d.liveBytes != maxDVBDecoderBytes-1024 {
		t.Fatalf("over cap: region retained=%v bytes=%d", d.regions[9] != nil, d.liveBytes)
	}
}

func TestPGSLiveAccounting(t *testing.T) {
	for _, mode := range []string{"replace", "epoch"} {
		t.Run(mode, func(t *testing.T) {
			d := pgsDecoder{objects: make(map[uint16]*pgsObject)}
			for i := range 10 {
				if mode == "epoch" {
					d.parsePCS([]byte{7, 128, 4, 56, 0, 0, 0, 0x80, 0, 0, 0})
					if d.liveBytes != 0 || len(d.objects) != 0 {
						t.Fatalf("epoch %d retained %d bytes", i, d.liveBytes)
					}
				}
				d.parseODS(pgsFirst(0, 0x80, 7, 1920, 1080, []byte{1}))
				if d.liveBytes != 1 {
					t.Fatalf("first segment %d: %d bytes, want 1", i, d.liveBytes)
				}
				d.parseODS([]byte{0, 0, 0, 0x40, 0, 0})
				if d.objects[0] == nil || d.objects[0].assembling || d.objects[0].rleBuf != nil || d.liveBytes != 1920*1080 {
					t.Fatalf("completed object %d: kept=%v bytes=%d", i, d.objects[0] != nil, d.liveBytes)
				}
			}
		})
	}
}

func TestDVBLiveAccounting(t *testing.T) {
	for _, mode := range []string{"resize", "drop", "mode change"} {
		t.Run(mode, func(t *testing.T) {
			d := dvbDecoder{regions: make(map[byte]*dvbRegion)}
			for i := range 10 {
				d.parseRCS(regionPayload(0, 1920, 1080))
				if d.regions[0] == nil || d.liveBytes != 1920*1080 {
					t.Fatalf("region %d: kept=%v bytes=%d", i, d.regions[0] != nil, d.liveBytes)
				}
				switch mode {
				case "resize":
					d.parseRCS(regionPayload(0, 4, 2))
					if d.liveBytes != 8 || d.regions[0] == nil || len(d.regions[0].pix) != 8 {
						t.Fatalf("resize %d: %d bytes, want 8", i, d.liveBytes)
					}
					continue
				case "drop":
					d.parseRCS(regionPayload(0, 0, 1))
				case "mode change":
					d.parsePCS([]byte{4, 8})
				}
				if d.liveBytes != 0 || len(d.regions) != 0 {
					t.Fatalf("reset %d retained %d bytes", i, d.liveBytes)
				}
			}
		})
	}
}

package library

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func mp4WithSyncSamples(count int) []byte {
	words := func(values ...int) []byte {
		var out []byte
		for _, value := range values {
			out = binary.BigEndian.AppendUint32(out, uint32(value))
		}
		return out
	}
	scale := make([]byte, 24)
	binary.BigEndian.PutUint32(scale[12:], 1000)
	handler := make([]byte, 12)
	copy(handler[8:], "vide")
	sync := words(0, count)
	for sample := range count {
		sync = binary.BigEndian.AppendUint32(sync, uint32(sample+1))
	}
	table := testMP4Box("stbl", testMP4Box("stss", sync), testMP4Box("stts", words(0, 1, count, 1)), testMP4Box("stsz", words(0, 10, count)))
	trak := testMP4Box("trak", testMP4Box("mdia", testMP4Box("mdhd", scale), testMP4Box("hdlr", handler), testMP4Box("minf", table)))
	return testMP4Box("moov", testMP4Box("mvhd", scale), trak)
}

func TestMoreKeyframesThanTheLimitAreOurLimit(t *testing.T) {
	folder := t.TempDir()
	body := mp4WithSyncSamples(2_000_001)
	if err := os.WriteFile(filepath.Join(folder, "film.mp4"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	keyframes, err := ReadKeyframes(context.Background(), store.NewPosix(folder), "film.mp4", int64(len(body)), "mp4")
	var limit *Limit
	if !errors.As(err, &limit) || limit.What != "keyframes" {
		t.Errorf("%d keyframes and %v; want the limit on keyframes", len(keyframes), err)
	}
}

// The end of the video, from packets as ffprobe prints them: in decode order,
// which is not the order they are shown in.
func TestTheVideoEndsWhereTheLatestFrameShownStops(t *testing.T) {
	for _, each := range []struct {
		name, packets string
		frameRate     float64
		want          int64
	}{
		{"the frame states its length", "4.000000,0.040000\n4.040000,0.040000", 25, 40_800_000},
		{"no length, frames out of order", `4.000000,N/A\n4.160000,N/A\n4.080000,N/A\n4.040000,N/A\n4.120000,N/A`, 25, 42_000_000},
		{"one frame and no length", "4.960000,N/A", 25, 50_000_000},
	} {
		t.Run(each.name, func(t *testing.T) {
			testenv.Shims(t, map[string]string{"ffprobe": "printf '" + each.packets + "\\n'"})
			end, err := readVideoEnd(context.Background(), "film", videoEndRead{lastKeyframe: 40_000_000, frameRate: each.frameRate}, nil)
			if err != nil || end < each.want-10 || end > each.want+10 {
				t.Errorf("the video ends at %d ticks (%v); want %d", end, err, each.want)
			}
		})
	}
}

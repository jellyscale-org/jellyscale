package library

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"testing"

	"jellyscale/internal/store"
)

type underreportedTrack struct{ *countingRangeStore }

func (s underreportedTrack) Stat(context.Context, string) (store.Object, error) {
	return store.Object{Key: "0.mkv", Size: storedHead}, nil
}

func TestStoredTrackOutgrowsStat(t *testing.T) {
	st := underreportedTrack{&countingRangeStore{data: make([]byte, maxStoredTrackBytes+1)}}
	obj, err := st.Stat(t.Context(), "0.mkv")
	if err != nil {
		t.Fatal(err)
	}
	_, packets, err := ReadStoredImagePackets(t.Context(), st, obj.Key, obj.Size)
	if !errors.Is(err, ErrBlockTooLarge) || packets != nil || st.bytesRead.Load() < maxStoredTrackBytes+1 {
		t.Fatalf("underreported size: read=%d packets=%d err=%v", st.bytesRead.Load(), len(packets), err)
	}
}

func TestRestoredBlockLimit(t *testing.T) {
	track := ImageTrack{Strip: []byte{1, 2}}
	payload := make([]byte, mkvMaxBlockBytes-1)
	if out, err := track.decompressFrame(payload[:len(payload)-1]); err != nil || len(out) != mkvMaxBlockBytes {
		t.Fatalf("at cap: len=%d err=%v", len(out), err)
	}
	if out, err := track.decompressFrame(payload); !errors.Is(err, ErrBlockTooLarge) || out != nil {
		t.Fatalf("over cap: len=%d err=%v", len(out), err)
	}
}

// Sparse clusters share a small read-only prefix. No second pass should be
// requested when the element or the combined read plan is already too large.
type sparseClusters struct {
	store.Store
	prefix, first []byte
	read          atomic.Int64
}

func (s *sparseClusters) ReadRange(_ context.Context, _ string, from, length int64, _ string) ([]byte, error) {
	s.read.Add(length)
	data := s.prefix
	if from == 0 && s.first != nil {
		data = s.first
	}
	if length > int64(len(data)) {
		return nil, store.ErrInterrupted
	}
	return data[:length], nil
}

const initialClusterRead = mkvInitialBlockWindow + 12

func clusterPrefix(size int) []byte {
	data := make([]byte, initialClusterRead)
	copy(data, mkvEl(mkvCluster, mkvEl(mkvSimpleBlock, mkvBlockBytes(1, 0, []byte{0x16, 0, 11, 7, 128, 4, 56, 0x10, 0, 0, 0, 0, 0, 0}))))
	// Eight bytes of Cluster header followed by five of SimpleBlock header.
	binary.BigEndian.PutUint32(data[4:8], uint32(1<<28|(size+5)))
	binary.BigEndian.PutUint32(data[9:13], uint32(1<<28|size))
	return data
}

func TestMKVElementAndSecondPassLimits(t *testing.T) {
	const stride = 8 << 20
	for _, tc := range []struct {
		name        string
		count, size int
	}{
		{"element", 1, mkvMaxBlockBytes + (64 << 10) + 1},
		// Sixteen 4 MiB reads including headers, plus one byte in the first.
		{"second pass", 16, mkvMaxWindowReadBytes/16 - 13 + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &sparseClusters{first: clusterPrefix(tc.size), prefix: clusterPrefix(tc.size - 1)}
			track := ImageTrack{Codec: "pgs", HasRelativePos: true}
			for i := range tc.count {
				track.Points = append(track.Points, [4]int64{int64(i) * ticksPerMs, int64(i) * stride})
			}
			obj := store.Object{Key: "track.mkv", Size: int64(tc.count) * stride}
			win, err := track.ReadImageWindow(t.Context(), st, obj, 0, 0)
			if !errors.Is(err, ErrBlockTooLarge) || win.Packets != nil || st.read.Load() != int64(tc.count)*initialClusterRead {
				t.Fatalf("read %d bytes, got %d packets and %v, want first pass only and ErrBlockTooLarge", st.read.Load(), len(win.Packets), err)
			}
		})
	}
}

func TestMKVLookbackSharesWindowLimit(t *testing.T) {
	// The last read ends at EOF. The first cluster is needed only for lookback.
	const stride = 1 << 20
	const full = mkvMaxWindowReadBytes / initialClusterRead
	track := ImageTrack{Codec: "pgs", HasRelativePos: true}
	for i := range full + 1 {
		track.Points = append(track.Points, [4]int64{int64(i) * ticksPerMs, int64(i) * stride})
	}
	obj := store.Object{Key: "track.mkv", Size: full*stride + mkvMaxWindowReadBytes%initialClusterRead}
	st := &sparseClusters{prefix: clusterPrefix(18)}
	win, err := track.ReadImageWindow(t.Context(), st, obj, 1, 0)
	if err != nil || len(win.Context) != 1 || len(win.Packets) != full || st.read.Load() != mkvMaxWindowReadBytes {
		t.Fatalf("at cap: read=%d context=%d packets=%d err=%v", st.read.Load(), len(win.Context), len(win.Packets), err)
	}
	st.read.Store(0)
	obj.Size++
	win, err = track.ReadImageWindow(t.Context(), st, obj, 1, 0)
	if !errors.Is(err, ErrBlockTooLarge) || win.Packets != nil || st.read.Load() != mkvMaxWindowReadBytes+1-initialClusterRead {
		t.Fatalf("over cap: read=%d packets=%d err=%v", st.read.Load(), len(win.Packets), err)
	}
}

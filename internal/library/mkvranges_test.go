package library

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/store"
)

// mkvEl encodes an EBML element with a 4-byte VINT size so test offsets are exact.
func mkvEl(id uint32, body ...[]byte) []byte {
	idBytes := []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
	for len(idBytes) > 1 && idBytes[0] == 0 {
		idBytes = idBytes[1:]
	}
	content := bytes.Join(body, nil)
	size := 0x10000000 | len(content)
	return append(append(idBytes, byte(size>>24), byte(size>>16), byte(size>>8), byte(size)), content...)
}

func mkvUint4(v int) []byte {
	return []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
}

// mkvUint is v as an unsigned integer element holds it: size bytes, most
// significant first.
func mkvUint(v uint64, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(v >> (8 * (size - 1 - i)))
	}
	return out
}

func mkvBlockBytes(trackNum byte, relMs int16, payload []byte) []byte {
	out := make([]byte, 4+len(payload))
	out[0] = 0x80 | trackNum
	binary.BigEndian.PutUint16(out[1:3], uint16(relMs))
	out[3] = 0 // no lacing
	copy(out[4:], payload)
	return out
}

func zlibCompress(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type countingRangeStore struct {
	store.Store
	data       []byte
	etag       string
	rangeCalls atomic.Int64
	openCalls  atomic.Int64
	bytesRead  atomic.Int64
	lastETag   atomic.Value
}

func (c *countingRangeStore) ReadRange(_ context.Context, _ string, from, length int64, version string) ([]byte, error) {
	c.rangeCalls.Add(1)
	c.lastETag.Store(version)
	if version != "" && c.etag != "" && version != c.etag {
		return nil, store.ErrChanged
	}
	if from < 0 || length < 0 || from > int64(len(c.data)) || length > int64(len(c.data))-from {
		return nil, store.ErrInterrupted
	}
	c.bytesRead.Add(length)
	return bytes.Clone(c.data[from : from+length]), nil
}

func (c *countingRangeStore) Open(_ context.Context, _ string, from int64, version string) (io.ReadCloser, store.Object, error) {
	c.openCalls.Add(1)
	if version != "" && c.etag != "" && version != c.etag {
		return nil, store.Object{}, store.ErrChanged
	}
	if from < 0 || from > int64(len(c.data)) {
		return nil, store.Object{}, store.ErrInterrupted
	}
	obj := store.Object{Key: "film.mkv", Size: int64(len(c.data)), ETag: c.etag}
	return &countingReader{r: bytes.NewReader(c.data[from:]), total: &c.bytesRead}, obj, nil
}

type countingReader struct {
	r     *bytes.Reader
	total *atomic.Int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.total.Add(int64(n))
	return n, err
}

func (cr *countingReader) Close() error { return nil }

// CueRelativePosition targeting Block (0xA1) inside BlockGroup (0xA0) with
// trailing BlockDuration (0x9B), zlib compression, CodecPrivate, and FlagForced
// must work for both OpenAt and ReadImageWindow.
func TestVobSubBlockGroup0xA1ZlibAndCodecPrivate(t *testing.T) {
	codecPrivate := []byte("size: 720x480\npalette: 000000, ffeb00\n")
	payload1 := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44}, 6000) // > 16 KiB uncompressed
	payload2 := []byte("second-vobsub-spu-packet")

	comp1 := zlibCompress(t, payload1)
	comp2 := zlibCompress(t, payload2)

	// Build two clusters with video padding (> 64 KiB head) so head+Cues reads << whole file:
	// Cluster 1: CueRelativePosition points directly to Block (0xA1) inside BlockGroup (0xA0),
	// followed by BlockDuration (0x9B) = 3500 ms.
	videoPad := make([]byte, 256<<10)
	ts1 := mkvEl(mkvClusterTimestamp, mkvUint4(5000))
	vid1 := mkvEl(mkvSimpleBlock, mkvBlockBytes(1, 0, videoPad))
	blk1 := mkvEl(mkvBlock, mkvBlockBytes(2, 0, comp1))
	dur1 := mkvEl(mkvBlockDuration, mkvUint4(3500))
	grp1 := mkvEl(mkvBlockGroup, blk1, dur1)
	// Offset of 0xA1 inside cluster1 body: len(ts1) + len(vid1) + header of grp1 (1 byte ID + 4 byte VINT = 5).
	rel1To0xA1 := len(ts1) + len(vid1) + 5
	cluster1 := mkvEl(mkvCluster, ts1, vid1, grp1)

	// Cluster 2: CueRelativePosition points to BlockGroup (0xA0), with ReferenceBlock before BlockDuration.
	ts2 := mkvEl(mkvClusterTimestamp, mkvUint4(14000))
	blk2 := mkvEl(mkvBlock, mkvBlockBytes(2, 1000, comp2))
	ref2 := mkvEl(mkvReferenceBlock, []byte{0})
	dur2 := mkvEl(mkvBlockDuration, mkvUint4(2200))
	grp2 := mkvEl(mkvBlockGroup, blk2, ref2, dur2)
	rel2To0xA0 := len(ts2)
	cluster2 := mkvEl(mkvCluster, ts2, grp2)

	encodings := mkvEl(mkvEncodings, mkvEl(mkvEncoding, mkvEl(mkvCompression, mkvEl(mkvCompAlgo, []byte{mkvCompZlib}))))
	tracks := mkvEl(mkvTracks,
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(1)), mkvEl(mkvTrackType, mkvUint4(1))),
		mkvEl(mkvTrackEntry,
			mkvEl(mkvTrackNumber, mkvUint4(2)),
			mkvEl(mkvTrackType, mkvUint4(17)),
			mkvEl(mkvTrackCodec, []byte("S_VOBSUB")),
			mkvEl(mkvCodecPrivate, codecPrivate),
			mkvEl(mkvFlagForced, []byte{1}),
			encodings,
		),
	)
	seekHead := func(tracksAt, cuesAt int) []byte {
		seek := func(id uint32, at int) []byte {
			return mkvEl(mkvSeek, mkvEl(mkvSeekID, mkvUint4(int(id))), mkvEl(mkvSeekPosition, mkvUint4(at)))
		}
		return mkvEl(mkvSeekHead, seek(mkvTracks, tracksAt), seek(mkvCues, cuesAt))
	}
	tracksAt := len(seekHead(0, 0))
	atC1 := tracksAt + len(tracks)
	atC2 := atC1 + len(cluster1)
	cuesAt := atC2 + len(cluster2)
	cuePoint := func(ms, track, clusterOff, relOff int) []byte {
		return mkvEl(mkvCuePoint, mkvEl(mkvCueTime, mkvUint4(ms)),
			mkvEl(mkvCuePosition, mkvEl(mkvCueTrack, mkvUint4(track)), mkvEl(mkvCueCluster, mkvUint4(clusterOff)), mkvEl(mkvCueRelative, mkvUint4(relOff))))
	}
	cues := mkvEl(mkvCues,
		cuePoint(5000, 1, atC1, 0),
		cuePoint(5000, 2, atC1, rel1To0xA1),
		cuePoint(14000, 1, atC2, 0),
		cuePoint(15000, 2, atC2, rel2To0xA0),
	)
	segment := bytes.Join([][]byte{seekHead(tracksAt, cuesAt), tracks, cluster1, cluster2, cues}, nil)
	file := append(mkvEl(ebmlHeader, mkvEl(0x4282, []byte("matroska"))), mkvEl(mkvSegment, segment)...)

	st := &countingRangeStore{data: file, etag: "v1"}
	obj := store.Object{Key: "film.mkv", Size: int64(len(file)), ETag: "v1"}

	found, err := ReadImageCuesVersion(context.Background(), st, obj.Key, obj.Size, obj.ETag)
	if err != nil {
		t.Fatalf("ReadImageCuesVersion: %v", err)
	}
	track, ok := found[1]
	if !ok {
		t.Fatalf("missing image track 1 in %+v", found)
	}
	if track.Codec != "vobsub" || !track.Zlib || !track.HasRelativePos || !track.FlagForced {
		t.Errorf("track metadata = %+v, want vobsub/zlib/hasRelativePos/flagForced", track)
	}
	if !bytes.Equal(track.CodecPrivate, codecPrivate) {
		t.Errorf("CodecPrivate = %q, want %q", track.CodecPrivate, codecPrivate)
	}

	// OpenAt must work on the 0xA1-targeted VobSub cue (within 3.5s duration -> opens at 5.0s; past 8.5s -> opens at cut).
	openInside, err := track.OpenAt(context.Background(), st, obj.Key, obj.Size, 6.5)
	if err != nil {
		t.Fatalf("OpenAt inside 0xA1 VobSub cue: %v", err)
	}
	if openInside != 5.0 {
		t.Errorf("OpenAt(6.5) = %v, want 5.0", openInside)
	}
	openAfter, err := track.OpenAt(context.Background(), st, obj.Key, obj.Size, 9.0)
	if err != nil {
		t.Fatalf("OpenAt after 0xA1 VobSub cue: %v", err)
	}
	if openAfter != 9.0 {
		t.Errorf("OpenAt(9.0) = %v, want 9.0 (cue ended at 8.5s)", openAfter)
	}

	// Full ReadImageWindow must decode both 0xA1 and 0xA0 blocks with exact durations and inflated payloads.
	win, err := track.ReadImageWindow(context.Background(), st, obj, 0, 0)
	if err != nil {
		t.Fatalf("ReadImageWindow: %v", err)
	}
	if len(win.Packets) != 2 {
		t.Fatalf("got %d packets, want 2", len(win.Packets))
	}
	if win.Packets[0].PtsMs != 5000 || win.Packets[0].DurationMs != 3500 || !bytes.Equal(win.Packets[0].Data, payload1) {
		t.Errorf("packet 0: pts=%d dur=%d len=%d; want 5000/3500/%d", win.Packets[0].PtsMs, win.Packets[0].DurationMs, len(win.Packets[0].Data), len(payload1))
	}
	if win.Packets[1].PtsMs != 15000 || win.Packets[1].DurationMs != 2200 || !bytes.Equal(win.Packets[1].Data, payload2) {
		t.Errorf("packet 1: pts=%d dur=%d data=%q; want 15000/2200/%q", win.Packets[1].PtsMs, win.Packets[1].DurationMs, win.Packets[1].Data, payload2)
	}

	// Legacy readerVersion <= 6 row (HasRelativePos=false, empty CodecPrivate): EnsureImageTrackMetadata
	// re-reads only head+Cues on demand without reading clusters.
	legacy := ImageTrack{Codec: "vobsub", Zlib: true, Unit: track.Unit, Points: track.Points}
	beforeBytes := st.bytesRead.Load()
	refreshed, usable, err := EnsureImageTrackMetadata(context.Background(), st, obj, 1, legacy)
	if err != nil || !usable {
		t.Fatalf("EnsureImageTrackMetadata: usable=%v err=%v", usable, err)
	}
	if !refreshed.HasRelativePos || !bytes.Equal(refreshed.CodecPrivate, codecPrivate) || !refreshed.FlagForced {
		t.Errorf("refreshed metadata = %+v", refreshed)
	}
	if st.bytesRead.Load()-beforeBytes >= obj.Size {
		t.Errorf("EnsureImageTrackMetadata read %d bytes (whole file %d)", st.bytesRead.Load()-beforeBytes, obj.Size)
	}
}

func TestMKVRangeCoalescingAndSpanLimit(t *testing.T) {
	ranges := []store.ByteRange{
		{From: 100, Length: 16},
		{From: 100, Length: 16},             // duplicate
		{From: 100 + 32<<10, Length: 4096},  // gap <= 64 KiB -> merged
		{From: 100 + 200<<10, Length: 4096}, // gap > 64 KiB -> separate
		// Two ranges with tiny gap that would exceed 4 MiB span if merged:
		{From: 10 << 20, Length: 3 << 20},
		{From: 13<<20 + 1024, Length: 2 << 20},
	}
	got := joinMKVRanges(ranges)
	want := []store.ByteRange{
		{From: 100, Length: (32 << 10) + 4096},
		{From: 100 + 200<<10, Length: 4096},
		{From: 10 << 20, Length: 3 << 20},
		{From: 13<<20 + 1024, Length: 2 << 20},
	}
	if !slices.Equal(got, want) {
		t.Errorf("joinMKVRanges = %+v, want %+v", got, want)
	}
}

func TestMKVRangeReadsRunEightAtOnceAndCancelOnError(t *testing.T) {
	ranges := make([]store.ByteRange, 16)
	releases := make([]chan struct{}, len(ranges))
	for i := range ranges {
		ranges[i] = store.ByteRange{From: int64(i * 10), Length: 4}
		releases[i] = make(chan struct{})
	}
	started := make(chan int, len(ranges))
	var inFlight, maxFlight atomic.Int64
	st := &barrierRangeStore{
		fn: func(ctx context.Context, from, length int64) ([]byte, error) {
			idx := int(from / 10)
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for old := maxFlight.Load(); cur > old && !maxFlight.CompareAndSwap(old, cur); old = maxFlight.Load() {
			}
			started <- idx
			select {
			case <-releases[idx]:
				return []byte{byte(idx), 1, 2, 3}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	done := make(chan error, 1)
	go func() {
		out, err := readMKVRanges(context.Background(), st, "film.mkv", "v1", ranges)
		if err == nil {
			for i, r := range out {
				if r.from != ranges[i].From || r.data[0] != byte(i) {
					err = errors.New("out-of-order range result")
					break
				}
			}
		}
		done <- err
	}()
	for batch := 0; batch < len(ranges); batch += mkvMaxRangeConcurrency {
		got := make([]int, 0, mkvMaxRangeConcurrency)
		for range mkvMaxRangeConcurrency {
			select {
			case idx := <-started:
				got = append(got, idx)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for 8 concurrent reads")
			}
		}
		for _, idx := range got {
			close(releases[idx])
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if maxFlight.Load() != mkvMaxRangeConcurrency {
		t.Errorf("max concurrent reads = %d, want %d", maxFlight.Load(), mkvMaxRangeConcurrency)
	}
}

type barrierRangeStore struct {
	store.Store
	fn func(ctx context.Context, from, length int64) ([]byte, error)
}

func (b *barrierRangeStore) ReadRange(ctx context.Context, _ string, from, length int64, _ string) ([]byte, error) {
	return b.fn(ctx, from, length)
}

func TestMKVZlibCapRejectsOversizedPayload(t *testing.T) {
	track := ImageTrack{Codec: "pgs", Zlib: true}
	if out, err := track.decompressFrame(zlibCompress(t, make([]byte, mkvMaxBlockBytes))); err != nil || len(out) != mkvMaxBlockBytes {
		t.Fatalf("at cap: len=%d err=%v", len(out), err)
	}
	// Compress 5 MiB of zeros (tiny compressed, > 4 MiB decompressed).
	bomb := zlibCompress(t, make([]byte, (5<<20)+1024))
	_, err := track.decompressFrame(bomb)
	if !errors.Is(err, ErrBlockTooLarge) {
		t.Fatalf("decompressFrame(5 MiB bomb) err = %v, want ErrBlockTooLarge", err)
	}
}

// Reading the first 5-minute window of a multi-window MKV with large video
// filler must read only window 0's subtitle blocks (a tiny fraction of the file)
// and preserve HeaderStrip + PGS cross-window lookback context.
func TestMKVWindowReadReadsOnlyTargetWindowAndLookbackContext(t *testing.T) {
	// Minimal PGS PCS headers:
	// epochStart (0x80) with 1 object; normal (0x00) continuation with 2 objects; clear (0x80) with 0 objects.
	makePCS := func(state, objs byte) []byte {
		return []byte{0x16, 0, 11, 7, 128, 4, 56, 0x10, 0, 0, state, 0, 0, objs}
	}
	// Strip the leading 0x16 byte via Matroska HeaderStrip to test Strip prepending too!
	stripPrefix := []byte{0x16}
	strip := func(b []byte) []byte { return b[1:] }

	// Build 4 clusters spread across 15 minutes, each padded with 2 MiB of video data (~8 MiB file).
	videoPad := make([]byte, 2<<20)
	var clusters [][]byte
	type cueSpec struct {
		ms      int
		payload []byte
	}
	specs := []cueSpec{
		{10_000, makePCS(0x80, 1)},  // window 0
		{299_000, makePCS(0x80, 1)}, // window 0 (epoch start before boundary)
		{300_500, makePCS(0x00, 2)}, // window 1 (normal-case continuation!)
		{650_000, makePCS(0x80, 0)}, // window 2 (clear)
	}
	relOffsets := make([]int, len(specs))
	for i, sp := range specs {
		ts := mkvEl(mkvClusterTimestamp, mkvUint4(sp.ms))
		vid := mkvEl(mkvSimpleBlock, mkvBlockBytes(1, 0, videoPad))
		sub := mkvEl(mkvSimpleBlock, mkvBlockBytes(2, 0, strip(sp.payload)))
		relOffsets[i] = len(ts) + len(vid)
		clusters = append(clusters, mkvEl(mkvCluster, ts, vid, sub))
	}

	encodings := mkvEl(mkvEncodings, mkvEl(mkvEncoding, mkvEl(mkvCompression,
		mkvEl(mkvCompAlgo, []byte{mkvCompHeaderStrip}),
		mkvEl(mkvCompSettings, stripPrefix))))
	tracks := mkvEl(mkvTracks,
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(1)), mkvEl(mkvTrackType, mkvUint4(1))),
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(2)), mkvEl(mkvTrackType, mkvUint4(17)),
			mkvEl(mkvTrackCodec, []byte("S_HDMV/PGS")), encodings),
	)
	seekHead := func(tracksAt, cuesAt int) []byte {
		seek := func(id uint32, at int) []byte {
			return mkvEl(mkvSeek, mkvEl(mkvSeekID, mkvUint4(int(id))), mkvEl(mkvSeekPosition, mkvUint4(at)))
		}
		return mkvEl(mkvSeekHead, seek(mkvTracks, tracksAt), seek(mkvCues, cuesAt))
	}
	tracksAt := len(seekHead(0, 0))
	offset := tracksAt + len(tracks)
	clusterOffsets := make([]int, len(clusters))
	for i, c := range clusters {
		clusterOffsets[i] = offset
		offset += len(c)
	}
	cuesAt := offset
	var cueEntries [][]byte
	for i, sp := range specs {
		cueEntries = append(cueEntries, mkvEl(mkvCuePoint, mkvEl(mkvCueTime, mkvUint4(sp.ms)),
			mkvEl(mkvCuePosition, mkvEl(mkvCueTrack, mkvUint4(2)), mkvEl(mkvCueCluster, mkvUint4(clusterOffsets[i])), mkvEl(mkvCueRelative, mkvUint4(relOffsets[i])))))
	}
	cues := mkvEl(mkvCues, cueEntries...)
	segment := bytes.Join(append(append([][]byte{seekHead(tracksAt, cuesAt), tracks}, clusters...), cues), nil)
	file := append(mkvEl(ebmlHeader, mkvEl(0x4282, []byte("matroska"))), mkvEl(mkvSegment, segment)...)

	st := &countingRangeStore{data: file, etag: "v2"}
	obj := store.Object{Key: "film.mkv", Size: int64(len(file)), ETag: "v2"}
	found, err := ReadImageCuesVersion(context.Background(), st, obj.Key, obj.Size, obj.ETag)
	if err != nil {
		t.Fatal(err)
	}
	track := found[1]
	st.bytesRead.Store(0)
	st.rangeCalls.Store(0)

	// Window 0 [0, 300_000 ms): reads only the 2 packets in window 0, never video or window 1/2.
	w0, err := track.ReadImageWindow(context.Background(), st, obj, 0, 300_000)
	if err != nil {
		t.Fatalf("ReadImageWindow(w0): %v", err)
	}
	if len(w0.Context) != 0 || len(w0.Packets) != 2 || w0.NextPtsMs != 300_500 {
		t.Fatalf("w0 = ctx:%d pkts:%d next:%d; want 0, 2, 300500", len(w0.Context), len(w0.Packets), w0.NextPtsMs)
	}
	if !bytes.Equal(w0.Packets[0].Data, specs[0].payload) || !bytes.Equal(w0.Packets[1].Data, specs[1].payload) {
		t.Errorf("HeaderStrip restore mismatch in window 0")
	}
	// Bytes read must be tiny (< 1% of the 8+ MiB file).
	if read := st.bytesRead.Load(); read > 128<<10 {
		t.Errorf("window 0 read %d bytes of %d-byte file (want <= 128 KiB)", read, len(file))
	}

	// Window 1 [300_000, 600_000 ms): first packet (300_500) is a normal-case continuation,
	// so Context must contain the preceding 299_000 ms epoch start packet!
	w1, err := track.ReadImageWindow(context.Background(), st, obj, 300_000, 600_000)
	if err != nil {
		t.Fatalf("ReadImageWindow(w1): %v", err)
	}
	if len(w1.Packets) != 1 || w1.Packets[0].PtsMs != 300_500 || w1.NextPtsMs != 650_000 {
		t.Fatalf("w1 packets = %+v next=%d", w1.Packets, w1.NextPtsMs)
	}
	if len(w1.Context) != 1 || w1.Context[0].PtsMs != 299_000 {
		t.Fatalf("w1 context = %+v, want [299000 ms epoch start]", w1.Context)
	}
}

func TestReadStoredImagePacketsSequentialFallbackWithoutCues(t *testing.T) {
	payload := []byte{0x16, 0, 11, 7, 128, 4, 56, 0x10, 0, 0, 0x80, 0, 0, 1}
	tracks := mkvEl(mkvTracks,
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(1)), mkvEl(mkvTrackType, mkvUint4(17)),
			mkvEl(mkvTrackCodec, []byte("S_HDMV/PGS")), mkvEl(mkvFlagForced, []byte{1})),
	)
	cluster := mkvEl(mkvCluster,
		mkvEl(mkvClusterTimestamp, mkvUint4(4000)),
		mkvEl(mkvBlockGroup, mkvEl(mkvBlock, mkvBlockBytes(1, 250, payload)), mkvEl(mkvBlockDuration, mkvUint4(1500))),
	)
	// No SeekHead and no Cues at all!
	file := append(mkvEl(ebmlHeader, mkvEl(0x4282, []byte("matroska"))), mkvEl(mkvSegment, tracks, cluster)...)
	st := &countingRangeStore{data: file}

	track, packets, err := ReadStoredImagePackets(context.Background(), st, "0.mkv", int64(len(file)))
	if err != nil {
		t.Fatalf("ReadStoredImagePackets: %v", err)
	}
	if track.Codec != "pgs" || !track.FlagForced {
		t.Errorf("track = %+v, want pgs/forced", track)
	}
	if len(packets) != 1 || packets[0].PtsMs != 4250 || packets[0].DurationMs != 1500 || !bytes.Equal(packets[0].Data, payload) {
		t.Errorf("packets = %+v, want 1 packet at 4250ms dur 1500ms", packets)
	}
}

func TestMKVRangeReadsCancelSiblingsAndReturnFirstError(t *testing.T) {
	ranges := make([]store.ByteRange, 12)
	releases := make([]chan struct{}, len(ranges))
	for i := range ranges {
		ranges[i] = store.ByteRange{From: int64(i * 10), Length: 4}
		releases[i] = make(chan struct{})
	}
	sentinel := errors.New("injected range failure")
	const failingIdx = 3
	started := make(chan int, len(ranges))
	cancelled := make(chan int, len(ranges))

	st := &barrierRangeStore{
		fn: func(ctx context.Context, from, length int64) ([]byte, error) {
			idx := int(from / 10)
			started <- idx
			select {
			case <-releases[idx]:
				if idx == failingIdx {
					return nil, sentinel
				}
				return []byte{byte(idx), 1, 2, 3}, nil
			case <-ctx.Done():
				cancelled <- idx
				return nil, ctx.Err()
			}
		},
	}

	type outcome struct {
		out []mkvRangeData
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		out, err := readMKVRanges(context.Background(), st, "film.mkv", "v1", ranges)
		done <- outcome{out, err}
	}()

	active := make([]int, 0, mkvMaxRangeConcurrency)
	for range mkvMaxRangeConcurrency {
		select {
		case idx := <-started:
			active = append(active, idx)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for initial 8 concurrent reads")
		}
	}
	if !slices.Contains(active, failingIdx) {
		t.Fatalf("failing read %d not among initial batch %v", failingIdx, active)
	}
	close(releases[failingIdx])

	for range mkvMaxRangeConcurrency - 1 {
		select {
		case <-cancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for sibling read cancellation")
		}
	}
	select {
	case res := <-done:
		if !errors.Is(res.err, sentinel) || res.out != nil {
			t.Fatalf("readMKVRanges = (%v, %v), want (nil, %v)", res.out, res.err, sentinel)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for readMKVRanges to return")
	}
	select {
	case extra := <-started:
		t.Errorf("read %d started after cancellation", extra)
	default:
	}
}

func TestMKVResourceGuards(t *testing.T) {
	t.Run("maxStoredTrackBytes rejects oversized stored track before reading", func(t *testing.T) {
		st := &countingRangeStore{}
		_, _, err := ReadStoredImagePackets(context.Background(), st, "0.mkv", maxStoredTrackBytes+1)
		if !errors.Is(err, ErrBlockTooLarge) {
			t.Fatalf("err = %v, want ErrBlockTooLarge", err)
		}
		if st.openCalls.Load() != 0 || st.rangeCalls.Load() != 0 {
			t.Errorf("store was touched (%d opens, %d ranges) despite size exceeding maxStoredTrackBytes", st.openCalls.Load(), st.rangeCalls.Load())
		}
	})

	t.Run("mkvMaxBlockBytes rejects oversized raw block", func(t *testing.T) {
		track := ImageTrack{Codec: "pgs"}
		if _, err := track.decompressFrame(make([]byte, mkvMaxBlockBytes+1)); !errors.Is(err, ErrBlockTooLarge) {
			t.Fatalf("raw oversized block err = %v, want ErrBlockTooLarge", err)
		}
	})

	t.Run("MaxImageLookbackPackets returns ErrLookbackLimit instead of dropping context", func(t *testing.T) {
		// Packet 0 is epoch start (0x80), packets 1..MaxImageLookbackPackets+1 are
		// normal-case (0x00) continuations. Requesting a window starting at packet
		// MaxImageLookbackPackets+1 must walk back MaxImageLookbackPackets without
		// reaching packet 0 and fail with ErrLookbackLimit.
		makePCS := func(state byte) []byte {
			return []byte{0x16, 0, 11, 7, 128, 4, 56, 0x10, 0, 0, state, 0, 0, 1}
		}
		total := MaxImageLookbackPackets + 2
		var buf bytes.Buffer
		points := make([][4]int64, total)
		for i := range total {
			state := byte(0x00)
			if i == 0 {
				state = 0x80
			}
			ts := mkvEl(mkvClusterTimestamp, mkvUint4(i*1000))
			blk := mkvEl(mkvSimpleBlock, mkvBlockBytes(2, 0, makePCS(state)))
			cl := mkvEl(mkvCluster, ts, blk)
			points[i] = [4]int64{int64(i) * 1000 * ticksPerMs, int64(buf.Len()), int64(len(ts)), 0}
			buf.Write(cl)
		}
		file := buf.Bytes()
		st := &countingRangeStore{data: file, etag: "v1"}
		obj := store.Object{Key: "film.mkv", Size: int64(len(file)), ETag: "v1"}
		track := ImageTrack{Codec: "pgs", Unit: ticksPerMs, HasRelativePos: true, Points: points}

		windowStartMs := int64(MaxImageLookbackPackets+1) * 1000
		if _, err := track.ReadImageWindow(context.Background(), st, obj, windowStartMs, windowStartMs+5000); !errors.Is(err, ErrLookbackLimit) {
			t.Fatalf("lookback past MaxImageLookbackPackets err = %v, want ErrLookbackLimit", err)
		}
		// Control: requesting at packet MaxImageLookbackPackets (just inside limit) finds packet 0 and succeeds!
		controlStartMs := int64(MaxImageLookbackPackets) * 1000
		win, err := track.ReadImageWindow(context.Background(), st, obj, controlStartMs, controlStartMs+5000)
		if err != nil {
			t.Fatalf("control lookback at exact limit failed: %v", err)
		}
		if len(win.Context) != MaxImageLookbackPackets || win.Context[0].PtsMs != 0 {
			t.Errorf("control context len=%d first=%d, want %d and 0", len(win.Context), win.Context[0].PtsMs, MaxImageLookbackPackets)
		}
	})

	t.Run("mkvMaxWindowReadBytes caps aggregate reads before touching store", func(t *testing.T) {
		// 4,200 sparse cue points spaced 1 MiB apart each require ~16 KiB initial
		// window (~67 MiB > 64 MiB mkvMaxWindowReadBytes). Must fail before any ReadRange.
		const nPoints = 4200
		const stride = int64(1 << 20)
		points := make([][4]int64, nPoints)
		for i := range nPoints {
			points[i] = [4]int64{int64(i) * 50 * ticksPerMs, int64(i+1) * stride, 100 << 10, 0}
		}
		st := &countingRangeStore{etag: "v1"}
		obj := store.Object{Key: "film.mkv", Size: int64(nPoints+2) * stride, ETag: "v1"}
		track := ImageTrack{Codec: "pgs", Unit: ticksPerMs, HasRelativePos: true, Points: points}

		if _, err := track.ReadImageWindow(context.Background(), st, obj, 0, 300_000); !errors.Is(err, ErrBlockTooLarge) {
			t.Fatalf("oversized window err = %v, want ErrBlockTooLarge", err)
		}
		if st.rangeCalls.Load() != 0 {
			t.Errorf("oversized window issued %d ReadRange calls, want 0", st.rangeCalls.Load())
		}
	})
}

// mkvEl8 encodes an EBML element with an 8-byte VINT size (matching mkvmerge/ffmpeg).
func mkvEl8(id uint32, body ...[]byte) []byte {
	idBytes := []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
	for len(idBytes) > 1 && idBytes[0] == 0 {
		idBytes = idBytes[1:]
	}
	content := bytes.Join(body, nil)
	n := uint64(len(content))
	hdr := append(idBytes, 0x01, byte(n>>48), byte(n>>40), byte(n>>32), byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	return append(hdr, content...)
}

func buildMultiHeaderMKV(t *testing.T, payloads [][]byte, trackNum byte) ([]byte, []int, []int) {
	t.Helper()
	videoPad := make([]byte, 128<<10) // > mkvMaxRangeGap (64 KiB) so header & block cannot coalesce
	var clusters [][]byte
	relOffsets := make([]int, len(payloads))
	ms := []int{10_000, 20_000, 30_000, 40_000}
	for i, p := range payloads {
		ts := mkvEl(mkvClusterTimestamp, mkvUint4(ms[i]))
		vid := mkvEl(mkvSimpleBlock, mkvBlockBytes(1, 0, videoPad))
		vidAfter := mkvEl(mkvSimpleBlock, mkvBlockBytes(1, 10, videoPad))
		var sub []byte
		switch i {
		case 0:
			// SimpleBlock (0xA3) in 8-byte VINT cluster (12-byte header).
			sub = mkvEl(mkvSimpleBlock, mkvBlockBytes(trackNum, 0, p))
			relOffsets[i] = len(ts) + len(vid)
			clusters = append(clusters, mkvEl8(mkvCluster, ts, vid, sub, vidAfter))
		case 1:
			// BlockGroup (0xA0) in 4-byte VINT cluster (8-byte header).
			blk := mkvEl(mkvBlock, mkvBlockBytes(trackNum, 0, p))
			dur := mkvEl(mkvBlockDuration, mkvUint4(1500))
			sub = mkvEl(mkvBlockGroup, blk, dur)
			relOffsets[i] = len(ts) + len(vid)
			clusters = append(clusters, mkvEl(mkvCluster, ts, vid, sub, vidAfter))
		case 2:
			// Direct Block (0xA1) inside BlockGroup in 8-byte VINT cluster (12-byte header).
			blk := mkvEl(mkvBlock, mkvBlockBytes(trackNum, 0, p))
			dur := mkvEl(mkvBlockDuration, mkvUint4(2500))
			grp := mkvEl(mkvBlockGroup, blk, dur)
			relOffsets[i] = len(ts) + len(vid) + 5
			clusters = append(clusters, mkvEl8(mkvCluster, ts, vid, grp, vidAfter))
		default:
			// Oversized SimpleBlock (> 16 KiB) requiring pass 2 tail read.
			sub = mkvEl(mkvSimpleBlock, mkvBlockBytes(trackNum, 0, p))
			relOffsets[i] = len(ts) + len(vid)
			clusters = append(clusters, mkvEl8(mkvCluster, ts, vid, sub, vidAfter))
		}
	}

	tracks := mkvEl(mkvTracks,
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(1)), mkvEl(mkvTrackType, mkvUint4(1))),
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(int(trackNum))), mkvEl(mkvTrackType, mkvUint4(17)),
			mkvEl(mkvTrackCodec, []byte("S_HDMV/PGS"))),
	)
	seekHead := func(tracksAt, cuesAt int) []byte {
		seek := func(id uint32, at int) []byte {
			return mkvEl(mkvSeek, mkvEl(mkvSeekID, mkvUint4(int(id))), mkvEl(mkvSeekPosition, mkvUint4(at)))
		}
		return mkvEl(mkvSeekHead, seek(mkvTracks, tracksAt), seek(mkvCues, cuesAt))
	}
	tracksAt := len(seekHead(0, 0))
	offset := tracksAt + len(tracks)
	clusterOffsets := make([]int, len(clusters))
	for i, c := range clusters {
		clusterOffsets[i] = offset
		offset += len(c)
	}
	cuesAt := offset
	var cueEntries [][]byte
	for i := range payloads {
		cueEntries = append(cueEntries, mkvEl(mkvCuePoint, mkvEl(mkvCueTime, mkvUint4(ms[i])),
			mkvEl(mkvCuePosition, mkvEl(mkvCueTrack, mkvUint4(int(trackNum))), mkvEl(mkvCueCluster, mkvUint4(clusterOffsets[i])), mkvEl(mkvCueRelative, mkvUint4(relOffsets[i])))))
	}
	cues := mkvEl(mkvCues, cueEntries...)
	segment := bytes.Join(append(append([][]byte{seekHead(tracksAt, cuesAt), tracks}, clusters...), cues), nil)
	file := append(mkvEl(ebmlHeader, mkvEl(0x4282, []byte("matroska"))), mkvEl(mkvSegment, segment)...)
	return file, clusterOffsets, relOffsets
}

func TestDirectBlockStartReadSkipsClusterHeaderReads(t *testing.T) {
	large := bytes.Repeat([]byte{0x16, 0x00, 0x0b, 0x01}, 6000) // 24 KiB > 16 KiB initial window
	payloads := [][]byte{
		[]byte{0x16, 0, 11, 1, 128, 4, 56, 0x10, 0, 0, 0x80, 0, 0, 1},
		[]byte{0x16, 0, 11, 2, 128, 4, 56, 0x10, 0, 0, 0x80, 0, 0, 1},
		[]byte{0x16, 0, 11, 3, 128, 4, 56, 0x10, 0, 0, 0x80, 0, 0, 1},
		large,
	}
	file, _, _ := buildMultiHeaderMKV(t, payloads, 2)
	st := &countingRangeStore{data: file, etag: "v1"}
	obj := store.Object{Key: "film.mkv", Size: int64(len(file)), ETag: "v1"}

	found, err := ReadImageCuesVersion(context.Background(), st, obj.Key, obj.Size, obj.ETag)
	if err != nil {
		t.Fatalf("ReadImageCuesVersion: %v", err)
	}
	track := found[1]
	if track.TrackNumber != 2 {
		t.Fatalf("TrackNumber = %d, want 2", track.TrackNumber)
	}

	// Direct path (TrackNumber known): 4 block windows in pass 1 + 1 tail read in pass 2 = 5 reads.
	st.rangeCalls.Store(0)
	directWin, err := track.ReadImageRange(context.Background(), st, obj, 0, 300_000, false)
	if err != nil {
		t.Fatalf("direct ReadImageRange: %v", err)
	}
	directReads := st.rangeCalls.Load()
	if directReads != 5 {
		t.Errorf("direct ReadImageRange issued %d range reads, want 5 (4 block windows + 1 tail, no cluster headers)", directReads)
	}

	// Legacy path (TrackNumber == 0): 4 cluster headers + 4 block windows + 1 tail read = 9 reads.
	legacy := track
	legacy.TrackNumber = 0
	st.rangeCalls.Store(0)
	legacyWin, err := legacy.ReadImageRange(context.Background(), st, obj, 0, 300_000, false)
	if err != nil {
		t.Fatalf("legacy ReadImageRange: %v", err)
	}
	legacyReads := st.rangeCalls.Load()
	if legacyReads != 9 {
		t.Errorf("legacy ReadImageRange issued %d range reads, want 9", legacyReads)
	}

	if len(directWin.Packets) != len(payloads) || len(legacyWin.Packets) != len(payloads) {
		t.Fatalf("packet counts: direct=%d legacy=%d want=%d", len(directWin.Packets), len(legacyWin.Packets), len(payloads))
	}
	for i := range payloads {
		if !bytes.Equal(directWin.Packets[i].Data, payloads[i]) ||
			directWin.Packets[i].PtsMs != legacyWin.Packets[i].PtsMs ||
			directWin.Packets[i].DurationMs != legacyWin.Packets[i].DurationMs {
			t.Errorf("packet %d mismatch: direct=(pts:%d dur:%d len:%d) legacy=(pts:%d dur:%d len:%d)",
				i, directWin.Packets[i].PtsMs, directWin.Packets[i].DurationMs, len(directWin.Packets[i].Data),
				legacyWin.Packets[i].PtsMs, legacyWin.Packets[i].DurationMs, len(legacyWin.Packets[i].Data))
		}
	}
	if directWin.Packets[1].DurationMs != 1500 || directWin.Packets[2].DurationMs != 2500 {
		t.Errorf("durations = (%d, %d), want (1500, 2500)", directWin.Packets[1].DurationMs, directWin.Packets[2].DurationMs)
	}
}

func TestDirectBlockStartReadFallsBackOnMismatch(t *testing.T) {
	t.Run("wrong track number falls back to cluster header", func(t *testing.T) {
		payload := []byte{0x16, 0, 11, 1, 128, 4, 56, 0x10, 0, 0, 0x80, 0, 0, 1}
		file, _, _ := buildMultiHeaderMKV(t, [][]byte{payload}, 2)
		st := &countingRangeStore{data: file, etag: "v1"}
		obj := store.Object{Key: "film.mkv", Size: int64(len(file)), ETag: "v1"}
		found, err := ReadImageCuesVersion(context.Background(), st, obj.Key, obj.Size, obj.ETag)
		if err != nil {
			t.Fatal(err)
		}
		track := found[1]
		track.TrackNumber = 9 // Does not match block's track 2.
		st.rangeCalls.Store(0)
		win, err := track.ReadImageRange(context.Background(), st, obj, 0, 300_000, false)
		if err != nil {
			t.Fatalf("expected fallback to succeed, got %v", err)
		}
		if len(win.Packets) != 1 || !bytes.Equal(win.Packets[0].Data, payload) {
			t.Fatalf("unexpected fallback packets: %+v", win.Packets)
		}
		if got := st.rangeCalls.Load(); got != 2 {
			t.Errorf("range reads = %d, want 2 (direct miss + fallback cluster header)", got)
		}
	})

	t.Run("ambiguous block header inside offset span falls back to cluster header", func(t *testing.T) {
		// Build a cluster with a 12-byte header (8-byte VINT) whose preceding video
		// block ends with a fake 7-byte SimpleBlock for track 2 at offset +5, so two
		// standard header lengths (5 and 12) match and force a cluster-header fallback.
		realPayload := append([]byte{0xA3, 0x86, 0x82, 0x00, 0x00, 0x00, 0x01, 0x02}, bytes.Repeat([]byte{0x55}, 16)...)
		ts := mkvEl(mkvClusterTimestamp, mkvUint4(5000))
		fake := append([]byte{0xA3, 0x85}, mkvBlockBytes(2, 0, []byte{0x99})...) // 7 bytes total
		vidPad := make([]byte, 128<<10)
		copy(vidPad[len(vidPad)-len(fake):], fake)
		vid := mkvEl(mkvSimpleBlock, mkvBlockBytes(1, 0, vidPad))
		realBlk := mkvEl(mkvSimpleBlock, mkvBlockBytes(2, 0, realPayload))
		relOff := len(ts) + len(vid)
		cluster := mkvEl8(mkvCluster, ts, vid, realBlk)
		tracks := mkvEl(mkvTracks,
			mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(1)), mkvEl(mkvTrackType, mkvUint4(1))),
			mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(2)), mkvEl(mkvTrackType, mkvUint4(17)),
				mkvEl(mkvTrackCodec, []byte("S_HDMV/PGS"))),
		)
		seekHead := func(tracksAt, cuesAt int) []byte {
			seek := func(id uint32, at int) []byte {
				return mkvEl(mkvSeek, mkvEl(mkvSeekID, mkvUint4(int(id))), mkvEl(mkvSeekPosition, mkvUint4(at)))
			}
			return mkvEl(mkvSeekHead, seek(mkvTracks, tracksAt), seek(mkvCues, cuesAt))
		}
		tracksAt := len(seekHead(0, 0))
		clusterAt := tracksAt + len(tracks)
		cuesAt := clusterAt + len(cluster)
		cues := mkvEl(mkvCues, mkvEl(mkvCuePoint, mkvEl(mkvCueTime, mkvUint4(5000)),
			mkvEl(mkvCuePosition, mkvEl(mkvCueTrack, mkvUint4(2)), mkvEl(mkvCueCluster, mkvUint4(clusterAt)), mkvEl(mkvCueRelative, mkvUint4(relOff)))))
		segment := bytes.Join([][]byte{seekHead(tracksAt, cuesAt), tracks, cluster, cues}, nil)
		file := append(mkvEl(ebmlHeader, mkvEl(0x4282, []byte("matroska"))), mkvEl(mkvSegment, segment)...)

		st := &countingRangeStore{data: file, etag: "v1"}
		obj := store.Object{Key: "film.mkv", Size: int64(len(file)), ETag: "v1"}
		found, err := ReadImageCuesVersion(context.Background(), st, obj.Key, obj.Size, obj.ETag)
		if err != nil {
			t.Fatal(err)
		}
		st.rangeCalls.Store(0)
		win, err := found[1].ReadImageRange(context.Background(), st, obj, 0, 300_000, false)
		if err != nil {
			t.Fatalf("ambiguous ReadImageRange: %v", err)
		}
		if len(win.Packets) != 1 || !bytes.Equal(win.Packets[0].Data, realPayload) {
			t.Fatalf("got payload %x, want real payload %x", win.Packets[0].Data, realPayload)
		}
		if got := st.rangeCalls.Load(); got != 2 {
			t.Errorf("range reads = %d, want 2 (ambiguous hit must fall back to cluster header)", got)
		}
	})

	t.Run("missing cluster header fails after fallback", func(t *testing.T) {
		st := &countingRangeStore{data: bytes.Repeat([]byte{0x00}, 2048), etag: "v1"}
		obj := store.Object{Key: "film.mkv", Size: 2048, ETag: "v1"}
		track := ImageTrack{
			Codec:          "pgs",
			Unit:           ticksPerMs,
			HasRelativePos: true,
			TrackNumber:    2,
			Points:         [][4]int64{{5000 * ticksPerMs, 100, 128, 0}},
		}
		if _, err := track.ReadImageRange(context.Background(), st, obj, 0, 300_000, false); !errors.Is(err, ErrUnknownPicture) {
			t.Fatalf("err = %v, want ErrUnknownPicture", err)
		}
		if got := st.rangeCalls.Load(); got != 2 {
			t.Errorf("range reads = %d, want 2 (block window + fallback cluster header)", got)
		}
	})
}

func TestRefreshImageTrackMetadata(t *testing.T) {
	payload := []byte{0x16, 0, 11, 1, 128, 4, 56, 0x10, 0, 0, 0x80, 0, 0, 1}
	file, _, _ := buildMultiHeaderMKV(t, [][]byte{payload}, 3)
	st := &countingRangeStore{data: file, etag: "v1"}
	obj := store.Object{Key: "film.mkv", Size: int64(len(file)), ETag: "v1"}

	found, err := ReadImageCuesVersion(context.Background(), st, obj.Key, obj.Size, obj.ETag)
	if err != nil {
		t.Fatal(err)
	}
	full := found[1]

	// Already-verified track: zero store reads and nil refreshed map.
	st.rangeCalls.Store(0)
	got, refreshed, ok, err := RefreshImageTrackMetadata(context.Background(), st, obj, 1, full)
	if err != nil || !ok || refreshed != nil || got.TrackNumber != 3 || st.rangeCalls.Load() != 0 {
		t.Fatalf("verified track: ok=%v refreshedNil=%v trackNum=%d reads=%d err=%v", ok, refreshed == nil, got.TrackNumber, st.rangeCalls.Load(), err)
	}

	// Legacy track lacking HasRelativePos: refreshes head+Cues and returns map with HasRelativePos + TrackNumber.
	legacy := ImageTrack{Codec: "pgs", Unit: full.Unit, Points: full.Points}
	got, refreshed, ok, err = RefreshImageTrackMetadata(context.Background(), st, obj, 1, legacy)
	if err != nil || !ok || refreshed == nil {
		t.Fatalf("legacy track: ok=%v refreshed=%v err=%v", ok, refreshed, err)
	}
	if !got.HasRelativePos || got.TrackNumber != 3 || !refreshed[1].HasRelativePos || refreshed[1].TrackNumber != 3 {
		t.Errorf("refreshed track = %+v, map[1] = %+v", got, refreshed[1])
	}

	// Track with HasRelativePos=true but TrackNumber=0 (base release reading): must refresh to populate TrackNumber.
	noTrackNum := full
	noTrackNum.TrackNumber = 0
	got, refreshed, ok, err = RefreshImageTrackMetadata(context.Background(), st, obj, 1, noTrackNum)
	if err != nil || !ok || refreshed == nil {
		t.Fatalf("track without TrackNumber: ok=%v refreshed=%v err=%v", ok, refreshed, err)
	}
	if got.TrackNumber != 3 || refreshed[1].TrackNumber != 3 {
		t.Errorf("trackNum refresh got=%d map=%d, want 3", got.TrackNumber, refreshed[1].TrackNumber)
	}
}

func TestDirectBlockStartReadSkipsCRCAndVoidInBlockGroup(t *testing.T) {
	payload := []byte{0x16, 0, 11, 1, 128, 4, 56, 0x10, 0, 0, 0x80, 0, 0, 1}
	videoPad := make([]byte, 128<<10)
	ts := mkvEl(mkvClusterTimestamp, mkvUint4(5000))
	vid := mkvEl(mkvSimpleBlock, mkvBlockBytes(1, 0, videoPad))
	crc := mkvEl(mkvCRC32, []byte{0xDE, 0xAD, 0xBE, 0xEF})
	void := mkvEl(mkvVoid, []byte{0x00, 0x00, 0x00, 0x00})
	blk := mkvEl(mkvBlock, mkvBlockBytes(2, 0, payload))
	dur := mkvEl(mkvBlockDuration, mkvUint4(1800))
	grp := mkvEl(mkvBlockGroup, crc, void, blk, dur)
	relOff := len(ts) + len(vid)
	cluster := mkvEl8(mkvCluster, ts, vid, grp)
	tracks := mkvEl(mkvTracks,
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(1)), mkvEl(mkvTrackType, mkvUint4(1))),
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(2)), mkvEl(mkvTrackType, mkvUint4(17)),
			mkvEl(mkvTrackCodec, []byte("S_HDMV/PGS"))),
	)
	seekHead := func(tracksAt, cuesAt int) []byte {
		seek := func(id uint32, at int) []byte {
			return mkvEl(mkvSeek, mkvEl(mkvSeekID, mkvUint4(int(id))), mkvEl(mkvSeekPosition, mkvUint4(at)))
		}
		return mkvEl(mkvSeekHead, seek(mkvTracks, tracksAt), seek(mkvCues, cuesAt))
	}
	tracksAt := len(seekHead(0, 0))
	clusterAt := tracksAt + len(tracks)
	cuesAt := clusterAt + len(cluster)
	cues := mkvEl(mkvCues, mkvEl(mkvCuePoint, mkvEl(mkvCueTime, mkvUint4(5000)),
		mkvEl(mkvCuePosition, mkvEl(mkvCueTrack, mkvUint4(2)), mkvEl(mkvCueCluster, mkvUint4(clusterAt)), mkvEl(mkvCueRelative, mkvUint4(relOff)))))
	segment := bytes.Join([][]byte{seekHead(tracksAt, cuesAt), tracks, cluster, cues}, nil)
	file := append(mkvEl(ebmlHeader, mkvEl(0x4282, []byte("matroska"))), mkvEl(mkvSegment, segment)...)

	st := &countingRangeStore{data: file, etag: "v1"}
	obj := store.Object{Key: "film.mkv", Size: int64(len(file)), ETag: "v1"}
	found, err := ReadImageCuesVersion(context.Background(), st, obj.Key, obj.Size, obj.ETag)
	if err != nil {
		t.Fatal(err)
	}
	st.rangeCalls.Store(0)
	win, err := found[1].ReadImageRange(context.Background(), st, obj, 0, 300_000, false)
	if err != nil {
		t.Fatalf("ReadImageRange with CRC/Void in BlockGroup: %v", err)
	}
	if len(win.Packets) != 1 || !bytes.Equal(win.Packets[0].Data, payload) || win.Packets[0].DurationMs != 1800 {
		t.Fatalf("packets = %+v, want 1 packet with dur=1800", win.Packets)
	}
	if got := st.rangeCalls.Load(); got != 1 {
		t.Errorf("range reads = %d, want 1 (CRC-32 and Void before Block must not trigger fallback)", got)
	}
}

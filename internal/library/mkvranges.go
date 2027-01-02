package library

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"sync"
	"sync/atomic"

	"jellyscale/internal/store"
)

// The reader runs in a subtitle slot of 100 MiB. A window's pictures are at most 64 MiB
// (subtitles.MaxWindowDecodedBytes), their decoder holds at most 16 MiB and the packets
// restored for the window at most 16 MiB: 96 MiB together. The ranges fetched for a window
// (up to 64 MiB) are held beside the packets restored from them, 80 MiB, before any picture
// is decoded. A stored track is streamed from the store, holding no file bytes, and one
// without an index restores at most 64 MiB of packets in all; the reader then also keeps the
// retained packets inside the slot when it decodes a window (see subtitles.ImageTrackOptions).
const (
	mkvMaxRangeConcurrency       = 8
	mkvMaxRangeGap               = 64 << 10 // 64 KiB coalescing gap
	mkvMaxRangeSpan              = 4 << 20  // 4 MiB maximum coalesced span
	mkvInitialBlockWindow        = 16 << 10 // 16 KiB initial block read (fits most subtitle blocks in 1 pass)
	mkvMaxBlockBytes             = 4 << 20  // 4 MiB cap on raw or zlib-decompressed subtitle block payload
	mkvMaxWindowReadBytes        = 64 << 20 // bytes fetched per window
	mkvMaxWindowPayloadBytes     = 16 << 20 // restored packet bytes per window, including lookback
	mkvMaxSequentialPayloadBytes = 64 << 20 // restored packet bytes in all for a stored track without an index
	// MaxImageLookbackPackets bounds how many preceding packets are scanned when
	// the first packet in a window continues an earlier PGS or DVB display set.
	MaxImageLookbackPackets = 64
	maxStoredTrackBytes     = 64 << 20
	ticksPerMs              = 10_000
)

// ErrBlockTooLarge reports that a subtitle block, its decompressed payload, or
// a window's aggregate reads or restored packets exceed the safety caps.
var ErrBlockTooLarge = errors.New("subtitle block exceeds size limit")

// ErrLookbackLimit reports that an incremental PGS or DVB display set had no
// preceding epoch start or mode change within MaxImageLookbackPackets.
var ErrLookbackLimit = errors.New("image subtitle lookback exceeded limit")

// ImagePacket is one decompressed subtitle packet read from a Matroska track.
type ImagePacket struct {
	// PtsMs is the packet's presentation timestamp in milliseconds on the file's clock.
	PtsMs int64
	// DurationMs is the block's Matroska BlockDuration in milliseconds, or -1 if absent.
	DurationMs int64
	// Data is the decompressed, header-restored packet payload.
	Data []byte

	// What a block says of itself, which a walk of a track checks against the Cues
	// that led to it: its track's number and its time inside its cluster, and the
	// cluster's own time (-1 if the bytes read of its header did not hold one), all
	// in timestamp steps. A cluster that opens with a CRC-32 or Void longer than
	// those bytes says in clusterResume where in the file to read on (see
	// readClusterTimes); it is 0 if there is no more to read.
	blockTrack    uint64
	relSteps      int64
	clusterSteps  int64
	clusterResume int64
}

// ImagePacketWindow holds the packets needed to decode one time window of a track.
type ImagePacketWindow struct {
	// Context holds any preceding packets (before startMs) required to seed
	// incremental decoder state when the first packet of the window continues an
	// earlier display set. Decoders apply them without emitting cues for them.
	Context []ImagePacket
	// Packets holds every packet whose timestamp lies in [startMs, endMs).
	Packets []ImagePacket
	// NextPtsMs is the timestamp in milliseconds of the next packet after the
	// window (from the Cues index), or -1 if no packet follows.
	NextPtsMs int64
}

type mkvRangeData struct {
	from int64
	data []byte
}

// joinMKVRanges deduplicates and coalesces byte ranges in file order. Gaps up to
// 64 KiB are merged so long as the combined span does not exceed 4 MiB.
func joinMKVRanges(ranges []store.ByteRange) []store.ByteRange {
	if len(ranges) == 0 {
		return nil
	}
	sorted := make([]store.ByteRange, 0, len(ranges))
	for _, r := range ranges {
		if r.From < 0 || r.Length <= 0 {
			continue
		}
		sorted = append(sorted, r)
	}
	if len(sorted) == 0 {
		return nil
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].From == sorted[j].From {
			return sorted[i].Length < sorted[j].Length
		}
		return sorted[i].From < sorted[j].From
	})
	planned := make([]store.ByteRange, 0, len(sorted))
	for _, next := range sorted {
		last := len(planned) - 1
		if last >= 0 {
			lastStart := planned[last].From
			lastEnd := lastStart + planned[last].Length
			nextEnd := next.From + next.Length
			if nextEnd <= lastEnd {
				continue // Completely covered by the previous range.
			}
			gap := next.From - lastEnd
			mergedLen := nextEnd - lastStart
			if gap <= mkvMaxRangeGap && mergedLen <= mkvMaxRangeSpan {
				planned[last].Length = mergedLen
				continue
			}
		}
		planned = append(planned, next)
	}
	return planned
}

// readMKVRanges fetches every planned range pinned to version. Stores that
// implement store.RangeBatchReader (such as Posix) open the file once and
// issue preads; all other stores (such as S3) run up to 8 concurrent ReadRange
// calls.
func readMKVRanges(ctx context.Context, s store.Store, key, version string, planned []store.ByteRange) ([]mkvRangeData, error) {
	if len(planned) == 0 {
		return nil, nil
	}
	if batch, ok := s.(store.RangeBatchReader); ok {
		chunks, err := batch.ReadRanges(ctx, key, planned, version)
		if err != nil {
			return nil, err
		}
		out := make([]mkvRangeData, len(planned))
		for i, r := range planned {
			if int64(len(chunks[i])) != r.Length {
				return nil, fmt.Errorf("%w: short range read at %d", store.ErrInterrupted, r.From)
			}
			out[i] = mkvRangeData{from: r.From, data: chunks[i]}
		}
		return out, nil
	}

	working, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	results := make([][]byte, len(planned))
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(len(planned), mkvMaxRangeConcurrency) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for working.Err() == nil {
				index := int(next.Add(1)) - 1
				if index >= len(planned) {
					return
				}
				r := planned[index]
				data, err := s.ReadRange(working, key, r.From, r.Length, version)
				if err != nil {
					cancel(err)
					return
				}
				if int64(len(data)) != r.Length {
					cancel(fmt.Errorf("%w: short range read at %d", store.ErrInterrupted, r.From))
					return
				}
				results[index] = data
			}
		}()
	}
	workers.Wait()
	if err := context.Cause(working); err != nil {
		return nil, err
	}
	out := make([]mkvRangeData, len(planned))
	for i, r := range planned {
		out[i] = mkvRangeData{from: r.From, data: results[i]}
	}
	return out, nil
}

// sliceFromRanges returns a view of [from, from+length) inside sorted, non-overlapping
// range reads, or nil if the requested slice is not wholly covered.
func sliceFromRanges(reads []mkvRangeData, from, length int64) []byte {
	if length <= 0 {
		return []byte{}
	}
	i := sort.Search(len(reads), func(idx int) bool {
		return reads[idx].from+int64(len(reads[idx].data)) > from
	})
	if i == len(reads) || reads[i].from > from {
		return nil
	}
	off := from - reads[i].from
	if off+length > int64(len(reads[i].data)) {
		return nil
	}
	return reads[i].data[off : off+length]
}

// availableFromRanges returns the longest prefix starting at from covered by reads.
func availableFromRanges(reads []mkvRangeData, from int64) []byte {
	i := sort.Search(len(reads), func(idx int) bool {
		return reads[idx].from+int64(len(reads[idx].data)) > from
	})
	if i == len(reads) || reads[i].from > from {
		return nil
	}
	return reads[i].data[from-reads[i].from:]
}

func ticksToMs(ticks int64) int64 {
	if ticks >= 0 {
		return (ticks + ticksPerMs/2) / ticksPerMs
	}
	return (ticks - ticksPerMs/2) / ticksPerMs
}

// ReadImageWindow reads only the packets whose timestamps fall in [startMs, endMs)
// on the file's clock (or all packets when endMs <= 0), using pinned multi-range
// reads from the Matroska Cues index without reading unrelated tracks or the whole
// file. When startMs > 0 and the first in-window packet continues an earlier PGS
// or DVB display set, preceding context packets back to the nearest epoch start
// are included in Context.
func (t ImageTrack) ReadImageWindow(ctx context.Context, s store.Store, object store.Object, startMs, endMs int64) (ImagePacketWindow, error) {
	return t.ReadImageRange(ctx, s, object, startMs, endMs, endMs <= 0)
}

// ReadImageRange reads the packets whose timestamps fall in [startMs, endMs) on
// the file's clock, or through the end of the track when unbounded is set. Unlike
// ReadImageWindow, a bounded end at or below zero is empty rather than unbounded,
// so a negative file clock start cannot turn a window into the whole track.
func (t ImageTrack) ReadImageRange(ctx context.Context, s store.Store, object store.Object, startMs, endMs int64, unbounded bool) (ImagePacketWindow, error) {
	if len(t.Points) == 0 {
		return ImagePacketWindow{NextPtsMs: -1}, nil
	}
	if !t.HasRelativePos && t.whole == nil {
		return ImagePacketWindow{}, fmt.Errorf("%w: track lacks CueRelativePosition", ErrUnknownPicture)
	}
	startTicks := startMs * ticksPerMs
	lo := sort.Search(len(t.Points), func(i int) bool { return t.Points[i][0] >= startTicks })
	hi := len(t.Points)
	if !unbounded {
		endTicks := endMs * ticksPerMs
		hi = sort.Search(len(t.Points), func(i int) bool { return t.Points[i][0] >= endTicks })
	}
	if hi < lo {
		hi = lo
	}
	nextPts := int64(-1)
	if hi < len(t.Points) {
		nextPts = ticksToMs(t.Points[hi][0])
	}
	if lo == hi {
		return ImagePacketWindow{NextPtsMs: nextPts}, nil
	}

	budget := newWindowReadBudget()
	packets, err := t.readPointsRange(ctx, s, object, t.Points[lo:hi], &budget)
	if err != nil {
		return ImagePacketWindow{}, err
	}

	// If the first in-window packet continues an earlier PGS/DVB display set,
	// fetch the preceding epoch's packets so the decoder has its active objects.
	var ctxPackets []ImagePacket
	if lo > 0 && (t.Codec == "pgs" || t.Codec == "dvb") {
		if _, starts := t.classify(packetBlock{prefix: packets[0].Data, duration: packets[0].DurationMs * ticksPerMs}, 0); !starts {
			ctxPackets, err = t.readLookbackContext(ctx, s, object, lo, &budget)
			if err != nil {
				return ImagePacketWindow{}, err
			}
		}
	}
	return ImagePacketWindow{
		Context:   ctxPackets,
		Packets:   packets,
		NextPtsMs: nextPts,
	}, nil
}

// StartsDisplaySet reports whether pkt begins an independent display set
// (PGS epoch start / acquisition point, DVB mode change / acquisition, or any
// VobSub packet) rather than continuing an earlier packet's state.
func (t ImageTrack) StartsDisplaySet(pkt ImagePacket) bool {
	_, starts := t.classify(packetBlock{prefix: pkt.Data, duration: pkt.DurationMs * ticksPerMs}, 0)
	return starts
}

// readLookbackContext reads preceding packets before lo back to the nearest
// epoch/mode-change start (bounded by MaxImageLookbackPackets) in chronological
// order. If no epoch start is found within MaxImageLookbackPackets while earlier
// packets still precede the bound, it returns ErrLookbackLimit rather than
// silently dropping leading objects.
func (t ImageTrack) readLookbackContext(ctx context.Context, s store.Store, object store.Object, lo int, budget *windowReadBudget) ([]ImagePacket, error) {
	first := max(0, lo-MaxImageLookbackPackets)
	// Walk backward one small batch at a time starting from the immediate predecessor.
	// Most PGS/DVB continuations reference only 1-2 preceding display sets.
	step := 4
	var collected []ImagePacket
	for cur := lo; cur > first; {
		batchLo := max(first, cur-step)
		batch, err := t.readPointsRange(ctx, s, object, t.Points[batchLo:cur], budget)
		if err != nil {
			return nil, err
		}
		for i := len(batch) - 1; i >= 0; i-- {
			if t.StartsDisplaySet(batch[i]) {
				return append(batch[i:], collected...), nil
			}
		}
		collected = append(batch, collected...)
		cur = batchLo
		step *= 2
	}
	if first > 0 {
		return nil, fmt.Errorf("%w: no epoch start within %d preceding packets", ErrLookbackLimit, MaxImageLookbackPackets)
	}
	return collected, nil
}

// readPointsRange reads and decodes the exact Matroska blocks for points using
// coalesced, ETag-pinned ranged-read passes. When TrackNumber is known, it skips
// the separate 16-byte cluster-header read and validates the block directly,
// falling back to the cluster-header read on any mismatch.
func (t ImageTrack) readPointsRange(ctx context.Context, s store.Store, object store.Object, points [][4]int64, budget *windowReadBudget) ([]ImagePacket, error) {
	if t.TrackNumber > 0 && t.whole == nil {
		return t.readPointsDirect(ctx, s, object, points, budget)
	}
	return t.readPoints(ctx, s, object, points, budget, maxClusterHeaderLen)
}

type locatedBlock struct {
	ptsTicks      int64
	at            int64
	elemID        uint32
	elemHdr       int64
	elemSize      int64
	needEnd       int64
	clusterSteps  int64
	clusterResume int64
}

// readPointsDirect reads block-start windows without issuing separate 16-byte
// cluster-header reads, accepting a match only when exactly one standard EBML
// cluster header length (5..12 bytes) yields a valid block for t.TrackNumber.
// Any unmatched or ambiguous point falls back to reading its cluster header.
func (t ImageTrack) readPointsDirect(ctx context.Context, s store.Store, object store.Object, points [][4]int64, budget *windowReadBudget) ([]ImagePacket, error) {
	if len(points) == 0 {
		return nil, nil
	}
	var want []store.ByteRange
	for _, pt := range points {
		clusterOff, relOff := pt[1], pt[2]
		if clusterOff < 0 || clusterOff >= object.Size || relOff < 0 {
			return nil, fmt.Errorf("%w: cue point outside file (%d+%d)", ErrUnknownPicture, clusterOff, relOff)
		}
		blockStart := clusterOff + 5 + relOff
		if blockStart < object.Size {
			blockEnd := min(object.Size, clusterOff+12+relOff+mkvInitialBlockWindow)
			if blockEnd > blockStart {
				want = append(want, store.ByteRange{
					From:   blockStart,
					Length: blockEnd - blockStart,
				})
			}
		}
	}

	pass1, err := budget.read(ctx, s, object, want)
	if err != nil {
		return nil, err
	}

	locs := make([]locatedBlock, len(points))
	var fallbackIdx []int
	var fallbackWant []store.ByteRange
	seenClusters := make(map[int64]struct{})

	for i, pt := range points {
		if loc, ok := t.matchDirectBlock(pass1, pt[1], pt[2], object.Size); ok {
			loc.ptsTicks = pt[0]
			locs[i] = loc
			continue
		}
		fallbackIdx = append(fallbackIdx, i)
		if _, seen := seenClusters[pt[1]]; !seen {
			seenClusters[pt[1]] = struct{}{}
			fallbackWant = append(fallbackWant, store.ByteRange{
				From:   pt[1],
				Length: min(maxClusterHeaderLen, object.Size-pt[1]),
			})
		}
	}

	if len(fallbackIdx) > 0 {
		headers, err := budget.read(ctx, s, object, fallbackWant)
		if err != nil {
			return nil, err
		}

		for _, i := range fallbackIdx {
			pt := points[i]
			head := availableFromRanges(headers, pt[1])
			id, clusterHdr, _, ok := ebml(head)
			if !ok || id != mkvCluster {
				return nil, fmt.Errorf("%w: no cluster at %d", ErrUnknownPicture, pt[1])
			}
			at := pt[1] + clusterHdr + pt[2]
			loc, err := locateBlock(pass1, pt[0], at, object.Size)
			if err != nil {
				return nil, err
			}
			locs[i] = loc
		}
	}

	var pass2Want []store.ByteRange
	for _, loc := range locs {
		raw := availableFromRanges(pass1, loc.at)
		if int64(len(raw)) < loc.needEnd-loc.at {
			haveEnd := loc.at + int64(len(raw))
			pass2Want = append(pass2Want, store.ByteRange{
				From:   haveEnd,
				Length: loc.needEnd - haveEnd,
			})
		}
	}
	return t.finishLocatedBlocks(ctx, s, object, pass1, pass2Want, locs, budget)
}

func (t ImageTrack) matchDirectBlock(pass1 []mkvRangeData, clusterOff, relOff, objSize int64) (locatedBlock, bool) {
	type candidate struct {
		loc     locatedBlock
		childAt int64 // file offset of inner 0xA1 Block when loc.elemID == mkvBlockGroup, else -1
	}
	var found []candidate
	for hdr := int64(5); hdr <= 12; hdr++ {
		at := clusterOff + hdr + relOff
		if at >= objSize {
			continue
		}
		raw := availableFromRanges(pass1, at)
		elemID, elemHdr, elemSize, ok := ebml(raw)
		if !ok || elemSize < 0 || (elemID != mkvSimpleBlock && elemID != mkvBlockGroup && elemID != mkvBlock) {
			continue
		}
		if elemSize > mkvMaxBlockBytes+(64<<10) {
			continue
		}
		needEnd := at + elemHdr + elemSize
		if elemID == mkvBlock {
			needEnd = min(objSize, needEnd+trailingDurationScan)
		}
		if needEnd > objSize {
			continue
		}
		childAt, matched := blockMatchesTrack(raw, at, elemID, elemHdr, elemSize, t.TrackNumber)
		if !matched {
			continue
		}
		found = append(found, candidate{
			loc: locatedBlock{
				at:       at,
				elemID:   elemID,
				elemHdr:  elemHdr,
				elemSize: elemSize,
				needEnd:  needEnd,
			},
			childAt: childAt,
		})
	}
	if len(found) == 1 {
		return found[0].loc, true
	}
	// A CueRelativePosition pointing at Block (0xA1) inside a BlockGroup (0xA0)
	// can match both the enclosing 0xA0 and its own 0xA1 child within [5..12];
	// both name the exact same block, and the 0xA0 also carries BlockDuration.
	if len(found) == 2 {
		a, b := found[0], found[1]
		if a.loc.elemID == mkvBlockGroup && b.loc.elemID == mkvBlock && a.childAt == b.loc.at {
			return a.loc, true
		}
		if b.loc.elemID == mkvBlockGroup && a.loc.elemID == mkvBlock && b.childAt == a.loc.at {
			return b.loc, true
		}
	}
	return locatedBlock{}, false
}

func blockMatchesTrack(raw []byte, at int64, elemID uint32, elemHdr, elemSize int64, wantTrack uint64) (int64, bool) {
	if int64(len(raw)) < elemHdr {
		return -1, false
	}
	body := raw[elemHdr:min(int64(len(raw)), elemHdr+elemSize)]
	if elemID != mkvBlockGroup {
		track, _, _, ok := blockHeader(body)
		return -1, ok && track == wantTrack
	}
	var off int64
	for off < int64(len(body)) {
		childID, childHdr, childSize, ok := ebml(body[off:])
		if !ok || childSize < 0 || off+childHdr+childSize > elemSize {
			return -1, false
		}
		if childID == mkvBlock {
			blkEnd := min(int64(len(body)), off+childHdr+childSize)
			track, _, _, ok := blockHeader(body[off+childHdr : blkEnd])
			return at + elemHdr + off, ok && track == wantTrack
		}
		if off+childHdr+childSize > int64(len(body)) {
			return -1, false
		}
		off += childHdr + childSize
	}
	return -1, false
}

func locateBlock(pass1 []mkvRangeData, ptsTicks, at, objSize int64) (locatedBlock, error) {
	raw := availableFromRanges(pass1, at)
	elemID, elemHdr, elemSize, ok := ebml(raw)
	if !ok || elemSize < 0 || (elemID != mkvSimpleBlock && elemID != mkvBlockGroup && elemID != mkvBlock) {
		return locatedBlock{}, fmt.Errorf("%w: no block at %d", ErrUnknownPicture, at)
	}
	if elemSize > mkvMaxBlockBytes+(64<<10) {
		return locatedBlock{}, fmt.Errorf("%w: element size %d at %d", ErrBlockTooLarge, elemSize, at)
	}
	needEnd := at + elemHdr + elemSize
	if elemID == mkvBlock {
		needEnd = min(objSize, needEnd+trailingDurationScan)
	}
	if needEnd > objSize {
		return locatedBlock{}, fmt.Errorf("%w: block runs past end of file at %d", ErrUnknownPicture, at)
	}
	return locatedBlock{
		ptsTicks: ptsTicks,
		at:       at,
		elemID:   elemID,
		elemHdr:  elemHdr,
		elemSize: elemSize,
		needEnd:  needEnd,
	}, nil
}

// bytes is the located element as the two passes of reads hold it.
func (loc locatedBlock) bytes(pass1, pass2 []mkvRangeData) ([]byte, error) {
	needLen := loc.needEnd - loc.at
	if raw := sliceFromRanges(pass1, loc.at, needLen); raw != nil {
		return raw, nil
	}
	prefix := availableFromRanges(pass1, loc.at)
	tail := sliceFromRanges(pass2, loc.at+int64(len(prefix)), needLen-int64(len(prefix)))
	if tail == nil {
		return nil, fmt.Errorf("%w: missing block bytes at %d", store.ErrInterrupted, loc.at)
	}
	combined := make([]byte, needLen)
	copy(combined, prefix)
	copy(combined[len(prefix):], tail)
	return combined, nil
}

func (t ImageTrack) finishLocatedBlocks(ctx context.Context, s store.Store, object store.Object, pass1 []mkvRangeData, pass2Want []store.ByteRange, locs []locatedBlock, budget *windowReadBudget) ([]ImagePacket, error) {
	var pass2 []mkvRangeData
	var err error
	if len(pass2Want) > 0 {
		pass2, err = budget.read(ctx, s, object, pass2Want)
		if err != nil {
			return nil, err
		}
	}

	out := make([]ImagePacket, len(locs))
	for i, loc := range locs {
		raw, err := loc.bytes(pass1, pass2)
		if err != nil {
			return nil, err
		}
		pkt, err := t.parseFullBlock(raw, loc.ptsTicks, loc.at, budget)
		if err != nil {
			return nil, err
		}
		pkt.clusterSteps, pkt.clusterResume = loc.clusterSteps, loc.clusterResume
		out[i] = pkt
	}
	return out, nil
}

// readPoints is readPointsRange reading headerLen bytes at each cluster: 16 are
// enough to find where its blocks begin, and a walk reads 32 to find its time too.
func (t ImageTrack) readPoints(ctx context.Context, s store.Store, object store.Object, points [][4]int64, budget *windowReadBudget, headerLen int64) ([]ImagePacket, error) {
	if len(points) == 0 {
		return nil, nil
	}
	if t.whole != nil {
		return t.readPointsFromMemory(t.whole, points, budget)
	}

	// Pass 1: deduplicated cluster headers + initial 16 KiB block windows.
	// Cluster headers are always 5..12 bytes (4-byte ID + 1..8-byte VINT size),
	// so starting the initial block window at cluster+5+rel and extending through
	// cluster+12+rel+mkvInitialBlockWindow guarantees at least mkvInitialBlockWindow
	// bytes from the exact block start in one pass, and coalesces cluster header +
	// block into one request whenever rel <= 64 KiB.
	var want []store.ByteRange
	seenClusters := make(map[int64]struct{}, len(points))
	for _, pt := range points {
		clusterOff, relOff := pt[1], pt[2]
		if clusterOff < 0 || clusterOff >= object.Size || relOff < 0 {
			return nil, fmt.Errorf("%w: cue point outside file (%d+%d)", ErrUnknownPicture, clusterOff, relOff)
		}
		if _, seen := seenClusters[clusterOff]; !seen {
			seenClusters[clusterOff] = struct{}{}
			want = append(want, store.ByteRange{
				From:   clusterOff,
				Length: min(headerLen, object.Size-clusterOff),
			})
		}
		blockStart := clusterOff + 5 + relOff
		if blockStart < object.Size {
			blockEnd := min(object.Size, clusterOff+12+relOff+mkvInitialBlockWindow)
			if blockEnd > blockStart {
				want = append(want, store.ByteRange{
					From:   blockStart,
					Length: blockEnd - blockStart,
				})
			}
		}
	}

	pass1, err := budget.read(ctx, s, object, want)
	if err != nil {
		return nil, err
	}

	locs := make([]locatedBlock, len(points))
	var pass2Want []store.ByteRange

	for i, pt := range points {
		head := availableFromRanges(pass1, pt[1])
		id, clusterHdr, _, ok := ebml(head)
		if !ok || id != mkvCluster {
			return nil, fmt.Errorf("%w: no cluster at %d", ErrUnknownPicture, pt[1])
		}
		at := pt[1] + clusterHdr + pt[2]
		loc, err := locateBlock(pass1, pt[0], at, object.Size)
		if err != nil {
			return nil, err
		}
		steps, resume := clusterSteps(head, clusterHdr)
		if resume > 0 {
			resume += pt[1]
		}
		loc.clusterSteps, loc.clusterResume = steps, resume
		locs[i] = loc
		raw := availableFromRanges(pass1, at)
		if int64(len(raw)) < loc.needEnd-at {
			haveEnd := at + int64(len(raw))
			pass2Want = append(pass2Want, store.ByteRange{
				From:   haveEnd,
				Length: loc.needEnd - haveEnd,
			})
		}
	}

	return t.finishLocatedBlocks(ctx, s, object, pass1, pass2Want, locs, budget)
}

// Both range passes and every lookback batch share these allowances.
// Small compressed reads can still yield large retained packet payloads.
type windowReadBudget struct {
	readRemaining    int64
	payloadRemaining int
	reads            int // The ranges asked of the store, which a walk reports.
}

func newWindowReadBudget() windowReadBudget {
	return windowReadBudget{readRemaining: mkvMaxWindowReadBytes, payloadRemaining: mkvMaxWindowPayloadBytes}
}

// newSequentialReadBudget bounds the packets restored from a stored track read from its
// start, without an index: 64 MiB in all, apart from a window's 16 MiB.
func newSequentialReadBudget() windowReadBudget {
	return windowReadBudget{payloadRemaining: mkvMaxSequentialPayloadBytes}
}

func (b *windowReadBudget) restore(t ImageTrack, frame []byte) ([]byte, error) {
	data, err := t.decompressFrame(frame)
	if err != nil {
		return nil, err
	}
	if len(data) > b.payloadRemaining {
		return nil, fmt.Errorf("%w: restored packet needs %d bytes with %d remaining", ErrBlockTooLarge, len(data), b.payloadRemaining)
	}
	b.payloadRemaining -= len(data)
	return data, nil
}

func (b *windowReadBudget) read(ctx context.Context, s store.Store, object store.Object, want []store.ByteRange) ([]mkvRangeData, error) {
	planned := joinMKVRanges(want)
	size := plannedRangeBytes(planned)
	if size > b.readRemaining {
		return nil, fmt.Errorf("%w: window needs %d bytes with %d remaining", ErrBlockTooLarge, size, b.readRemaining)
	}
	b.readRemaining -= size
	b.reads += len(planned)
	return readMKVRanges(ctx, s, object.Key, object.ETag, planned)
}

func plannedRangeBytes(planned []store.ByteRange) int64 {
	var total int64
	for _, r := range planned {
		total += r.Length
	}
	return total
}

func (t ImageTrack) readPointsFromMemory(buf []byte, points [][4]int64, budget *windowReadBudget) ([]ImagePacket, error) {
	out := make([]ImagePacket, len(points))
	for i, pt := range points {
		if pt[1] < 0 || pt[1] >= int64(len(buf)) {
			return nil, fmt.Errorf("%w: cue point outside buffer at %d", ErrUnknownPicture, pt[1])
		}
		id, clusterHdr, _, ok := ebml(buf[pt[1]:])
		if !ok || id != mkvCluster {
			return nil, fmt.Errorf("%w: no cluster at %d", ErrUnknownPicture, pt[1])
		}
		at := pt[1] + clusterHdr + pt[2]
		if at < 0 || at >= int64(len(buf)) {
			return nil, fmt.Errorf("%w: block outside buffer at %d", ErrUnknownPicture, at)
		}
		pkt, err := t.parseFullBlock(buf[at:], pt[0], at, budget)
		if err != nil {
			return nil, err
		}
		out[i] = pkt
	}
	return out, nil
}

// parseFullBlock parses a full SimpleBlock (0xA3), BlockGroup (0xA0), or
// Block (0xA1, with optional trailing BlockDuration 0x9B), decompressing zlib
// safely up to mkvMaxBlockBytes and prepending any HeaderStrip bytes.
func (t ImageTrack) parseFullBlock(raw []byte, ptsTicks, at int64, budget *windowReadBudget) (ImagePacket, error) {
	id, header, size, ok := ebml(raw)
	if !ok || size < 0 || header+size > int64(len(raw)) {
		return ImagePacket{}, fmt.Errorf("%w: truncated block at %d", ErrUnknownPicture, at)
	}
	var block []byte
	durTicks := int64(-1)
	switch id {
	case mkvSimpleBlock:
		block = raw[header : header+size]
	case mkvBlockGroup:
		group := raw[header : header+size]
		var foundBlock bool
		ebmlChildren(group, func(childID uint32, body []byte) {
			switch childID {
			case mkvBlock:
				if !foundBlock {
					block, foundBlock = body, true
				}
			case mkvBlockDuration:
				durTicks = int64(ebmlUint(body)) * t.Unit
			}
		})
		if !foundBlock {
			return ImagePacket{}, fmt.Errorf("%w: a block group at %d holds no block", ErrUnknownPicture, at)
		}
	case mkvBlock:
		block = raw[header : header+size]
		if rest := raw[header+size:]; len(rest) > 0 {
			durTicks = scanBlockDuration(rest, t.Unit)
		}
	default:
		return ImagePacket{}, fmt.Errorf("%w: unexpected element 0x%x at %d", ErrUnknownPicture, id, at)
	}

	number, rel, frame, ok := blockHeader(block)
	if !ok {
		return ImagePacket{}, fmt.Errorf("%w: a laced or short block at %d", ErrUnknownPicture, at)
	}
	data, err := budget.restore(t, frame)
	if err != nil {
		return ImagePacket{}, err
	}
	durMs := int64(-1)
	if durTicks >= 0 {
		durMs = ticksToMs(durTicks)
	}
	return ImagePacket{
		PtsMs:      ticksToMs(ptsTicks),
		DurationMs: durMs,
		Data:       data,
		blockTrack: number,
		relSteps:   rel,
	}, nil
}

// decompressFrame inflates zlib (capped at mkvMaxBlockBytes) and prepends Strip.
func (t ImageTrack) decompressFrame(frame []byte) ([]byte, error) {
	out := frame
	if t.Zlib {
		zr, err := zlib.NewReader(bytes.NewReader(frame))
		if err != nil {
			return nil, fmt.Errorf("%w: zlib open: %v", ErrUnknownPicture, err)
		}
		inflated, err := io.ReadAll(io.LimitReader(zr, mkvMaxBlockBytes+1))
		closeErr := zr.Close()
		if err != nil {
			return nil, fmt.Errorf("%w: zlib read: %v", ErrUnknownPicture, err)
		}
		if len(inflated) > mkvMaxBlockBytes {
			return nil, fmt.Errorf("%w: zlib payload exceeds %d bytes", ErrBlockTooLarge, mkvMaxBlockBytes)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("%w: zlib close: %v", ErrUnknownPicture, closeErr)
		}
		out = inflated
	} else {
		if len(out) > mkvMaxBlockBytes {
			return nil, fmt.Errorf("%w: raw payload exceeds %d bytes", ErrBlockTooLarge, mkvMaxBlockBytes)
		}
		out = bytes.Clone(out)
	}
	if len(t.Strip) > 0 {
		if len(t.Strip)+len(out) > mkvMaxBlockBytes {
			return nil, fmt.Errorf("%w: stripped payload exceeds %d bytes", ErrBlockTooLarge, mkvMaxBlockBytes)
		}
		prefixed := make([]byte, len(t.Strip)+len(out))
		copy(prefixed, t.Strip)
		copy(prefixed[len(t.Strip):], out)
		out = prefixed
	}
	return out, nil
}

// ReadStoredImagePackets reads all packets of a single-track stored Matroska
// subtitle asset (written by subtitles.FillImages). It streams the single-track
// Matroska file once from its start without holding the file in memory,
// restoring at most 64 MiB of packets in all for the track
// (mkvMaxSequentialPayloadBytes). A stored track that holds more restored
// packets or more than 64 MiB of file is refused with ErrBlockTooLarge.
func ReadStoredImagePackets(ctx context.Context, s store.Store, key string, size int64) (ImageTrack, []ImagePacket, error) {
	if size > maxStoredTrackBytes {
		return ImageTrack{}, nil, fmt.Errorf("%w: stored image track is %d bytes", ErrBlockTooLarge, size)
	}
	// Sequential walk on the single-track Matroska asset, streamed from the store.
	body, _, err := s.Open(ctx, key, 0, "")
	if err != nil {
		return ImageTrack{}, nil, err
	}
	defer body.Close()
	limited := &storedTrackCapReader{r: body, max: maxStoredTrackBytes}
	br := bufio.NewReaderSize(limited, 64<<10)
	track, packets, parseErr := parseSingleTrackMKVReader(ctx, br)
	if errors.Is(limited.err, ErrBlockTooLarge) {
		return ImageTrack{}, nil, fmt.Errorf("%w: stored image track exceeds %d bytes", ErrBlockTooLarge, maxStoredTrackBytes)
	}
	if errors.Is(parseErr, ErrBlockTooLarge) {
		return ImageTrack{}, nil, parseErr
	}
	// A file that claimed a different size than its Stat still must be detected as oversized,
	// even when the parser stopped at a damaged header before reading it all.
	if _, err := io.Copy(io.Discard, limited); err != nil {
		if errors.Is(err, ErrBlockTooLarge) {
			return ImageTrack{}, nil, fmt.Errorf("%w: stored image track exceeds %d bytes", ErrBlockTooLarge, maxStoredTrackBytes)
		}
		return ImageTrack{}, nil, err
	}
	if parseErr != nil {
		return ImageTrack{}, nil, parseErr
	}
	return track, packets, nil
}

// storedTrackCapReader enforces max bytes from the store even when Stat underreports.
type storedTrackCapReader struct {
	r    io.Reader
	max  int64
	read int64
	err  error
}

func (c *storedTrackCapReader) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	n, err := c.r.Read(p)
	if n > 0 {
		c.read += int64(n)
		if c.read > c.max {
			c.err = fmt.Errorf("%w: stored image track exceeds %d bytes", ErrBlockTooLarge, c.max)
			return 0, c.err
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = err
	}
	return n, err
}

// parseSingleTrackMKV parses a single-track Matroska file held in memory. The store
// path streams the same parse (parseSingleTrackMKVReader) so file bytes are never all held.
func parseSingleTrackMKV(data []byte) (ImageTrack, []ImagePacket, error) {
	return parseSingleTrackMKVReader(context.Background(), bufio.NewReaderSize(bytes.NewReader(data), 64<<10))
}

// storedMKVParser parses a single-track stored Matroska file one element at a time.
type storedMKVParser struct {
	ctx      context.Context
	br       *bufio.Reader
	budget   windowReadBudget
	unit     int64
	track    ImageTrack
	trackNum uint64
	packets  []ImagePacket
}

func parseSingleTrackMKVReader(ctx context.Context, br *bufio.Reader) (ImageTrack, []ImagePacket, error) {
	p := &storedMKVParser{ctx: ctx, br: br, budget: newSequentialReadBudget(), unit: 1_000_000}
	return p.parse()
}

// readMKVElementHeader reads the next element's ID and body size without consuming the body.
func readMKVElementHeader(br *bufio.Reader) (id uint32, header, size int64, ok bool, err error) {
	first, err := br.Peek(1)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, 0, 0, false, nil
		}
		return 0, 0, 0, false, err
	}
	idLen := 1
	for mask := byte(0x80); idLen <= 4 && first[0]&mask == 0; mask >>= 1 {
		idLen++
	}
	if idLen > 4 {
		return 0, 0, 0, false, nil
	}
	head, err := br.Peek(idLen + 1)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, 0, 0, false, nil
		}
		return 0, 0, 0, false, err
	}
	sizeLen := 1
	for mask := byte(0x80); sizeLen <= 8 && head[idLen]&mask == 0; mask >>= 1 {
		sizeLen++
	}
	if sizeLen > 8 {
		return 0, 0, 0, false, nil
	}
	head, err = br.Peek(idLen + sizeLen)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, 0, 0, false, nil
		}
		return 0, 0, 0, false, err
	}
	for _, c := range head[:idLen] {
		id = id<<8 | uint32(c)
	}
	value := uint64(head[idLen]) & (0xFF >> sizeLen)
	allOnes := value == 0xFF>>sizeLen
	for _, c := range head[idLen+1 : idLen+sizeLen] {
		value = value<<8 | uint64(c)
		allOnes = allOnes && c == 0xFF
	}
	if allOnes || value > 1<<62 {
		size = -1
	} else {
		size = int64(value)
	}
	header = int64(idLen + sizeLen)
	if _, err := br.Discard(int(header)); err != nil {
		return 0, 0, 0, false, err
	}
	return id, header, size, true, nil
}

func (p *storedMKVParser) readBody(size, limit int64, what string) ([]byte, error) {
	if size < 0 || size > limit {
		return nil, fmt.Errorf("%w: stored track %s is %d bytes", ErrBlockTooLarge, what, size)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(p.br, body); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("%w: stored track is cut short in %s", ErrUnknownPicture, what)
		}
		return nil, err
	}
	return body, nil
}

func (p *storedMKVParser) skip(size int64, what string) error {
	if size < 0 {
		return fmt.Errorf("%w: stored track %s has unknown size", ErrUnknownPicture, what)
	}
	if _, err := io.CopyN(io.Discard, p.br, size); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%w: stored track is cut short in %s", ErrUnknownPicture, what)
		}
		return err
	}
	return nil
}

// storedClusterChildLimit bounds one SimpleBlock or BlockGroup element lookup while streaming.
const storedClusterChildLimit = mkvMaxBlockBytes + (64 << 10)

func (p *storedMKVParser) parse() (ImageTrack, []ImagePacket, error) {
	id, header, size, ok, err := readMKVElementHeader(p.br)
	if err != nil {
		return ImageTrack{}, nil, err
	}
	if !ok || id != ebmlHeader || size < 0 || header+size > maxStoredTrackBytes {
		return ImageTrack{}, nil, fmt.Errorf("%w: stored track lacks EBML header", ErrUnknownPicture)
	}
	if err := p.skip(size, "EBML header"); err != nil {
		return ImageTrack{}, nil, err
	}
	id, _, segSize, ok, err := readMKVElementHeader(p.br)
	if err != nil {
		return ImageTrack{}, nil, err
	}
	if !ok || id != mkvSegment {
		return ImageTrack{}, nil, fmt.Errorf("%w: stored track lacks Segment", ErrUnknownPicture)
	}

	remaining := segSize
	for remaining != 0 {
		if p.ctx != nil && p.ctx.Err() != nil {
			return ImageTrack{}, nil, p.ctx.Err()
		}
		id, header, size, ok, err := readMKVElementHeader(p.br)
		if err != nil {
			return ImageTrack{}, nil, err
		}
		if remaining > 0 {
			if !ok || header > remaining {
				return ImageTrack{}, nil, fmt.Errorf("%w: stored track Segment is cut short", ErrUnknownPicture)
			}
			remaining -= header
		}
		if !ok {
			break
		}
		if size < 0 {
			if id != mkvCluster || remaining > 0 {
				return ImageTrack{}, nil, fmt.Errorf("%w: stored track Segment child has unknown size", ErrUnknownPicture)
			}
			if err := p.parseCluster(0, true); err != nil {
				return ImageTrack{}, nil, err
			}
			continue
		}
		if remaining > 0 && size > remaining {
			return ImageTrack{}, nil, fmt.Errorf("%w: stored track Segment is cut short", ErrUnknownPicture)
		}
		switch id {
		case mkvInfo:
			body, err := p.readBody(size, maxStoredTrackBytes, "Info")
			if err != nil {
				return ImageTrack{}, nil, err
			}
			ebmlChildren(body, func(cid uint32, val []byte) {
				if cid == mkvTimecodeUnit {
					if u := int64(ebmlUint(val)); u > 0 {
						p.unit = u
					}
				}
			})
		case mkvTracks:
			body, err := p.readBody(size, maxStoredTrackBytes, "Tracks")
			if err != nil {
				return ImageTrack{}, nil, err
			}
			p.parseTracks(body)
		case mkvCluster:
			if err := p.parseCluster(size, false); err != nil {
				return ImageTrack{}, nil, err
			}
		default:
			if err := p.skip(size, "Segment child"); err != nil {
				return ImageTrack{}, nil, err
			}
		}
		if remaining > 0 {
			remaining -= size
		}
	}
	if p.track.Codec == "" {
		return ImageTrack{}, nil, fmt.Errorf("%w: no image subtitle track found in stored file", ErrUnknownPicture)
	}
	p.track.Unit = p.unit / 100
	return p.track, p.packets, nil
}

func (p *storedMKVParser) parseTracks(body []byte) {
	ebmlChildren(body, func(cid uint32, entry []byte) {
		if cid != mkvTrackEntry || p.trackNum != 0 {
			return
		}
		var number, kind uint64
		var codec string
		cand := ImageTrack{Unit: p.unit / 100}
		supported := true
		ebmlChildren(entry, func(tid uint32, val []byte) {
			switch tid {
			case mkvTrackNumber:
				number = ebmlUint(val)
			case mkvTrackType:
				kind = ebmlUint(val)
			case mkvTrackCodec:
				codec = imageCodecs[string(val)]
			case mkvCodecPrivate:
				if len(val) <= maxCodecPrivateBytes {
					cand.CodecPrivate = bytes.Clone(val)
				}
			case mkvFlagForced:
				cand.FlagForced = ebmlUint(val) != 0
			case mkvEncodings:
				supported = cand.compression(val)
			}
		})
		if kind == mkvSubtitleTrack && codec != "" && supported {
			cand.Codec = codec
			p.track = cand
			p.trackNum = number
		}
	})
}

func isTopLevelElement(id uint32) bool {
	switch id {
	case mkvCluster, mkvInfo, mkvTracks, mkvCues, mkvSeekHead,
		0x1254C367, // Tags
		0x1043A770, // Chapters
		0x1941A469: // Attachments
		return true
	}
	return false
}

// atTopLevelElement reports whether the next bytes begin a Segment child, which ends
// an unknown-size Cluster; EOF also ends one.
func atTopLevelElement(br *bufio.Reader) (bool, error) {
	first, err := br.Peek(1)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		return false, err
	}
	idLen := 1
	for mask := byte(0x80); idLen <= 4 && first[0]&mask == 0; mask >>= 1 {
		idLen++
	}
	if idLen > 4 {
		return false, nil
	}
	head, err := br.Peek(idLen)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return true, nil
		}
		return false, err
	}
	var id uint32
	for _, c := range head[:idLen] {
		id = id<<8 | uint32(c)
	}
	return isTopLevelElement(id), nil
}

func (p *storedMKVParser) parseCluster(size int64, unknown bool) error {
	remaining := size
	clusterTime := int64(0)
	for unknown || remaining > 0 {
		if unknown {
			boundary, err := atTopLevelElement(p.br)
			if err != nil {
				return err
			}
			if boundary {
				return nil
			}
		}
		id, header, childSize, ok, err := readMKVElementHeader(p.br)
		if err != nil {
			return err
		}
		if !ok {
			if unknown {
				return nil
			}
			return fmt.Errorf("%w: stored track Cluster is cut short", ErrUnknownPicture)
		}
		if !unknown {
			if header > remaining {
				return fmt.Errorf("%w: stored track Cluster is cut short", ErrUnknownPicture)
			}
			remaining -= header
		}
		if childSize < 0 {
			return fmt.Errorf("%w: stored track Cluster child has unknown size", ErrUnknownPicture)
		}
		if !unknown && childSize > remaining {
			return fmt.Errorf("%w: stored track Cluster is cut short", ErrUnknownPicture)
		}
		finish := func() {
			if !unknown {
				remaining -= childSize
			}
		}
		switch id {
		case mkvClusterTimestamp:
			body, err := p.readBody(childSize, 8, "Cluster Timestamp")
			if err != nil {
				return err
			}
			clusterTime = int64(ebmlUint(body))
			finish()
		case mkvSimpleBlock:
			if p.trackNum == 0 {
				if err := p.skip(childSize, "SimpleBlock"); err != nil {
					return err
				}
				finish()
				continue
			}
			body, err := p.readBody(childSize, storedClusterChildLimit, "SimpleBlock")
			if err != nil {
				return err
			}
			pkt, match, err := parseClusterBlock(p.track, p.trackNum, clusterTime, body, -1, &p.budget)
			if err != nil {
				return err
			}
			if match {
				p.packets = append(p.packets, pkt)
			}
			finish()
		case mkvBlockGroup:
			if p.trackNum == 0 {
				if err := p.skip(childSize, "BlockGroup"); err != nil {
					return err
				}
				finish()
				continue
			}
			body, err := p.readBody(childSize, storedClusterChildLimit, "BlockGroup")
			if err != nil {
				return err
			}
			var blk []byte
			durTicks := int64(-1)
			ebmlChildren(body, func(gid uint32, gbody []byte) {
				switch gid {
				case mkvBlock:
					if blk == nil {
						blk = gbody
					}
				case mkvBlockDuration:
					durTicks = int64(ebmlUint(gbody)) * p.track.Unit
				}
			})
			if blk != nil {
				pkt, match, err := parseClusterBlock(p.track, p.trackNum, clusterTime, blk, durTicks, &p.budget)
				if err != nil {
					return err
				}
				if match {
					p.packets = append(p.packets, pkt)
				}
			}
			finish()
		default:
			if err := p.skip(childSize, "Cluster child"); err != nil {
				return err
			}
			finish()
		}
	}
	return nil
}

func parseClusterBlock(track ImageTrack, wantTrack uint64, clusterTime int64, block []byte, durTicks int64, budget *windowReadBudget) (ImagePacket, bool, error) {
	numLen := 1
	for mask := byte(0x80); numLen <= 8 && len(block) > 0 && block[0]&mask == 0; mask >>= 1 {
		numLen++
	}
	if numLen > 8 || len(block) < numLen+3 {
		return ImagePacket{}, false, nil
	}
	trackID := uint64(block[0] & (0xFF >> numLen))
	for _, b := range block[1:numLen] {
		trackID = trackID<<8 | uint64(b)
	}
	if trackID != wantTrack {
		return ImagePacket{}, false, nil
	}
	if block[numLen+2]&0x06 != 0 {
		return ImagePacket{}, false, fmt.Errorf("%w: laced subtitle block", ErrUnknownPicture)
	}
	relTime := int64(int16(binary.BigEndian.Uint16(block[numLen : numLen+2])))
	absTime := clusterTime + relTime
	if track.Unit <= 0 || absTime > math.MaxInt64/track.Unit || absTime < math.MinInt64/track.Unit {
		return ImagePacket{}, false, fmt.Errorf("%w: timestamp overflow", ErrUnknownPicture)
	}
	data, err := budget.restore(track, block[numLen+3:])
	if err != nil {
		return ImagePacket{}, false, err
	}
	durMs := int64(-1)
	if durTicks >= 0 {
		durMs = ticksToMs(durTicks)
	}
	return ImagePacket{
		PtsMs:      ticksToMs(absTime * track.Unit),
		DurationMs: durMs,
		Data:       data,
	}, true, nil
}

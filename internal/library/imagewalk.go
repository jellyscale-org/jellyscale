package library

import (
	"context"
	"errors"
	"fmt"
	"math"

	"jellyscale/internal/store"
)

const (
	// walkBatch is how many cue points a walk reads before it hands their
	// packets on. Four blocks of at most 4 MiB, as they lie and as they restore,
	// hold 32 MiB: what a 100 MiB worker slot leaves for packets (see
	// subtitles.MaxWindowDecodedBytes). Real display sets are tens of kilobytes.
	walkBatch = 4
	// walkHeaderLen is how much of a cluster a walk reads at a time: its header,
	// a CRC-32 and the Timestamp it opens with, up to 12, 6 and 10 bytes. A Void
	// or two before the Timestamp may be longer than that, and are read past
	// (see readClusterTimes).
	walkHeaderLen = 32
	// walkHead is how much of the file's start a walk reads for its Segment.
	walkHead = 256
)

// ErrDamagedTrack says the cue points of a track do not lead to its packets:
// the file is cut short, or damaged, or not the file its index describes. Reading
// it again does not change that.
var ErrDamagedTrack = errors.New("the cue points of the image track do not lead to its packets")

func damagedTrack(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrDamagedTrack, fmt.Sprintf(format, args...))
}

// WalkStats is what a walk read from the store.
type WalkStats struct {
	Points int   // Cue points whose packet was handed on.
	Reads  int   // Ranges asked of the store.
	Bytes  int64 // Bytes those held.
}

// WalkImagePackets hands visit every packet of the track in the order of its
// cue points, a few at a time, by ranged reads pinned to the file's version. Its
// walk is checked: the Segment must not declare more bytes than the file holds,
// and each cue point must lead to a block of the track that is not laced, at the
// time the point says, whose payload restores. Anything else is ErrDamagedTrack,
// and visit is not called for the packet of a point that failed. The track must
// say where its blocks lie (HasRelativePos); a packet is not kept past visit.
func (t ImageTrack) WalkImagePackets(ctx context.Context, s store.Store, object store.Object, visit func(ImagePacket) error) (WalkStats, error) {
	var stats WalkStats
	if !t.HasRelativePos || t.whole != nil {
		return stats, fmt.Errorf("%w: the track does not say where its blocks lie", ErrUnknownPicture)
	}
	if t.stepNs() <= 0 {
		return stats, damagedTrack("the track does not say how long a step of its time is")
	}
	if err := checkSegment(ctx, s, object, &stats); err != nil {
		return stats, err
	}
	var number uint64 // The track's number, which its first block names and the others must.
	for from := 0; from < len(t.Points); from += walkBatch {
		points := t.Points[from:min(from+walkBatch, len(t.Points))]
		budget := newWindowReadBudget()
		packets, err := t.readPoints(ctx, s, object, points, &budget, walkHeaderLen)
		if err == nil {
			err = readClusterTimes(ctx, s, object, packets, &budget)
		}
		stats.Reads += budget.reads
		stats.Bytes += mkvMaxWindowReadBytes - budget.readRemaining
		if errors.Is(err, ErrUnknownPicture) || errors.Is(err, ErrBlockTooLarge) {
			err = fmt.Errorf("%w: %w", ErrDamagedTrack, err)
		}
		if err != nil {
			return stats, err
		}
		for i, packet := range packets {
			if from == 0 && i == 0 {
				number = packet.blockTrack
			}
			if err := t.checkPacket(packet, points[i][0], number); err != nil {
				return stats, err
			}
			stats.Points++
			if err := visit(packet); err != nil {
				return stats, err
			}
		}
	}
	return stats, nil
}

// stepNs is the length of a timestamp step in nanoseconds: exact where the track
// says so, and otherwise its Unit of 100 ns, as tracks were stored before Scale.
func (t ImageTrack) stepNs() int64 {
	if t.Scale > 0 {
		return t.Scale
	}
	return t.Unit * 100
}

// checkPacket compares what a block says of itself with the cue point that led
// to it. Times agree to the millisecond, which every muxer writes them to, and
// are counted to the nanosecond until then: the cue point's ticks are cut from
// the same count.
func (t ImageTrack) checkPacket(packet ImagePacket, cueTicks int64, track uint64) error {
	if packet.blockTrack != track {
		return damagedTrack("the block at %d ms is of track %d, not %d", packet.PtsMs, packet.blockTrack, track)
	}
	if packet.clusterSteps < 0 {
		return damagedTrack("the cluster of the block at %d ms does not begin with a Timestamp", packet.PtsMs)
	}
	steps, step := packet.clusterSteps+packet.relSteps, t.stepNs()
	if steps > math.MaxInt64/step || steps < math.MinInt64/step {
		return damagedTrack("the block at %d ms has a time that does not fit", packet.PtsMs)
	}
	if blockMs := ticksToMs(steps * step / 100); blockMs != ticksToMs(cueTicks) {
		return damagedTrack("the cue point at %d ms leads to a block at %d ms", ticksToMs(cueTicks), blockMs)
	}
	return nil
}

// CheckSegment is the walk's check of the Segment, for a read of the whole film,
// which would give the track as far as the file goes and not say it was cut.
func CheckSegment(ctx context.Context, s store.Store, object store.Object) error {
	return checkSegment(ctx, s, object, &WalkStats{})
}

// checkSegment refuses a file that holds fewer bytes than its Segment declares:
// a file cut short, whose head still describes the whole. A Segment that ends
// before the file does (a byte or two is common) leaves bytes nothing reads, and
// one of unknown size has nothing to compare.
func checkSegment(ctx context.Context, s store.Store, object store.Object, stats *WalkStats) error {
	budget := newWindowReadBudget()
	head, err := budget.read(ctx, s, object, []store.ByteRange{{From: 0, Length: min(walkHead, object.Size)}})
	stats.Reads += budget.reads
	stats.Bytes += mkvMaxWindowReadBytes - budget.readRemaining
	if err != nil {
		return err
	}
	if len(head) == 0 {
		return damagedTrack("the file is empty")
	}
	data := head[0].data
	id, header, size, ok := ebml(data)
	if !ok || id != ebmlHeader || size < 0 || header+size >= int64(len(data)) {
		return damagedTrack("the file does not start with an EBML header")
	}
	at := header + size
	id, header, size, ok = ebml(data[at:])
	if !ok || id != mkvSegment {
		return damagedTrack("no Segment follows the EBML header")
	}
	if size >= 0 && at+header+size > object.Size {
		return damagedTrack("the Segment declares %d bytes after its header and the file holds %d", size, object.Size-at-header)
	}
	return nil
}

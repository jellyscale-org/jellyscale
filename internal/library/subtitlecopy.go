package library

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"jellyscale/internal/store"
)

// A Matroska film's Cues point at each block of its subtitle tracks, so those
// blocks and the film's headers make a small file that ffmpeg reads, for those
// tracks, as it reads the film. An index may leave blocks out, which nothing in
// it shows. Only the frame count in a track's statistics tags (mkvmerge writes
// it) can, so without one, or where it disagrees with what was read, the film is
// read whole.

// ErrIndexNotEnough says the film's index can't be shown to lead to every block
// of the tracks, or leads there at too little gain: the film is read whole.
var ErrIndexNotEnough = errors.New("the film's index is not enough to read its subtitle tracks")

const (
	mkvTrackUID    = 0x73C5
	mkvTag         = 0x7373
	mkvTagTargets  = 0x63C0
	mkvTagTrackUID = 0x63C5
	mkvSimpleTag   = 0x67C8
	mkvTagName     = 0x45A3
	mkvTagString   = 0x4487

	mkvAudioTrack = 2

	// copyBatch is how many blocks are read before they are written out, which
	// is what of them is held at once.
	copyBatch = 64
	// copyGain is how many times the film must be the size of what reading it by
	// its index takes: below that, one read through is as good as many small ones.
	copyGain = 4
)

// subtitleTrack is a track being copied: what its statistics tag says it holds
// (-1 for nothing usable), and what has been read of it.
type subtitleTrack struct {
	uid          uint64
	frames, read int64
	blocks       int64 // Positions the Cues list.
}

// cuedBlock is one position the Cues list, and the cue's time in timestamp steps.
type cuedBlock struct {
	cluster, relative, time int64
	track                   uint64
}

// CopySubtitleTracks writes to w a Matroska file with the film's headers and the
// blocks of the subtitle tracks at streams (ffmpeg's stream indexes), and no
// others, by ranged reads pinned to the file's version. It is ErrIndexNotEnough
// unless each track's blocks are shown to be all of them; any other error is the
// store's. What was written is then of no use.
func CopySubtitleTracks(ctx context.Context, s store.Store, object store.Object, streams []int, w io.Writer) error {
	err := copySubtitleTracks(ctx, s, object, streams, w)
	if err == nil || storeFault(err) || ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("%w: %w", ErrIndexNotEnough, err)
}

func copySubtitleTracks(ctx context.Context, s store.Store, object store.Object, streams []int, w io.Writer) error {
	// A file cut short keeps a head and perhaps an index that describe the whole.
	if err := CheckSegment(ctx, s, object); err != nil {
		return err
	}
	file := &indexFile{ctx: ctx, store: s, key: object.Key, size: object.Size, version: object.ETag}
	if err := file.readHead(); err != nil {
		return err
	}
	_, header, size, _ := ebml(file.head) // CheckSegment saw both headers.
	start := file.head[:header+size]
	_, segmentHeader, _, _ := ebml(file.head[header+size:])
	base := header + size + segmentHeader
	places, err := file.headerPlaces(base)
	if err != nil {
		return err
	}

	// An unknown size for the Segment: what follows is written as it is read.
	out := slices.Concat(start, []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF})
	unit := int64(1_000_000) // Nanoseconds per timestamp step, by default.
	var tracks, cues []byte
	var tags [][]byte
	headers := 0
	for _, at := range slices.Sorted(maps.Keys(places)) {
		whole, body, err := file.whole(at)
		if err != nil {
			return err
		}
		if headers += len(whole); headers > maxIndexBytes {
			return errors.New("the film's headers and index are over 64 MiB")
		}
		switch places[at] {
		case mkvSeekHead: // It names places in the film, not in the copy.
			continue
		case mkvCues:
			cues = body
			continue
		case mkvInfo:
			ebmlChildren(body, func(id uint32, value []byte) {
				if id == mkvTimecodeUnit {
					unit = int64(ebmlUint(value))
				}
			})
		case mkvTracks:
			tracks = body
		case mkvTags:
			tags = append(tags, body)
		}
		out = append(out, whole...)
	}
	if tracks == nil || cues == nil || unit <= 0 {
		return errors.New("no Tracks, no Cues or no timestamp step")
	}
	wanted, err := wantedTracks(tracks, streams)
	if err != nil {
		return err
	}
	readFrameCounts(tags, wanted)
	blocks, err := cuedBlocks(cues, unit, base, object.Size, wanted)
	if err != nil {
		return err
	}
	if _, err := w.Write(out); err != nil {
		return err
	}
	last := int64(-1)
	for batch := range slices.Chunk(blocks, copyBatch) {
		if last, err = copyBlocks(ctx, s, object, batch, unit, wanted, last, w); err != nil {
			return err
		}
	}
	for number, track := range wanted {
		if track.read != track.frames {
			return fmt.Errorf("the index leads to %d of the %d frames of track %d", track.read, track.frames, number)
		}
	}
	return nil
}

// headerPlaces are the offsets of the film's Info, Tracks, Chapters, Tags, Cues
// and SeekHeads: those before the first cluster and those any SeekHead names.
func (f *indexFile) headerPlaces(base int64) (map[int64]uint32, error) {
	places := map[int64]uint32{}
	var seekHeads []int64
	add := func(at int64, id uint32) {
		switch id {
		case mkvSeekHead, mkvInfo, mkvTracks, mkvChapters, mkvTags, mkvCues:
			if _, seen := places[at]; !seen {
				places[at] = id
				if id == mkvSeekHead {
					seekHeads = append(seekHeads, at)
				}
			}
		}
	}
	for at, walked := base, 0; at < f.size && walked < maxTopElements; walked++ {
		prefix, err := f.at(at, maxClusterHeaderLen)
		if err != nil {
			return nil, err
		}
		id, header, size, ok := ebml(prefix)
		if !ok || size < 0 || id == mkvCluster {
			break
		}
		add(at, id)
		at += header + size
	}
	for next := 0; next < len(seekHeads) && len(places) < maxTopElements; next++ {
		_, body, err := f.whole(seekHeads[next])
		if err != nil {
			return nil, err
		}
		for _, named := range seekTargets(body) {
			if named.position < uint64(f.size-base) {
				add(base+int64(named.position), named.id)
			}
		}
	}
	return places, nil
}

// whole reads the element at off: all of it, and its body.
func (f *indexFile) whole(off int64) (whole, body []byte, err error) {
	prefix, err := f.at(off, maxClusterHeaderLen)
	if err != nil {
		return nil, nil, err
	}
	_, header, size, ok := ebml(prefix)
	if !ok || size < 0 || size > f.size-off-header {
		return nil, nil, noIndex("an element header is not valid")
	}
	whole, err = f.at(off, header+size)
	if err != nil {
		return nil, nil, err
	}
	return whole, whole[header:], nil
}

// wantedTracks are the tracks at streams, by track number. ffmpeg numbers a
// film's streams by the place of their TrackEntry, and leaves out kinds other
// than these and an entry with no codec, so a film with one of those is not
// taken.
func wantedTracks(tracks []byte, streams []int) (map[uint64]*subtitleTrack, error) {
	wanted := map[uint64]*subtitleTrack{}
	index, other := 0, false
	ebmlChildren(tracks, func(id uint32, entry []byte) {
		if id != mkvTrackEntry {
			return
		}
		var number, uid, kind uint64
		codec := false
		ebmlChildren(entry, func(id uint32, value []byte) {
			switch id {
			case mkvTrackNumber:
				number = ebmlUint(value)
			case mkvTrackUID:
				uid = ebmlUint(value)
			case mkvTrackType:
				kind = ebmlUint(value)
			case mkvTrackCodec:
				codec = len(value) > 0
			}
		})
		other = other || !codec || (kind != mkvVideoTrack && kind != mkvAudioTrack && kind != mkvSubtitleTrack)
		if kind == mkvSubtitleTrack && slices.Contains(streams, index) {
			wanted[number] = &subtitleTrack{uid: uid, frames: -1}
		}
		index++
	})
	if other || len(wanted) != len(streams) {
		return nil, errors.New("the Tracks don't match the film's streams")
	}
	return wanted, nil
}

// readFrameCounts takes each track's NUMBER_OF_FRAMES statistic from the Tags,
// whatever language suffix its name has. Counts that disagree leave none.
func readFrameCounts(tags [][]byte, wanted map[uint64]*subtitleTrack) {
	for _, element := range tags {
		ebmlChildren(element, func(id uint32, tag []byte) {
			if id != mkvTag {
				return
			}
			var uids []uint64
			frames := int64(-1)
			ebmlChildren(tag, func(id uint32, value []byte) {
				switch id {
				case mkvTagTargets:
					ebmlChildren(value, func(id uint32, value []byte) {
						if id == mkvTagTrackUID {
							uids = append(uids, ebmlUint(value))
						}
					})
				case mkvSimpleTag:
					var name, text string
					ebmlChildren(value, func(id uint32, value []byte) {
						switch id {
						case mkvTagName:
							name = strings.TrimRight(string(value), "\x00")
						case mkvTagString:
							text = strings.TrimRight(string(value), "\x00")
						}
					})
					if name, _, _ = strings.Cut(name, "-"); strings.EqualFold(name, "NUMBER_OF_FRAMES") {
						if n, err := strconv.ParseInt(text, 10, 64); err == nil {
							frames = n
						}
					}
				}
			})
			for _, track := range wanted {
				if frames >= 0 && slices.Contains(uids, track.uid) {
					if track.frames >= 0 && track.frames != frames {
						frames = math.MaxInt64 // No read comes to this.
					}
					track.frames = frames
				}
			}
		})
	}
}

// cuedBlocks are the positions of the wanted tracks' blocks, in file order, once
// they can be all of them and are worth reading one by one.
func cuedBlocks(cues []byte, unit, base, size int64, wanted map[uint64]*subtitleTrack) ([]cuedBlock, error) {
	for number, track := range wanted {
		if track.frames < 0 {
			return nil, fmt.Errorf("track %d has no frame statistic", number)
		}
	}
	var blocks []cuedBlock
	var unusable error
	most := size / (copyGain * mkvInitialBlockWindow)
	eachCuePosition(cues, unit, func(time, number, cluster, relative uint64, hasRelative bool) {
		track, ok := wanted[number]
		switch {
		case !ok || unusable != nil:
		case !hasRelative || int64(cluster) >= size-base || int64(relative) >= size:
			unusable = fmt.Errorf("a cue point of track %d does not say where its block lies", number)
		case int64(len(blocks)) >= most:
			unusable = errors.New("reading the blocks one by one would gain too little on reading the film")
		default:
			track.blocks++
			blocks = append(blocks, cuedBlock{cluster: base + int64(cluster), relative: int64(relative), time: int64(time), track: number})
		}
	})
	if unusable != nil {
		return nil, unusable
	}
	// A track with frames and no cue point at all is not worth one read of the
	// others: the index doesn't list it.
	for number, track := range wanted {
		if track.frames > 0 && track.blocks == 0 {
			return nil, fmt.Errorf("the index lists no block of track %d", number)
		}
	}
	slices.SortFunc(blocks, func(a, b cuedBlock) int {
		return cmp.Or(cmp.Compare(a.cluster, b.cluster), cmp.Compare(a.relative, b.relative))
	})
	return blocks, nil
}

// copyBlocks reads the batch and writes each block in a cluster of its own, with
// its film cluster's time. last is where the block written before lies, as two
// cue points may lead to one block; it returns the new one. Each block is
// checked to be of the cue point's track and time, and counted.
func copyBlocks(ctx context.Context, s store.Store, object store.Object, batch []cuedBlock, unit int64, wanted map[uint64]*subtitleTrack, last int64, w io.Writer) (int64, error) {
	budget := newWindowReadBudget()
	var want []store.ByteRange
	for _, b := range batch {
		want = append(want, store.ByteRange{From: b.cluster, Length: min(walkHeaderLen, object.Size-b.cluster)})
		// A cluster's header is 5 to 12 bytes, as in readPoints.
		if from := b.cluster + 5 + b.relative; from < object.Size {
			want = append(want, store.ByteRange{From: from, Length: min(object.Size-from, 7+mkvInitialBlockWindow)})
		}
	}
	pass1, err := budget.read(ctx, s, object, want)
	if err != nil {
		return 0, err
	}
	locs := make([]locatedBlock, len(batch))
	times := make([]ImagePacket, len(batch)) // For each cluster's time.
	var more []store.ByteRange
	for i, b := range batch {
		head := availableFromRanges(pass1, b.cluster)
		id, header, _, ok := ebml(head)
		if !ok || id != mkvCluster {
			return 0, fmt.Errorf("no cluster at %d", b.cluster)
		}
		if locs[i], err = locateBlock(pass1, 0, b.cluster+header+b.relative, object.Size); err != nil {
			return 0, err
		}
		steps, resume := clusterSteps(head, header)
		if resume > 0 {
			resume += b.cluster
		}
		times[i] = ImagePacket{clusterSteps: steps, clusterResume: resume}
		if have := int64(len(availableFromRanges(pass1, locs[i].at))); have < locs[i].needEnd-locs[i].at {
			more = append(more, store.ByteRange{From: locs[i].at + have, Length: locs[i].needEnd - locs[i].at - have})
		}
	}
	pass2, err := budget.read(ctx, s, object, more)
	if err != nil {
		return 0, err
	}
	if err := readClusterTimes(ctx, s, object, times, &budget); err != nil {
		return 0, err
	}
	for i, b := range batch {
		raw, err := locs[i].bytes(pass1, pass2)
		if err != nil {
			return 0, err
		}
		element, block, at, ok := blockElement(raw)
		if !ok {
			return 0, fmt.Errorf("no block at %d", locs[i].at)
		}
		number, relative, flags, frame, ok := blockFields(block)
		steps := times[i].clusterSteps
		if !ok || number != b.track || steps < 0 || steps > math.MaxInt64/unit/2 ||
			ticksToMs((steps+relative)*unit/100) != ticksToMs(b.time*unit/100) {
			return 0, fmt.Errorf("the cue point at %d does not lead to its block", locs[i].at)
		}
		if at += locs[i].at; at == last {
			continue
		}
		last = at
		frames := int64(1)
		if flags&mkvLacing != 0 {
			if len(frame) == 0 {
				return 0, fmt.Errorf("a laced block at %d is empty", at)
			}
			frames += int64(frame[0])
		}
		wanted[number].read += frames
		timestamp := appendElement(nil, mkvClusterTimestamp, binary.BigEndian.AppendUint64(nil, uint64(steps)))
		if _, err := w.Write(appendElement(nil, mkvCluster, append(timestamp, element...))); err != nil {
			return 0, err
		}
	}
	return last, nil
}

// blockElement takes what lies at a cue's position: the element to copy, its
// Block, and where that Block is from the position. A position at the Block
// inside its group is given a group again, with what followed the Block in it.
func blockElement(raw []byte) (element, block []byte, at int64, ok bool) {
	id, header, size, ok := ebml(raw)
	if !ok || size < 0 || header+size > int64(len(raw)) {
		return nil, nil, 0, false
	}
	element, body := raw[:header+size], raw[header:header+size]
	switch id {
	case mkvSimpleBlock:
		return element, body, 0, true
	case mkvBlockGroup:
		for off := int64(0); off < size; {
			child, childHeader, childSize, ok := ebml(body[off:])
			if !ok || childSize < 0 || off+childHeader+childSize > size {
				break
			}
			if child == mkvBlock {
				return element, body[off+childHeader : off+childHeader+childSize], header + off, true
			}
			off += childHeader + childSize
		}
	case mkvBlock:
		end := header + size
		for end < int64(len(raw)) {
			child, childHeader, childSize, ok := ebml(raw[end:])
			if !ok || childSize < 0 || !isBlockGroupChild(child) || end+childHeader+childSize > int64(len(raw)) {
				break
			}
			end += childHeader + childSize
		}
		return appendElement(nil, mkvBlockGroup, raw[:end]), body, 0, true
	}
	return nil, nil, 0, false
}

// appendElement appends an EBML element, its size written in 8 bytes.
func appendElement(to []byte, id uint32, body []byte) []byte {
	for shift := 24; shift >= 0; shift -= 8 {
		if id>>shift != 0 {
			to = append(to, byte(id>>shift))
		}
	}
	to = binary.BigEndian.AppendUint64(to, 1<<56|uint64(len(body)))
	return append(to, body...)
}

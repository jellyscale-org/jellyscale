package library

import (
	"context"
	"encoding/binary"
	"hash"
	"maps"
	"slices"
)

const (
	mkvDocType         = 0x4282
	mkvChapters        = 0x1043A770
	mkvTags            = 0x1254C367
	mkvAttachments     = 0x1941A469
	mkvAttachedFile    = 0x61A7
	mkvFileDescription = 0x467E
	mkvFileName        = 0x466E
	mkvFileMediaType   = 0x4660
	mkvFileData        = 0x465C
	mkvFileUID         = 0x46AE

	// attachmentWindow is the most one read of the attachments asks for. Reads
	// jump over data that runs past it, so requests follow the element's size
	// and not the number of attachments.
	attachmentWindow = 8 << 20
	// maxTopElements bounds the elements of a segment, or the top-level boxes of
	// an MP4, that are walked.
	maxTopElements  = 1_024
	topElementLimit = "top-level elements"
)

// described says which top-level elements ffmpeg takes a film's description
// from, and which lead to them.
func described(id uint32) bool {
	switch id {
	case mkvSeekHead, mkvInfo, mkvTracks, mkvChapters, mkvTags, mkvAttachments:
		return true
	}
	return false
}

// segment is a Matroska file's segment: where its children are placed from, and
// where it ends.
type segment struct{ base, end int64 }

// header reads the element header at offset, which must end by end. The body
// of an element of unknown length is not walked.
func (film *Film) header(ctx context.Context, offset, end int64) (id uint32, header, size int64, err error) {
	prefix, err := film.index.at(ctx, offset, min(maxClusterHeaderLen, end-offset))
	if err != nil {
		return 0, 0, 0, err
	}
	id, header, size, ok := ebml(prefix)
	if !ok {
		return 0, 0, 0, errUndescribed
	}
	return id, header, size, nil
}

// whole reads the element at offset, its header included.
func (film *Film) whole(ctx context.Context, offset, end int64) (id uint32, element, body []byte, err error) {
	id, header, size, err := film.header(ctx, offset, end)
	if err != nil {
		return 0, nil, nil, err
	}
	if size < 0 || size > end-offset-header {
		return 0, nil, nil, errUndescribed
	}
	element, err = film.index.at(ctx, offset, header+size)
	if err != nil {
		return 0, nil, nil, err
	}
	return id, element, element[header:], nil
}

// hashMatroska adds the DocType, every Info, Tracks, Chapters and Tags element
// and the description of every attachment, in file order: those before the
// first cluster and those any SeekHead names.
// shortcut: an element after the clusters that no SeekHead names is not seen.
// ffprobe reaches one only in a file short enough to be read through; walk the
// clusters if a muxer is found that writes one.
func (film *Film) hashMatroska(ctx context.Context, into hash.Hash) error {
	within, err := film.openSegment(ctx, into)
	if err != nil {
		return err
	}
	places, seekHeads, err := film.walkSegment(ctx, within)
	if err != nil {
		return err
	}
	if err := film.followSeekHeads(ctx, within, places, seekHeads); err != nil {
		return err
	}
	offsets := slices.Sorted(maps.Keys(places))
	if err := film.index.canReach(offsets); err != nil {
		return err
	}
	hasTracks := false
	for _, offset := range offsets {
		id := places[offset]
		hasTracks = hasTracks || id == mkvTracks
		if err := film.hashElement(ctx, into, within, offset, id); err != nil {
			return err
		}
	}
	if !hasTracks {
		return errUndescribed
	}
	return nil
}

// docType reads the EBML header: what it says the file is, and where it ends.
func (film *Film) docType(ctx context.Context) (docType string, end int64, err error) {
	id, element, body, err := film.whole(ctx, 0, film.object.Size)
	if err != nil {
		return "", 0, err
	}
	if id != ebmlHeader {
		return "", 0, errUndescribed
	}
	ebmlChildren(body, func(child uint32, value []byte) {
		if child == mkvDocType {
			docType = string(value)
		}
	})
	return docType, int64(len(element)), nil
}

func (film *Film) openSegment(ctx context.Context, into hash.Hash) (segment, error) {
	docType, start, err := film.docType(ctx)
	if err != nil {
		return segment{}, err
	}
	if docType != "matroska" && docType != "webm" {
		return segment{}, errUndescribed
	}
	hashPart(into, []byte(docType))
	id, header, size, err := film.header(ctx, start, film.object.Size)
	if err != nil {
		return segment{}, err
	}
	if id != mkvSegment {
		return segment{}, errUndescribed
	}
	within := segment{base: start + header, end: film.object.Size}
	if size >= 0 && size < within.end-within.base {
		within.end = within.base + size
	}
	return within, nil
}

// walkSegment walks the segment's children up to its first cluster.
func (film *Film) walkSegment(ctx context.Context, within segment) (places map[int64]uint32, seekHeads []int64, err error) {
	places = map[int64]uint32{}
	walked := 0
	for offset := within.base; offset < within.end; walked++ {
		id, header, size, err := film.header(ctx, offset, within.end)
		if err != nil {
			return nil, nil, err
		}
		if id == mkvCluster {
			break
		}
		if size < 0 || size > within.end-offset-header {
			return nil, nil, errUndescribed
		}
		if walked >= maxTopElements {
			return nil, nil, &Limit{What: topElementLimit, description: true}
		}
		if described(id) {
			places[offset] = id
		}
		if id == mkvSeekHead {
			seekHeads = append(seekHeads, offset)
		}
		offset += header + size
	}
	return places, seekHeads, nil
}

// followSeekHeads adds what each SeekHead names, those it leads to included.
func (film *Film) followSeekHeads(ctx context.Context, within segment, places map[int64]uint32, seekHeads []int64) error {
	for next := 0; next < len(seekHeads); next++ {
		id, _, body, err := film.whole(ctx, seekHeads[next], within.end)
		if err != nil {
			return err
		}
		if id != mkvSeekHead {
			return errUndescribed
		}
		for _, named := range seekTargets(body) {
			if !described(named.id) {
				continue
			}
			if named.position >= uint64(within.end-within.base) {
				return errUndescribed
			}
			offset := within.base + int64(named.position)
			if _, seen := places[offset]; seen {
				continue
			}
			if len(places) >= maxTopElements {
				return &Limit{What: topElementLimit, description: true}
			}
			places[offset] = named.id
			if named.id == mkvSeekHead {
				seekHeads = append(seekHeads, offset)
			}
		}
	}
	return nil
}

type seekTarget struct {
	id       uint32
	position uint64
}

func seekTargets(seekHead []byte) []seekTarget {
	var targets []seekTarget
	ebmlChildren(seekHead, func(id uint32, entry []byte) {
		if id != mkvSeek {
			return
		}
		var target seekTarget
		ebmlChildren(entry, func(id uint32, value []byte) {
			switch id {
			case mkvSeekID:
				target.id = uint32(ebmlUint(value))
			case mkvSeekPosition:
				target.position = ebmlUint(value)
			}
		})
		targets = append(targets, target)
	})
	return targets
}

// hashElement adds one element of the description. A SeekHead only says where
// things lie, which a harmless rewrite may move.
func (film *Film) hashElement(ctx context.Context, into hash.Hash, within segment, offset int64, wanted uint32) error {
	if wanted == mkvSeekHead {
		return nil
	}
	id, header, size, err := film.header(ctx, offset, within.end)
	if err != nil {
		return err
	}
	if id != wanted || size < 0 || size > within.end-offset-header {
		return errUndescribed
	}
	if id == mkvAttachments {
		hashPart(into, binary.BigEndian.AppendUint32(nil, id))
		attached := &attachments{file: &film.index, end: offset + header + size}
		return attached.hash(ctx, into, offset+header)
	}
	element, err := film.index.at(ctx, offset, header+size)
	if err != nil {
		return err
	}
	hashPart(into, element)
	return nil
}

// attachments walks an Attachments element without holding the whole of it.
type attachments struct {
	file   *boundedFile
	end    int64
	window keptRead
}

func (walk *attachments) at(ctx context.Context, offset, length int64) ([]byte, error) {
	if length > walk.end-offset {
		return nil, errUndescribed
	}
	from := offset - walk.window.from
	if from >= 0 && from+length <= int64(len(walk.window.data)) {
		return walk.window.data[from : from+length], nil
	}
	if held := walk.file.held(offset, length); held != nil {
		return held, nil
	}
	data, err := walk.file.fetch(ctx, offset, max(length, min(attachmentWindow, walk.end-offset)))
	if err != nil {
		return nil, err
	}
	walk.window = keptRead{offset, data}
	return data[:length], nil
}

// child reads the header of the element at offset, which must end by end.
func (walk *attachments) child(ctx context.Context, offset, end int64) (id uint32, body, size int64, err error) {
	prefix, err := walk.at(ctx, offset, min(maxClusterHeaderLen, end-offset))
	if err != nil {
		return 0, 0, 0, err
	}
	id, header, size, ok := ebml(prefix)
	if !ok || size < 0 || size > end-offset-header {
		return 0, 0, 0, errUndescribed
	}
	return id, offset + header, size, nil
}

// hash adds each attachment's name, MIME type, description, UID and data
// length. The data itself is not read for its own sake.
func (walk *attachments) hash(ctx context.Context, into hash.Hash, offset int64) error {
	for offset < walk.end {
		id, body, size, err := walk.child(ctx, offset, walk.end)
		if err != nil {
			return err
		}
		offset = body + size
		if id != mkvAttachedFile {
			continue
		}
		hashPart(into, binary.BigEndian.AppendUint32(nil, id))
		if err := walk.hashFile(ctx, into, body, offset); err != nil {
			return err
		}
	}
	return nil
}

func (walk *attachments) hashFile(ctx context.Context, into hash.Hash, offset, end int64) error {
	for offset < end {
		id, body, size, err := walk.child(ctx, offset, end)
		if err != nil {
			return err
		}
		offset = body + size
		switch id {
		case mkvFileData:
			hashPart(into, binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(nil, id), uint64(size)))
		case mkvFileName, mkvFileMediaType, mkvFileDescription, mkvFileUID:
			value := []byte{}
			if size > 0 {
				if value, err = walk.at(ctx, body, size); err != nil {
					return err
				}
			}
			hashPart(into, binary.BigEndian.AppendUint32(nil, id))
			hashPart(into, value)
		}
	}
	return nil
}

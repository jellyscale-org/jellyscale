package library

import (
	"context"
	"encoding/binary"
	"slices"

	"jellyscale/internal/store"
)

const (
	maxMP4DescriptionBytes = 256 << 20
	maxMP4Tracks           = 1_024
)

type mp4Track struct {
	id      uint32
	handler string
	body    []byte
}

type mp4Description struct {
	moov        []byte // The exact box, header included, for the later fingerprint.
	movieScale  int64
	tracks      []mp4Track
	chapterIDs  []uint32
	nero        chapterSet
	hidden      map[uint32]bool // MP4 track IDs linked as chapter tracks.
	chapterText []*mp4Track
	nameCut     bool // A Nero chapter name was longer than it may be kept.
}

// mp4File reads chapter text, which has bounds of its own.
type mp4File struct {
	store   store.Store
	object  store.Object
	failure *readFailure
}

func (file *mp4File) at(ctx context.Context, offset, length int64) ([]byte, error) {
	if offset < 0 || length < 0 || offset > file.object.Size || length > file.object.Size-offset {
		return nil, errInvalidMP4
	}
	if length > maxMP4DescriptionBytes {
		return nil, &ChapterLimit{What: "bytes"}
	}
	data, err := file.store.ReadRange(ctx, file.object.Key, offset, length, file.object.ETag)
	if err != nil {
		// A read we cancelled ourselves is not why the reading failed.
		if file.failure != nil && ctx.Err() == nil {
			file.failure.record(err)
		}
		return nil, err
	}
	return data, nil
}

func readMP4Description(ctx context.Context, films store.Store, object store.Object, failure *readFailure) (*mp4Description, bool, error) {
	return describeMP4(ctx, &boundedFile{films: films, object: object, failure: failure})
}

// describeMP4 reads only the index needed to find chapter text. Its bytes stay
// with the result so the fingerprint hashes the same moov.
func describeMP4(ctx context.Context, file *boundedFile) (*mp4Description, bool, error) {
	object := file.object
	if object.Size < 8 {
		return nil, false, nil
	}
	offset := int64(0)
	for headers := 0; offset < object.Size; headers++ {
		// A hostile file must not turn top-level box walking into unbounded reads.
		if headers >= maxTopElements {
			return nil, false, &Limit{What: topElementLimit, description: true}
		}
		prefix, err := file.at(ctx, offset, min(16, object.Size-offset))
		if err != nil {
			return nil, false, err
		}
		kind, header, size, ok := box(prefix)
		if !ok {
			return nil, false, nil
		}
		if headers == 0 && !mp4TopLevelKind(kind) {
			return nil, false, nil
		}
		if size == -1 {
			size = object.Size - offset - header
		}
		if size < 0 || header > object.Size-offset || size > object.Size-offset-header {
			return nil, false, errInvalidMP4
		}
		if kind == fourcc("moov") {
			if size > maxMP4DescriptionBytes {
				return nil, true, &ChapterLimit{What: "bytes"}
			}
			whole, err := file.at(ctx, offset, header+size)
			if err != nil {
				return nil, true, err
			}
			// A compressed movie box hides tracks and chapter tables from us; let ffprobe read them.
			if inside(whole[header:], "cmov") != nil {
				return nil, true, errInvalidMP4
			}
			description, err := parseMP4Description(whole[header:])
			if err == nil {
				description.moov = whole
			}
			return description, true, err
		}
		offset += header + size
	}
	return nil, false, nil
}

func mp4TopLevelKind(kind uint32) bool {
	switch kind {
	case fourcc("ftyp"), fourcc("styp"), fourcc("moov"), fourcc("mdat"), fourcc("free"),
		fourcc("wide"), fourcc("skip"), fourcc("uuid"), fourcc("meta"), fourcc("junk"), fourcc("sidx"):
		return true
	default:
		return false
	}
}

func parseMP4Description(moov []byte) (*mp4Description, error) {
	description := &mp4Description{moov: moov, movieScale: timescale(inside(moov, "mvhd"))}
	trackCount := 0
	boxes(moov, func(kind uint32, body []byte) {
		if kind == fourcc("trak") {
			trackCount++
		}
	})
	if trackCount > maxMP4Tracks {
		return nil, &ChapterLimit{What: "tracks"}
	}
	description.tracks = make([]mp4Track, 0, trackCount)
	description.hidden = map[uint32]bool{}
	tooManyReferences := false
	boxes(moov, func(kind uint32, trak []byte) {
		if kind != fourcc("trak") {
			return
		}
		track := mp4Track{id: mp4TrackID(trak), handler: mp4Handler(trak), body: trak}
		description.tracks = append(description.tracks, track)
		boxes(trak, func(kind uint32, body []byte) {
			if kind != fourcc("tref") {
				return
			}
			boxes(body, func(kind uint32, references []byte) {
				if kind != fourcc("chap") || len(description.chapterIDs) >= maxMP4Tracks {
					return
				}
				room := maxMP4Tracks - len(description.chapterIDs)
				if len(references)/4 > room {
					tooManyReferences = true
				}
				for len(references) >= 4 && len(description.chapterIDs) < maxMP4Tracks {
					description.chapterIDs = append(description.chapterIDs, binary.BigEndian.Uint32(references))
					references = references[4:]
				}
			})
		})
	})
	if tooManyReferences {
		return nil, &ChapterLimit{What: "tracks"}
	}
	for _, id := range description.chapterIDs {
		if id != 0 {
			description.hidden[id] = true
		}
		description.addChapterText(id)
	}
	if err := description.readNero(moov, 0); err != nil {
		return nil, err
	}
	return description, nil
}

// addChapterText adds the chapter text track with id, once: several tracks may
// link to it, and its entries count once against the limit.
func (description *mp4Description) addChapterText(id uint32) {
	for index := range description.tracks {
		track := &description.tracks[index]
		if track.id != id {
			continue
		}
		if track.handler != "vide" && !slices.Contains(description.chapterText, track) {
			description.chapterText = append(description.chapterText, track)
		}
		return
	}
}

func mp4TrackID(trak []byte) uint32 {
	header := inside(trak, "tkhd")
	if len(header) < 24 {
		return 0
	}
	if header[0] == 1 {
		return binary.BigEndian.Uint32(header[20:24])
	}
	return binary.BigEndian.Uint32(header[12:16])
}

func mp4Handler(trak []byte) string {
	handler := inside(inside(trak, "mdia"), "hdlr")
	if len(handler) < 12 {
		return ""
	}
	return string(handler[8:12])
}

func (description *mp4Description) readNero(body []byte, depth int) error {
	if depth > 8 {
		return errInvalidMP4
	}
	var firstErr error
	boxes(body, func(kind uint32, child []byte) {
		if firstErr != nil {
			return
		}
		if kind == fourcc("chpl") {
			firstErr = description.addNero(child)
			return
		}
		switch kind {
		case fourcc("udta"):
			firstErr = description.readNero(child, depth+1)
		case fourcc("meta"):
			if len(child) >= 4 {
				firstErr = description.readNero(child[4:], depth+1)
			}
		}
	})
	return firstErr
}

func (description *mp4Description) addNero(body []byte) error {
	if len(body) < 5 {
		return nil
	}
	offset := 5
	if body[0] != 0 {
		if len(body) < 9 {
			return nil
		}
		offset += 4
	}
	count := int(body[offset-1])
	for index := range count {
		if len(body)-offset < 9 {
			return nil
		}
		start := binary.BigEndian.Uint64(body[offset : offset+8])
		length := int(body[offset+8])
		offset += 9
		if length > len(body)-offset {
			return nil
		}
		name, cut := cleanChapterName(string(body[offset : offset+length]))
		description.nameCut = description.nameCut || cut
		offset += length
		if err := description.nero.put(index, namedChapter{startMs: int64(start / 10_000), name: name}); err != nil {
			return err
		}
	}
	return nil
}

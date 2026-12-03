package library

import (
	"context"
	"encoding/binary"
	"maps"
	"unicode/utf16"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

type chapterEntry struct {
	byteRange
	data    []byte
	startMs int64
	id      int
}

// mp4ChapterData keeps the description and entry bytes together for the later
// fingerprint. Reads are in file order; entries are in the file's chapter order.
// nameCut says a chapter name was longer than it may be kept.
type mp4ChapterData struct {
	description *mp4Description
	reads       []chapterRead
	entries     []chapterEntry
	chapters    []media.Chapter
	nameCut     bool
}

func (description *mp4Description) readChapters(ctx context.Context, films store.Store, object store.Object, failure *readFailure) (*mp4ChapterData, error) {
	total := 0
	for _, track := range description.chapterText {
		sizes, err := readMP4SampleSizes(mp4SampleTable(track.body))
		if err != nil {
			return nil, err
		}
		total += sizes.count
		if total > maxChapters {
			return nil, &ChapterLimit{What: "chapters"}
		}
	}

	result := &mp4ChapterData{description: description, entries: []chapterEntry{}}
	var wanted []byteRange
	for _, track := range description.chapterText {
		samples, err := mp4ChapterSamples(track.body, object.Size, description.movieScale)
		if err != nil {
			return nil, err
		}
		for id, indexed := range samples.index {
			if len(result.entries) == maxChapters {
				return nil, &ChapterLimit{What: "chapters"}
			}
			startMs, err := milliseconds(indexed.timestamp, samples.scale)
			if err != nil {
				return nil, err
			}
			entry := chapterEntry{byteRange: samples.ranges[indexed.source].byteRange, startMs: startMs, id: id}
			result.entries = append(result.entries, entry)
			if entry.length > 0 {
				wanted = append(wanted, entry.byteRange)
			}
		}
	}
	planned, err := joinChapterRanges(wanted)
	if err != nil {
		return nil, err
	}
	file := &mp4File{store: films, object: object, failure: failure}
	result.reads, err = readChapterRanges(ctx, planned, func(ctx context.Context, wanted byteRange) ([]byte, error) {
		return file.at(ctx, wanted.start, wanted.length)
	})
	if err != nil {
		return nil, err
	}

	chapters := chapterSet{byID: maps.Clone(description.nero.byID), order: append([]int(nil), description.nero.order...)}
	for index := range result.entries {
		entry := &result.entries[index]
		if entry.length == 0 {
			entry.data = []byte{}
		} else {
			entry.data = entryBytes(result.reads, entry.byteRange)
			if entry.data == nil {
				return nil, errInvalidMP4
			}
		}
		name, cut, valid := mp4ChapterName(entry.data)
		result.nameCut = result.nameCut || cut
		if !valid {
			continue
		}
		if err := chapters.put(entry.id, namedChapter{startMs: entry.startMs, name: name}); err != nil {
			return nil, err
		}
	}
	result.nameCut = result.nameCut || description.nameCut
	result.chapters = chapters.list()
	return result, nil
}

// mp4ChapterName reads one chapter entry's name. cut says a longer name was
// dropped; valid says the entry held a name at all.
func mp4ChapterName(sample []byte) (name string, cut, valid bool) {
	if len(sample) < 2 {
		return "", false, false
	}
	length := int(binary.BigEndian.Uint16(sample))
	if length > len(sample)-2 {
		return "", false, false
	}
	if length == 0 {
		return "", false, true
	}
	if len(sample) < 4 {
		cleaned, cut := cleanChapterName(string(sample[2 : 2+length]))
		return cleaned, cut, true
	}
	marker := binary.BigEndian.Uint16(sample[2:4])
	if marker == 0xfeff || marker == 0xfffe {
		// ffmpeg reads up to length bytes after the mark and stops at a NUL. A
		// length that counts the mark itself reaches two bytes further than the
		// text, so we stop where the entry ends.
		words := make([]uint16, min(length/2, (len(sample)-4)/2))
		for index := range words {
			at := 4 + 2*index
			words[index] = binary.BigEndian.Uint16(sample[at:])
			if marker == 0xfffe {
				words[index] = words[index]<<8 | words[index]>>8
			}
		}
		cleaned, cut := cleanChapterName(string(utf16.Decode(words)))
		return cleaned, cut, true
	}
	cleaned, cut := cleanChapterName(string(sample[2 : 2+length]))
	return cleaned, cut, true
}

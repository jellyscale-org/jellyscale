package library

import (
	"context"
	"encoding/binary"
	"maps"
	"unicode/utf16"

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
type mp4ChapterData struct {
	description *mp4Description
	reads       []chapterRead
	entries     []chapterEntry
	chapters    []map[string]any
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
	file := &mp4File{ctx: ctx, store: films, object: object, failure: failure}
	result.reads, err = readChapterRanges(ctx, planned, func(ctx context.Context, wanted byteRange) ([]byte, error) {
		return file.at(wanted.start, wanted.length)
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
		name, valid := mp4ChapterName(entry.data)
		if !valid {
			continue
		}
		if err := chapters.put(entry.id, namedChapter{startMs: entry.startMs, name: name}); err != nil {
			return nil, err
		}
	}
	result.chapters = chapters.list()
	return result, nil
}

func mp4ChapterName(sample []byte) (string, bool) {
	if len(sample) < 2 {
		return "", false
	}
	length := int(binary.BigEndian.Uint16(sample))
	if length > len(sample)-2 {
		return "", false
	}
	if length == 0 {
		return "", true
	}
	if len(sample) < 4 {
		return cleanChapterName(string(sample[2 : 2+length])), true
	}
	marker := binary.BigEndian.Uint16(sample[2:4])
	if marker == 0xfeff || marker == 0xfffe {
		units := length / 2
		if units > (len(sample)-4)/2 {
			return "", false
		}
		words := make([]uint16, units)
		for index := range words {
			at := 4 + 2*index
			words[index] = binary.BigEndian.Uint16(sample[at:])
			if marker == 0xfffe {
				words[index] = words[index]<<8 | words[index]>>8
			}
		}
		return cleanChapterName(string(utf16.Decode(words))), true
	}
	if length > len(sample)-2 {
		return "", false
	}
	return cleanChapterName(string(sample[2 : 2+length])), true
}

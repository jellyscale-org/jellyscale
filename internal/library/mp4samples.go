package library

import (
	"encoding/binary"
	"math"
)

type mp4SampleSizes struct {
	uniform uint32
	values  []byte
	bits    int
	count   int
}

type mp4SampleRange struct {
	byteRange
}

type indexedSample struct {
	source    int
	timestamp int64
}

type mp4TrackSamples struct {
	ranges []mp4SampleRange
	index  []indexedSample
	scale  int64
}

func mp4SampleTable(trak []byte) []byte {
	return inside(inside(inside(trak, "mdia"), "minf"), "stbl")
}

func readMP4SampleSizes(table []byte) (mp4SampleSizes, error) {
	return parseMP4SampleSizes(table, maxChapters, &ChapterLimit{What: "chapters"})
}

// parseMP4SampleSizes reads a track's sample sizes, and says over when the track
// has more samples than limit.
func parseMP4SampleSizes(table []byte, limit int, over error) (mp4SampleSizes, error) {
	body := inside(table, "stsz")
	if body == nil {
		body = inside(table, "stz2")
		if body == nil {
			return mp4SampleSizes{}, errInvalidMP4
		}
	}
	if len(body) < 12 {
		return mp4SampleSizes{}, errInvalidMP4
	}
	count := int(binary.BigEndian.Uint32(body[8:12]))
	if count > limit {
		return mp4SampleSizes{}, over
	}
	if inside(table, "stsz") != nil {
		uniform := binary.BigEndian.Uint32(body[4:8])
		if uniform == 0 {
			if count > (len(body)-12)/4 {
				return mp4SampleSizes{}, errInvalidMP4
			}
			body = body[12 : 12+4*count]
		}
		return mp4SampleSizes{uniform: uniform, values: body, count: count}, nil
	}
	bits := int(body[7])
	if bits != 4 && bits != 8 && bits != 16 {
		return mp4SampleSizes{}, errInvalidMP4
	}
	needed := (count*bits + 7) / 8
	if needed > len(body)-12 {
		return mp4SampleSizes{}, errInvalidMP4
	}
	return mp4SampleSizes{values: body[12 : 12+needed], bits: bits, count: count}, nil
}

func (sizes mp4SampleSizes) at(index int) (int64, error) {
	if sizes.uniform != 0 {
		return int64(sizes.uniform), nil
	}
	switch sizes.bits {
	case 0:
		at := 4 * index
		return int64(binary.BigEndian.Uint32(sizes.values[at : at+4])), nil
	case 4:
		value := sizes.values[index/2]
		if index%2 != 0 {
			value &= 0x0f
		} else {
			value >>= 4
		}
		return int64(value), nil
	case 8:
		return int64(sizes.values[index]), nil
	case 16:
		return int64(binary.BigEndian.Uint16(sizes.values[2*index:])), nil
	default:
		return 0, errInvalidMP4
	}
}

func mp4ChapterSamples(trak []byte, fileSize, movieScale int64) (mp4TrackSamples, error) {
	table := mp4SampleTable(trak)
	sizes, err := readMP4SampleSizes(table)
	if err != nil {
		return mp4TrackSamples{}, err
	}
	if sizes.count == 0 {
		return mp4TrackSamples{ranges: []mp4SampleRange{}}, nil
	}
	scale := timescale(inside(inside(trak, "mdia"), "mdhd"))
	if scale <= 0 {
		return mp4TrackSamples{}, errInvalidMP4
	}
	offsets, err := mp4ChunkOffsets(table, sizes.count)
	if err != nil {
		return mp4TrackSamples{}, err
	}
	index, err := mp4ChapterIndex(trak, sizes.count, scale, movieScale)
	if err != nil {
		return mp4TrackSamples{}, err
	}
	if len(index) == 0 {
		return mp4TrackSamples{ranges: []mp4SampleRange{}}, nil
	}
	positions := make([]int64, len(offsets.values)/offsets.width())
	for chunk := range positions {
		positions[chunk] = offsets.at(chunk + 1)
	}
	ranges := make([]mp4SampleRange, sizes.count)
	var sample int
	var run int
	for chunk := 1; chunk <= len(positions); chunk++ {
		for run+1 < len(offsets.runs) && offsets.runs[run+1].first <= chunk {
			run++
		}
		if offsets.runs[run].first > chunk || offsets.runs[run].perChunk == 0 {
			return mp4TrackSamples{}, errInvalidMP4
		}
		for range offsets.runs[run].perChunk {
			if sample >= sizes.count {
				return mp4TrackSamples{}, errInvalidMP4
			}
			size, err := sizes.at(sample)
			if err != nil {
				return mp4TrackSamples{}, err
			}
			offset := positions[chunk-1]
			if offset < 0 || offset > fileSize || size > fileSize-offset {
				return mp4TrackSamples{}, errInvalidMP4
			}
			ranges[sample] = mp4SampleRange{byteRange: byteRange{start: offset, length: min(size, maxChapterEntryBytes)}}
			if size > math.MaxInt64-offset {
				return mp4TrackSamples{}, errInvalidMP4
			}
			positions[chunk-1] = offset + size
			sample++
		}
	}
	if sample != sizes.count {
		return mp4TrackSamples{}, errInvalidMP4
	}
	return mp4TrackSamples{ranges: ranges, index: index, scale: scale}, nil
}

type chunkRun struct{ first, perChunk int }

type chunkOffsets struct {
	values []byte
	wide   bool
	runs   []chunkRun
}

func mp4ChunkOffsets(table []byte, samples int) (chunkOffsets, error) {
	body := inside(table, "stco")
	wide := false
	if body == nil {
		body = inside(table, "co64")
		wide = true
	}
	if body == nil || len(body) < 8 {
		return chunkOffsets{}, errInvalidMP4
	}
	width := 4
	if wide {
		width = 8
	}
	count := int(binary.BigEndian.Uint32(body[4:8]))
	if count == 0 || count > samples || count > (len(body)-8)/width {
		return chunkOffsets{}, errInvalidMP4
	}
	stsc := inside(table, "stsc")
	if stsc == nil || len(stsc) < 8 {
		return chunkOffsets{}, errInvalidMP4
	}
	runCount := int(binary.BigEndian.Uint32(stsc[4:8]))
	if runCount == 0 || runCount > samples || runCount > (len(stsc)-8)/12 {
		return chunkOffsets{}, errInvalidMP4
	}
	runs := make([]chunkRun, runCount)
	for index := range runs {
		at := 8 + 12*index
		runs[index] = chunkRun{first: int(binary.BigEndian.Uint32(stsc[at:])), perChunk: int(binary.BigEndian.Uint32(stsc[at+4:]))}
		if runs[index].first == 0 || index > 0 && runs[index].first <= runs[index-1].first {
			return chunkOffsets{}, errInvalidMP4
		}
	}
	if runs[0].first != 1 {
		return chunkOffsets{}, errInvalidMP4
	}
	return chunkOffsets{values: body[8 : 8+width*count], wide: wide, runs: runs}, nil
}

func (offsets chunkOffsets) width() int {
	if offsets.wide {
		return 8
	}
	return 4
}

func (offsets chunkOffsets) at(chunk int) int64 {
	at := (chunk - 1) * offsets.width()
	if offsets.wide {
		return int64(binary.BigEndian.Uint64(offsets.values[at:]))
	}
	return int64(binary.BigEndian.Uint32(offsets.values[at:]))
}

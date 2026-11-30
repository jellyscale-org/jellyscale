package library

import (
	"context"
	"errors"
	"math"
	"sort"
	"sync"
	"sync/atomic"
)

const (
	maxChapterReadsAtOnce  = 8
	maxChapterTextRequests = 2_000
	maxChapterTextBytes    = 16 << 20
	maxChapterEntryBytes   = 4 << 10
	maxChapterRangeGap     = 4 << 10
)

type byteRange struct {
	start  int64
	length int64
}

// chapterRead keeps the exact bytes read for a later description fingerprint.
// Entries hold views into these ranges in the file's entry order.
type chapterRead struct {
	byteRange
	data []byte
}

var errInvalidMP4 = errors.New("invalid MP4 chapter data")

// joinChapterRanges plans every read before one is sent. Gaps up to 4 KiB are
// cheaper to read once than to seek over on object storage.
func joinChapterRanges(ranges []byteRange) ([]byteRange, error) {
	joined := append([]byteRange(nil), ranges...)
	sort.Slice(joined, func(first, second int) bool {
		if joined[first].start == joined[second].start {
			return joined[first].length < joined[second].length
		}
		return joined[first].start < joined[second].start
	})
	planned := make([]byteRange, 0, len(joined))
	var total int64
	for _, next := range joined {
		if next.start < 0 || next.length <= 0 || next.start > math.MaxInt64-next.length {
			return nil, errInvalidMP4
		}
		if len(planned) == maxChapterTextRequests {
			return nil, &ChapterLimit{What: "requests"}
		}
		last := len(planned) - 1
		if last >= 0 {
			lastEnd := planned[last].start + planned[last].length
			if next.start-lastEnd <= maxChapterRangeGap {
				end := max(lastEnd, next.start+next.length)
				growth := end - lastEnd
				if growth > maxChapterTextBytes-total {
					return nil, &ChapterLimit{What: "bytes"}
				}
				planned[last].length = end - planned[last].start
				total += growth
				continue
			}
		}
		if next.length > maxChapterTextBytes-total {
			return nil, &ChapterLimit{What: "bytes"}
		}
		planned = append(planned, next)
		total += next.length
	}
	return planned, nil
}

// readChapterRanges gives at most eight reads to the store at once. Results are
// indexed by the plan, never by completion order; the first failure cancels the
// rest and is returned only after every read has ended.
func readChapterRanges(ctx context.Context, planned []byteRange, read func(context.Context, byteRange) ([]byte, error)) ([]chapterRead, error) {
	working, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	results := make([][]byte, len(planned))
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(len(planned), maxChapterReadsAtOnce) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for working.Err() == nil {
				index := int(next.Add(1)) - 1
				if index >= len(planned) {
					return
				}
				data, err := read(working, planned[index])
				if err != nil {
					cancel(err)
					return
				}
				if int64(len(data)) != planned[index].length {
					cancel(errInvalidMP4)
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
	reads := make([]chapterRead, len(planned))
	for index, data := range results {
		reads[index] = chapterRead{byteRange: planned[index], data: data}
	}
	return reads, nil
}

// entryBytes finds an entry in the joined reads. The plan is in file order.
func entryBytes(reads []chapterRead, wanted byteRange) []byte {
	if wanted.length == 0 {
		return []byte{}
	}
	index := sort.Search(len(reads), func(index int) bool {
		return reads[index].start+reads[index].length > wanted.start
	})
	if index == len(reads) || reads[index].start > wanted.start {
		return nil
	}
	end := wanted.start + wanted.length
	if end > reads[index].start+reads[index].length {
		return nil
	}
	from := wanted.start - reads[index].start
	return reads[index].data[from : from+wanted.length]
}

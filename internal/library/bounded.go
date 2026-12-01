package library

import (
	"context"

	"jellyscale/internal/store"
)

// The bounds of what one attempt reads of a film's description and index.
const (
	maxDescriptionRequests = 64
	maxDescriptionBytes    = 512 << 20
	// maxElementBytes is the most of one description or index element that is
	// held in memory.
	maxElementBytes = 256 << 20

	// A film's first read takes its head, and any other at least this much, so
	// that the small elements that lie together cost one request.
	headBytes = 64 << 10
	readAhead = 32 << 10
)

// boundedFile reads a film's description and index at one version, within the
// bounds of an attempt. What it has read it keeps, so that an element the
// fingerprint and an index both need is read once. One goroutine uses it.
type boundedFile struct {
	films   store.Store
	object  store.Object
	failure *readFailure
	// readsAhead asks for more than is wanted, to spare requests.
	readsAhead bool
	requests   int
	bytes      int64
	kept       []keptRead
}

type keptRead struct {
	from int64
	data []byte
}

func (file *boundedFile) held(offset, length int64) []byte {
	for _, read := range file.kept {
		if offset >= read.from && offset+length <= read.from+int64(len(read.data)) {
			return read.data[offset-read.from : offset-read.from+length]
		}
	}
	return nil
}

// at returns exactly length bytes from offset, reading ahead of them.
func (file *boundedFile) at(ctx context.Context, offset, length int64) ([]byte, error) {
	if held := file.held(offset, length); held != nil {
		return held, nil
	}
	data, err := file.fetch(ctx, offset, max(length, file.ahead(offset)))
	if err != nil {
		return nil, err
	}
	file.kept = append(file.kept, keptRead{offset, data})
	return data[:length], nil
}

// canReach says, before any of them is read, whether the requests left could
// reach every one of the places, which are in order. Those one read covers cost
// one together.
func (file *boundedFile) canReach(places []int64) error {
	needed, covered := 0, int64(-1)
	for _, place := range places {
		if place < covered || file.held(place, 1) != nil {
			continue
		}
		needed++
		covered = place + readAhead
	}
	if needed > maxDescriptionRequests-file.requests {
		return &Limit{What: "requests", description: true}
	}
	return nil
}

// ahead is how much a read from offset takes whatever is wanted of it.
func (file *boundedFile) ahead(offset int64) int64 {
	if !file.readsAhead {
		return 0
	}
	ahead := int64(readAhead)
	if offset == 0 {
		ahead = headBytes
	}
	return min(ahead, file.object.Size-offset, maxDescriptionBytes-file.bytes)
}

// fetch makes one request, which is counted whatever it brings.
func (file *boundedFile) fetch(ctx context.Context, offset, length int64) ([]byte, error) {
	switch {
	case offset < 0 || length <= 0 || offset > file.object.Size || length > file.object.Size-offset:
		return nil, errOutsideFile
	case file.requests >= maxDescriptionRequests:
		return nil, &Limit{What: "requests", description: true}
	case length > maxElementBytes || length > maxDescriptionBytes-file.bytes:
		return nil, &Limit{What: "bytes", description: true}
	}
	file.requests++
	file.bytes += length
	data, err := file.films.ReadRange(ctx, file.object.Key, offset, length, file.object.ETag)
	if err != nil && file.failure != nil && ctx.Err() == nil {
		// A read we cancelled ourselves is not why the reading failed.
		file.failure.record(err)
	}
	return data, err
}

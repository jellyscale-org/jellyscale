package library

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/store"
)

func TestChapterRangesJoinSmallGapsAndKeepTheirBytesWithinTheLimit(t *testing.T) {
	ranges := []byteRange{{start: 10, length: 4}, {start: 20, length: 4}, {start: 24, length: 4}, {start: 5000, length: 4}}
	planned, err := joinChapterRanges(ranges)
	if err != nil {
		t.Fatal(err)
	}
	want := []byteRange{{start: 10, length: 18}, {start: 5000, length: 4}}
	if !slices.Equal(planned, want) {
		t.Errorf("joined ranges %v; want %v", planned, want)
	}
	if _, err := joinChapterRanges([]byteRange{{start: 0, length: 9 << 20}, {start: 9<<20 + 4<<10, length: 8 << 20}}); err == nil {
		t.Error("a plan over 16 MiB was accepted")
	}
}

func TestChapterReadsRunEightAtOnceAndKeepPlanOrder(t *testing.T) {
	ranges := make([]byteRange, 20)
	releases := make([]chan struct{}, len(ranges))
	for index := range ranges {
		ranges[index] = byteRange{start: int64(index * 2), length: 1}
		releases[index] = make(chan struct{})
	}
	started := make(chan int, len(ranges))
	finishedReads := make(chan int, len(ranges))
	var inFlight, maximum atomic.Int64
	read := func(ctx context.Context, wanted byteRange) ([]byte, error) {
		index := int(wanted.start / 2)
		current := inFlight.Add(1)
		defer inFlight.Add(-1)
		for old := maximum.Load(); current > old && !maximum.CompareAndSwap(old, current); old = maximum.Load() {
		}
		started <- index
		select {
		case <-releases[index]:
			finishedReads <- index
			return []byte{byte(index)}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	finished := make(chan chapterOutcome, 1)
	go func() {
		reads, err := readChapterRanges(context.Background(), ranges, read)
		finished <- chapterOutcome{reads, err}
	}()

	for first := 0; first < len(ranges); first += maxChapterReadsAtOnce {
		batch := make([]int, 0, maxChapterReadsAtOnce)
		for range min(maxChapterReadsAtOnce, len(ranges)-first) {
			batch = append(batch, receiveIndex(t, started))
		}
		select {
		case extra := <-started:
			t.Fatalf("read %d started while the planned reads were held", extra)
		default:
		}
		slices.Sort(batch)
		for index := len(batch) - 1; index >= 0; index-- {
			close(releases[batch[index]])
			if finished := receiveIndex(t, finishedReads); finished != batch[index] {
				t.Fatalf("read %d finished before the released read %d", finished, batch[index])
			}
		}
	}
	result := receiveOutcome(t, finished)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if maximum.Load() != maxChapterReadsAtOnce || inFlight.Load() != 0 {
		t.Errorf("maximum in flight %d, left %d; want 8 and 0", maximum.Load(), inFlight.Load())
	}
	for index, read := range result.reads {
		if read.start != ranges[index].start || len(read.data) != 1 || read.data[0] != byte(index) {
			t.Errorf("result %d is %v at %d; want byte %d at %d", index, read.data, read.start, index, ranges[index].start)
		}
	}
}

func TestTheFirstChapterReadFailureCancelsAndWaitsForTheRest(t *testing.T) {
	ranges := make([]byteRange, 12)
	releases := make([]chan struct{}, len(ranges))
	for index := range ranges {
		ranges[index] = byteRange{start: int64(index * 2), length: 1}
		releases[index] = make(chan struct{})
	}
	firstFailure := errors.New("the first read failed")
	failed := 3
	started := make(chan int, len(ranges))
	cancelled := make(chan int, len(ranges))
	read := func(ctx context.Context, wanted byteRange) ([]byte, error) {
		index := int(wanted.start / 2)
		started <- index
		select {
		case <-releases[index]:
			if index == failed {
				return nil, firstFailure
			}
			return []byte{byte(index)}, nil
		case <-ctx.Done():
			cancelled <- index
			return nil, ctx.Err()
		}
	}
	finished := make(chan chapterOutcome, 1)
	go func() {
		reads, err := readChapterRanges(context.Background(), ranges, read)
		finished <- chapterOutcome{reads, err}
	}()
	active := make([]int, 0, maxChapterReadsAtOnce)
	for range maxChapterReadsAtOnce {
		active = append(active, receiveIndex(t, started))
	}
	if !slices.Contains(active, failed) {
		t.Fatalf("the failing read %d was not in the first batch %v", failed, active)
	}
	close(releases[failed])
	for range maxChapterReadsAtOnce - 1 {
		receiveIndex(t, cancelled)
	}
	result := receiveOutcome(t, finished)
	if !errors.Is(result.err, firstFailure) || result.reads != nil {
		t.Errorf("the result is %v, %v; want the first failure and no reads", result.reads, result.err)
	}
	select {
	case index := <-started:
		t.Errorf("read %d began after the first failure", index)
	default:
	}
}

func TestChapterEntryReadsArePinnedAndReadOnlyTheirFirstFourKiB(t *testing.T) {
	body := make([]byte, 6000)
	copy(body[100:], []byte{0, 7, 'O', 'p', 'e', 'n', 'i', 'n', 'g'})
	var calls []chapterRangeCall
	films := &chapterRangeStore{body: body, calls: &calls}
	object := store.Object{Key: "film.mp4", Size: int64(len(body)), ETag: "version"}
	track := chapterTrackWithOneSample(5000, 100)
	description := &mp4Description{movieScale: 1000, chapterText: []*mp4Track{{body: track}}}
	var failure readFailure
	result, err := description.readChapters(context.Background(), films, object, &failure)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].from != 100 || calls[0].length != 4<<10 || calls[0].version != object.ETag {
		t.Fatalf("entry reads %+v; want one 4 KiB read at 100 pinned to %q", calls, object.ETag)
	}
	if len(result.chapters) != 1 {
		t.Fatalf("chapters %v; want Opening", result.chapters)
	}
	name, _ := result.chapters[0]["Name"].(*string)
	if name == nil || *name != "Opening" {
		t.Errorf("chapters %v; want Opening", result.chapters)
	}
}

func TestTheChapterCapIsCheckedBeforeAnyEntryRead(t *testing.T) {
	body := chapterTableFilm(2_001)
	var calls []chapterRangeCall
	films := &chapterRangeStore{body: body, calls: &calls}
	object := store.Object{Key: "film.mp4", Size: int64(len(body)), ETag: "version"}
	var failure readFailure
	description, isMP4, err := readMP4Description(context.Background(), films, object, &failure)
	if err != nil || !isMP4 {
		t.Fatalf("description: %v, MP4 %v", err, isMP4)
	}
	_, err = description.readChapters(context.Background(), films, object, &failure)
	var limit *ChapterLimit
	if !errors.As(err, &limit) || limit.What != "chapters" {
		t.Fatalf("the chapter table gave %v; want the chapters limit", err)
	}
	if len(calls) != 2 {
		t.Fatalf("the capped table made %d reads; want only its moov header and body", len(calls))
	}
	for _, call := range calls {
		if call.version != object.ETag {
			t.Errorf("a read was pinned to %q; want %q", call.version, object.ETag)
		}
	}
}

type chapterRangeCall struct {
	from, length int64
	version      string
}

type chapterRangeStore struct {
	store.Store
	body  []byte
	calls *[]chapterRangeCall
}

func (films *chapterRangeStore) ReadRange(_ context.Context, _ string, from, length int64, version string) ([]byte, error) {
	*films.calls = append(*films.calls, chapterRangeCall{from: from, length: length, version: version})
	if from < 0 || length < 0 || from > int64(len(films.body)) || length > int64(len(films.body))-from {
		return nil, io.ErrUnexpectedEOF
	}
	return films.body[from : from+length], nil
}

func chapterTrackWithOneSample(size, offset uint32) []byte {
	mediaHeader := make([]byte, 24)
	binary.BigEndian.PutUint32(mediaHeader[12:16], 1000)
	handler := make([]byte, 12)
	copy(handler[8:12], "text")
	timings, mapping, sizes, offsets := make([]byte, 16), make([]byte, 20), make([]byte, 16), make([]byte, 12)
	binary.BigEndian.PutUint32(timings[4:], 1)
	binary.BigEndian.PutUint32(timings[8:], 1)
	binary.BigEndian.PutUint32(timings[12:], 700)
	binary.BigEndian.PutUint32(mapping[4:], 1)
	binary.BigEndian.PutUint32(mapping[8:], 1)
	binary.BigEndian.PutUint32(mapping[12:], 1)
	binary.BigEndian.PutUint32(mapping[16:], 1)
	binary.BigEndian.PutUint32(sizes[8:], 1)
	binary.BigEndian.PutUint32(sizes[12:], size)
	binary.BigEndian.PutUint32(offsets[4:], 1)
	binary.BigEndian.PutUint32(offsets[8:], offset)
	table := testMP4Box("stbl", testMP4Box("stts", timings), testMP4Box("stsc", mapping),
		testMP4Box("stsz", sizes), testMP4Box("stco", offsets))
	return testMP4Box("mdia", testMP4Box("mdhd", mediaHeader), testMP4Box("hdlr", handler), testMP4Box("minf", table))
}

func chapterTableFilm(count uint32) []byte {
	trackHeader := func(id uint32) []byte {
		body := make([]byte, 24)
		binary.BigEndian.PutUint32(body[12:16], id)
		return testMP4Box("tkhd", body)
	}
	mediaHeader := make([]byte, 24)
	binary.BigEndian.PutUint32(mediaHeader[12:16], 1000)
	handler := make([]byte, 12)
	copy(handler[8:12], "text")
	sizes := make([]byte, 12)
	binary.BigEndian.PutUint32(sizes[8:12], count)
	table := testMP4Box("stbl", testMP4Box("stsz", sizes))
	chapterTrack := slices.Concat(trackHeader(2), testMP4Box("mdia", testMP4Box("mdhd", mediaHeader),
		testMP4Box("hdlr", handler), testMP4Box("minf", table)))
	reference := testMP4Box("chap", binary.BigEndian.AppendUint32(nil, 2))
	videoTrack := slices.Concat(trackHeader(1), testMP4Box("tref", reference))
	movie := make([]byte, 24)
	binary.BigEndian.PutUint32(movie[12:16], 1000)
	moov := testMP4Box("moov", testMP4Box("mvhd", movie),
		testMP4Box("trak", videoTrack), testMP4Box("trak", chapterTrack))
	return moov
}

func testMP4Box(kind string, body ...[]byte) []byte {
	joined := slices.Concat(body...)
	result := binary.BigEndian.AppendUint32(nil, uint32(8+len(joined)))
	result = append(result, kind...)
	return append(result, joined...)
}

func receiveIndex(t *testing.T, values <-chan int) int {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("a chapter read did not reach the state the test was waiting for")
		return 0
	}
}

type chapterOutcome struct {
	reads []chapterRead
	err   error
}

func receiveOutcome(t *testing.T, values <-chan chapterOutcome) chapterOutcome {
	t.Helper()
	select {
	case result := <-values:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("chapter reads did not finish")
		return chapterOutcome{}
	}
}

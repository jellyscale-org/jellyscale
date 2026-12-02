package library

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/store"
)

// heldChapterStore holds every read until it is cancelled, and refuses the one
// at the start of the file once all are in flight.
type heldChapterStore struct {
	store.Store
	arrived   chan struct{}
	refuse    chan struct{}
	cancelled atomic.Int64
	giveUp    chan struct{}
}

func (films *heldChapterStore) ReadRange(ctx context.Context, _ string, from, length int64, _ string) ([]byte, error) {
	films.arrived <- struct{}{}
	if from == 0 {
		<-films.refuse
		return nil, store.ErrRefused
	}
	select {
	case <-ctx.Done():
		films.cancelled.Add(1)
		return nil, ctx.Err()
	case <-films.giveUp:
		return make([]byte, length), nil
	}
}

// chapterTrackOfFarEntries has count ten-byte entries, too far apart to be
// read together.
func chapterTrackOfFarEntries(count int) []byte {
	words := func(values ...int) []byte {
		var out []byte
		for _, value := range values {
			out = binary.BigEndian.AppendUint32(out, uint32(value))
		}
		return out
	}
	mediaHeader := make([]byte, 24)
	binary.BigEndian.PutUint32(mediaHeader[12:], 1000)
	handler := make([]byte, 12)
	copy(handler[8:], "text")
	offsets := words(0, count)
	sizes := words(0, 0, count)
	for index := range count {
		offsets = append(offsets, words(index*10_000)...)
		sizes = append(sizes, words(10)...)
	}
	table := testMP4Box("stbl", testMP4Box("stts", words(0, 1, count, 1000)), testMP4Box("stsc", words(0, 1, 1, 1, 1)),
		testMP4Box("stsz", sizes), testMP4Box("stco", offsets))
	return testMP4Box("mdia", testMP4Box("mdhd", mediaHeader), testMP4Box("hdlr", handler), testMP4Box("minf", table))
}

func TestAFailedChapterReadCancelsTheStoreReadsStillInFlight(t *testing.T) {
	films := &heldChapterStore{arrived: make(chan struct{}, maxChapterReadsAtOnce), refuse: make(chan struct{}), giveUp: make(chan struct{})}
	description := &mp4Description{movieScale: 1000, chapterText: []*mp4Track{{body: chapterTrackOfFarEntries(maxChapterReadsAtOnce)}}}
	var failure readFailure
	ended := make(chan error, 1)
	go func() {
		_, err := description.readChapters(context.Background(), films, store.Object{Key: "film.mp4", Size: 200_000, ETag: "version"}, &failure)
		ended <- err
	}()
	for range maxChapterReadsAtOnce {
		<-films.arrived
	}
	close(films.refuse)
	var err error
	select {
	case err = <-ended:
	case <-time.After(time.Minute): // Only ends a wait that never comes.
		close(films.giveUp)
		err = <-ended
	}
	if got := films.cancelled.Load(); got != maxChapterReadsAtOnce-1 {
		t.Errorf("%d reads in flight were cancelled; want the other %d", got, maxChapterReadsAtOnce-1)
	}
	if !errors.Is(err, store.ErrRefused) || !errors.Is(failure.first(), store.ErrRefused) {
		t.Errorf("the reading failed with %v and blames %v; want the refusal", err, failure.first())
	}
}

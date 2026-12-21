package subtitles

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// A child reads a hundred pictures in a run: what it costs to start and to load
	// a language is paid once for them, and its memory is that of its largest page.
	chunkPictures = 100
	// Pictures wait in memory to be read, so a chunk of large ones is cut short.
	chunkBytes = 8 << 20
	// Two children read at once, so that a job takes two of a worker's cores at most
	// while the next chunk is being drawn, and the worker runs four such jobs.
	chunkReaders = 2
	// A track with more cues than this is not a film's subtitles.
	maxDerivedCues = 100_000
)

// chunk is the cues whose pictures one child reads, in the order of the track.
type chunk struct {
	cues     []textCue // The text of each is what the child read.
	pictures [][]byte  // Let go of once the child has read them.
	size     int
}

// pictureReads has the pictures of a track read, a chunk at a time, by at most
// chunkReaders children at once. add blocks while they are all busy, so that the
// pictures waiting never pass what chunkReaders+1 chunks hold.
type pictureReads struct {
	ctx     context.Context // Ended with the first failure of any read, as its cause.
	cancel  context.CancelCauseFunc
	reader  PictureReader
	pack    string
	slots   chan struct{}
	reading sync.WaitGroup
	took    atomic.Int64 // Nanoseconds the children ran, together.

	chunks  []*chunk // In the order of the track.
	filling *chunk
	added   int
}

func newPictureReads(ctx context.Context, cancel context.CancelCauseFunc, reader PictureReader, pack string) *pictureReads {
	return &pictureReads{ctx: ctx, cancel: cancel, reader: reader, pack: pack, slots: make(chan struct{}, chunkReaders)}
}

// add queues the picture of a cue to be read. It fails when the track holds more
// cues than a film's subtitles do, or when it was ended by a read that failed.
func (p *pictureReads) add(cue textCue, picture []byte) error {
	if p.added++; p.added > maxDerivedCues {
		return damaged("more than %d cues", maxDerivedCues)
	}
	if p.filling == nil {
		p.filling = &chunk{}
		p.chunks = append(p.chunks, p.filling)
	}
	c := p.filling
	c.cues = append(c.cues, cue)
	c.pictures = append(c.pictures, picture)
	c.size += len(picture)
	if len(c.pictures) < chunkPictures && c.size < chunkBytes {
		return nil
	}
	return p.send()
}

// send has the chunk that is filling read by a child, once one is free. The last
// chunk of a track, which is not full, is sent by the caller.
func (p *pictureReads) send() error {
	c := p.filling
	if c == nil {
		return nil
	}
	if p.ctx.Err() != nil {
		return context.Cause(p.ctx) // A run that has ended starts no read.
	}
	select {
	case p.slots <- struct{}{}:
	case <-p.ctx.Done():
		return context.Cause(p.ctx)
	}
	p.filling = nil
	p.reading.Add(1)
	go func() {
		defer p.reading.Done()
		defer func() { <-p.slots }()
		began := time.Now()
		texts, err := p.reader.Read(p.ctx, p.pack, c.pictures)
		p.took.Add(int64(time.Since(began)))
		if err == nil && len(texts) != len(c.cues) {
			err = fmt.Errorf("the reader returned %d texts for %d pictures", len(texts), len(c.cues))
		}
		if err != nil {
			p.cancel(err)
			return
		}
		for i, text := range texts {
			c.cues[i].text = text
		}
		c.pictures = nil
	}()
	return nil
}

// wait returns once every read has ended. The first failure of any of them is
// the context's cause.
func (p *pictureReads) wait() { p.reading.Wait() }

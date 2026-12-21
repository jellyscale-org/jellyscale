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
)

// chunk is the cues whose pictures one child reads, in the order of the track.
type chunk struct {
	cues     []textCue // The text of each is what the child read.
	pictures [][]byte  // Let go of once the child has read them.
	size     int
}

// pictureReads has the pictures of a track read, a chunk at a time, by at most
// chunkReaders children at once. add blocks while they are all busy, so that the
// pictures waiting never pass what chunkReaders+1 chunks hold. The text that is
// read is kept as each read ends, and the run ends with the read that takes the
// text past what a WebVTT may hold.
type pictureReads struct {
	ctx     context.Context // Ended with the first failure of any read, as its cause.
	cancel  context.CancelCauseFunc
	reader  PictureReader
	pack    string
	slots   chan struct{}
	reading sync.WaitGroup
	took    atomic.Int64 // Nanoseconds the children ran, together.
	kept    atomic.Int64 // Bytes the cues kept take in the WebVTT, without its header.

	chunks  []*chunk // In the order of the track.
	filling *chunk
}

func newPictureReads(ctx context.Context, cancel context.CancelCauseFunc, reader PictureReader, pack string) *pictureReads {
	return &pictureReads{ctx: ctx, cancel: cancel, reader: reader, pack: pack, slots: make(chan struct{}, chunkReaders)}
}

// add queues the picture of a cue to be read. It fails when the run was ended, by
// a read that failed or by text past what a WebVTT may hold.
func (p *pictureReads) add(cue textCue, picture []byte) error {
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
		if err == nil {
			err = p.keep(c, texts)
		}
		if err != nil {
			p.cancel(err)
			return
		}
		c.pictures = nil
	}()
	return nil
}

// keep gives the cues of c the text that was read for them, cleaned, unless it
// takes the text of the track past maxDerivedBytes: that chunk's is kept by
// nobody, so what the cues of a track hold never passes the bound.
func (p *pictureReads) keep(c *chunk, texts []string) error {
	size := 0
	for i, raw := range texts {
		texts[i] = cleanText(raw)
		if texts[i] != "" {
			cue := c.cues[i]
			cue.text = texts[i]
			size += len(vttCue(cue))
		}
	}
	if len(vttHeader)+int(p.kept.Add(int64(size))) > maxDerivedBytes {
		return damaged("the text passes %d bytes", maxDerivedBytes)
	}
	for i, text := range texts {
		c.cues[i].text = text
	}
	return nil
}

// wait returns once every read has ended. The first failure of any of them is
// the context's cause.
func (p *pictureReads) wait() { p.reading.Wait() }

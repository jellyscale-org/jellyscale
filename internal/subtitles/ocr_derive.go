package subtitles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

// maxDerivedBytes bounds the WebVTT of one track. A film's, with every cue read,
// is a few hundred kilobytes.
const maxDerivedBytes = 16 << 20

// DerivedStats is what a derivation did, for its log and its counters.
type DerivedStats struct {
	Path        string        // How the film was read: PathRanged, PathFallback, or PathNone.
	Cause       string        // Why the fallback was taken.
	StoredImage bool          // True when the fallback reused the cached ImageKey .mkv instead of re-reading the film.
	FilmBytes   int64         // What was read of the film.
	FilmReads   int           // Reads asked of the store for that.
	CuePoints   int           // The cue points of the track that were read, on the ranged path.
	DisplaySets int           // The display sets of the track.
	Cues        int           // The cues its pictures show.
	Unreadable  int           // Cues lost to a picture that could not be decoded.
	Unshown     int           // Cues lost to having no time on screen: replaced as they began, or over before the film did.
	Oversize    int           // Cues lost to a picture too large to read.
	Empty       int           // Cues in which nothing was read: left out, not lost.
	Written     int           // Cues of the text.
	Reading     time.Duration // How long the children that read the pictures ran, together.
}

// derivation is one run of DeriveText.
type derivation struct {
	src    media.Source
	films  store.Store
	assets store.Store
	cues   library.ImageCues
	reader PictureReader
	index  int
	stats  DerivedStats
}

// DeriveText reads the text of PGS stream index of src's film and puts it in the
// asset store as one WebVTT object, DerivedKey, when all of it has been read and
// checked; a run that fails leaves nothing there. cues are the film's image tracks
// as the library read them (nil when it has not), which only decide how the film
// is read: by ranged reads, as OpenImageTrack does, or, for a film without cue
// points that lead to the track, through ffmpeg. A nil reader is Tesseract. A track
// that is damaged, that loses more than one cue in a hundred, that has no text or
// more than a film's subtitles hold, is refused with an error that is ErrBadFile,
// since reading it again changes nothing; any other failure may pass. A zero
// timeout is DefaultTimeout. Only a worker calls it.
func DeriveText(ctx context.Context, src media.Source, films, assets store.Store, cues library.ImageCues, reader PictureReader, index int, timeout time.Duration, log *slog.Logger) (DerivedStats, error) {
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	if reader == nil {
		reader = Tesseract{}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	log = log.With("item", src.ID, "source", src.Key, "index", index)
	log.Info("text derivation started", "size", src.Size)
	began := time.Now()
	d := &derivation{src: src, films: films, assets: assets, cues: cues, reader: reader, index: index, stats: DerivedStats{Path: PathNone}}
	err := d.run(ctx)
	s := d.stats
	log.Info("text derivation ended", "path", s.Path, "cause", s.Cause, "stored_image", s.StoredImage, "film_bytes", s.FilmBytes, "film_reads", s.FilmReads, "cue_points", s.CuePoints,
		"display_sets", s.DisplaySets, "cues", s.Cues, "unreadable", s.Unreadable, "unshown", s.Unshown, "oversize", s.Oversize, "empty", s.Empty,
		"written", s.Written, "reading", s.Reading, "duration", time.Since(began), "error", err)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("deriving the text took longer than %s: %w", timeout, err)
	}
	return s, err
}

// run asks the reader whether it can read the track before it reads any of the
// film, so that a worker that cannot read a picture does not read a film for it.
func (d *derivation) run(ctx context.Context) error {
	pack, ok := OCRPack(d.src, d.index)
	if !ok {
		return fmt.Errorf("stream %d is not a picture subtitle whose text is read", d.index)
	}
	if err := d.reader.Check(pack); err != nil {
		return err
	}
	return d.derive(ctx, pack, d.readFilm)
}

// derive reads the display sets that film gives it, has the pictures of their cues
// read, and puts the text where DerivedKey says. The first failure of the film's
// reading, the decoder or any reader ends the run, and is its error.
func (d *derivation) derive(ctx context.Context, pack string, film func(context.Context, feedSet) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	reads := newPictureReads(ctx, cancel, d.reader, pack)
	decoder := newStrictPGS(func(cue DecodedCue) error {
		picture, ok := renderPicture(cue.Objects)
		if !ok {
			d.stats.Oversize++
			return nil
		}
		return reads.add(textCue{startMs: cue.StartMs, endMs: cue.EndMs}, picture)
	})
	err := film(ctx, decoder.Feed)
	if err == nil {
		_, err = decoder.Finish() // Which may give the last cue.
	}
	seen := decoder.stats
	d.stats.DisplaySets, d.stats.Cues, d.stats.Unreadable, d.stats.Unshown = seen.displaySets, seen.cues, seen.unreadable, seen.noTime
	if err == nil {
		err = d.checkLost()
	}
	if err == nil {
		err = reads.send() // The last chunk, which is not full.
	}
	if err != nil {
		cancel(err) // Ends the children that read on, whose work is not wanted.
	}
	reads.wait()
	d.stats.Reading = time.Duration(reads.took.Load())
	if cause := context.Cause(ctx); cause != nil {
		return cause // The first failure, which a read's may be, and the film's then only its echo.
	}
	text, err := d.text(reads)
	if err != nil {
		return err
	}
	return d.assets.Put(ctx, DerivedKey(d.src, d.index), bytes.NewReader(text))
}

// checkLost refuses a track that loses more than one cue in a hundred, to pictures
// the decoder cannot read or that are too large to read, or to no time on screen.
func (d *derivation) checkLost() error {
	s := d.stats
	return refuseLoss(s.Unreadable+s.Unshown+s.Oversize, s.Cues+s.Unreadable+s.Unshown)
}

// text is the WebVTT of what was read, once every picture has been, and already
// within the bound of one. A cue in which nothing was read is left out; a track
// in which nothing was read in any of its cues, or that has none, is refused, as
// one whose pictures are not of text.
func (d *derivation) text(reads *pictureReads) ([]byte, error) {
	var cues []textCue
	for _, c := range reads.chunks {
		for _, cue := range c.cues {
			if cue.text == "" {
				d.stats.Empty++
				continue
			}
			cues = append(cues, cue)
		}
	}
	d.stats.Written = len(cues)
	if len(cues) == 0 {
		return nil, damaged("no text in any of %d cues", d.stats.Cues)
	}
	return webVTT(cues), nil
}

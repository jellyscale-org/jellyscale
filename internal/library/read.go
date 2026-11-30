// Package library reads what a film file holds: its tracks and chapters, the
// keyframes and image subtitle cue points playback needs, the subtitle files
// beside it, and the pictures of its chapters.
package library

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync/atomic"

	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// ReadFilm reads what the engine needs of one film in a store: what the probe
// finds, and, where they apply, the keyframe index a copy is cut on and where
// the packets of its image subtitle tracks lie. It reads all of it or fails: a
// part is stored as absent only when the file has none, and as over our limit
// only when it passes one. A failure of the store is returned as the store's,
// never as the file's.
func ReadFilm(ctx context.Context, films store.Store, object store.Object, log *slog.Logger) (Probe, error) {
	var read readFailure
	probe, err := readFilm(ctx, films, object, log, &read)
	// A read the store gave up on comes before whatever it made fail, and
	// before a tool that succeeded without it.
	if failed := read.first(); failed != nil {
		return Probe{}, fmt.Errorf("the film could not be read from the store: %w", failed)
	}
	if err != nil {
		return Probe{}, err
	}
	return probe, nil
}

func readFilm(ctx context.Context, films store.Store, object store.Object, log *slog.Logger, read *readFailure) (Probe, error) {
	served := &servedStore{Store: films}
	input, closeInput, err := store.InputWithFailure(ctx, served, object.Key, object.Size, object.ETag, read.record)
	if err != nil {
		return Probe{}, fmt.Errorf("open input: %w", err)
	}
	defer closeInput()
	reading := &readingInput{served: &served.bytes}
	description, isMP4, err := readMP4Description(ctx, films, object, read)
	if err != nil {
		return Probe{}, err
	}
	var hidden map[int]bool
	if isMP4 {
		hidden = description.hidden
	}
	probe, parsed, err := probeInput(ctx, input, isMP4, hidden, reading)
	if err != nil {
		return Probe{}, err
	}
	if len(parsed.Streams) > maxTracks {
		return Probe{}, &Limit{What: "tracks"}
	}
	if err := probe.readChaptersOf(ctx, films, object, parsed, description, read); err != nil {
		return Probe{}, err
	}
	if probe.wantsKeyframes() {
		if err := fillIndexWith(ctx, films, object, input, &probe, log, reading); err != nil {
			return Probe{}, err
		}
	}
	if probe.Container == "mkv" {
		if err := fillImageCues(ctx, films, object, &probe, log); err != nil {
			return Probe{}, err
		}
	}
	return probe, nil
}

// readChaptersOf puts the chapters in their stored form: jellyscale's own
// reading of an MP4, which has a description, else the probe's.
func (probe *Probe) readChaptersOf(ctx context.Context, films store.Store, object store.Object, parsed ffprobeOutput, description *mp4Description, read *readFailure) error {
	if description == nil {
		chapters, cut, err := storedChaptersOf(parsed)
		probe.Chapters = chapters
		probe.noteLimit("a name", cut)
		return err
	}
	chapterData, err := description.readChapters(ctx, films, object, read)
	if err != nil {
		return err
	}
	probe.Chapters = chapterData.chapters
	probe.noteLimit("a name", chapterData.nameCut)
	return nil
}

// Reading is the probe in the stored track form: the real picture, its audio
// and subtitle tracks, and attachments apart from them.
func (probe Probe) Reading() media.Reading {
	reading := media.Reading{Picture: probe.Picture, Tracks: []media.MediaStream{}, Attachments: []media.MediaStream{}}
	for _, stream := range probe.Streams {
		switch stream.Type {
		case "Video":
		case "Attachment":
			reading.Attachments = append(reading.Attachments, stream)
		default:
			reading.Tracks = append(reading.Tracks, stream)
		}
	}
	return reading
}

// fillIndex fills in what a copied stream is cut from. A file with no index,
// or one past our limit, gets an empty one and is re-encoded. Any other failure
// is returned: a part lost to a fault is never stored as absent.
func fillIndex(ctx context.Context, films store.Store, object store.Object, input string, probe *Probe, log *slog.Logger) error {
	return fillIndexWith(ctx, films, object, input, probe, log, &readingInput{})
}

func fillIndexWith(ctx context.Context, films store.Store, object store.Object, input string, probe *Probe, log *slog.Logger, reading *readingInput) error {
	keyframes, end, err := readCutPoints(ctx, films, object, input, *probe, reading)
	switch {
	case errors.Is(err, ErrNoIndex):
		probe.Keyframes = []int64{}
		log.Info("the film has no keyframe index to copy from and is re-encoded", "key", object.Key, "why", err)
	case pastLimit(err, keyframeLimit):
		probe.Keyframes, probe.KeyframesOverLimit = []int64{}, true
		probe.noteLimit(keyframeLimit, true)
	case err != nil:
		return fmt.Errorf("reading the keyframe index: %w", err)
	default:
		probe.Keyframes, probe.VideoEnd = keyframes, end
	}
	return nil
}

// readCutPoints reads the keyframes a copy is cut on and where the video ends.
func readCutPoints(ctx context.Context, films store.Store, object store.Object, input string, probe Probe, reading *readingInput) ([]int64, int64, error) {
	keyframes, err := readKeyframes(ctx, films, object, probe.Container, probe.PictureNumber)
	if err != nil {
		return nil, 0, err
	}
	// Reading the video's end costs the film from the last keyframe on, twice.
	// A longer gap can't be cut into segments, so don't pay for it.
	last := keyframes[len(keyframes)-1]
	if probe.RunTimeTicks-last > playback.MaxCopySegment {
		return nil, 0, noIndex("the last keyframe is more than 12 seconds before the end")
	}
	end, err := readVideoEnd(ctx, input, videoEndRead{lastKeyframe: last, videoNumber: probe.PictureNumber,
		frameRate: probe.Picture.AverageFrameRate, ignoreChapters: true}, reading)
	return keyframes, end, err
}

// fillImageCues reads where the packets of the image tracks of a Matroska film
// lie, for those of the streams that are image tracks inside the film.
func fillImageCues(ctx context.Context, films store.Store, object store.Object, probe *Probe, log *slog.Logger) error {
	probe.ImageCues = ImageCues{}
	if !slices.ContainsFunc(probe.Streams, isFilmImageTrack) {
		return nil
	}
	found, err := readImageCues(&indexFile{ctx: ctx, store: films, key: object.Key, size: object.Size, version: object.ETag})
	switch {
	case errors.Is(err, ErrNoIndex):
		log.Info("the film's image tracks have no cue points that can be read", "key", object.Key, "why", err)
	case pastLimit(err, imageCueLimit):
		probe.ImageCuesOverLimit = true
		probe.noteLimit(imageCueLimit, true)
	case err != nil:
		return fmt.Errorf("reading the image tracks' cue points: %w", err)
	}
	for _, stream := range probe.Streams {
		if track, ok := found[stream.Index]; ok && isFilmImageTrack(stream) {
			probe.ImageCues[stream.Index] = track
		}
	}
	return nil
}

// isFilmImageTrack says whether a stream is a bitmap subtitle track inside the
// film, not a file beside it.
func isFilmImageTrack(stream media.MediaStream) bool {
	return stream.Type == "Subtitle" && stream.IsImage() && stream.Fingerprint == ""
}

// readFailure is the first read of a film that was given up on while a media
// tool ran: it, and not the file, is why the tool then failed.
type readFailure struct{ failed atomic.Pointer[error] }

func (failure *readFailure) record(err error) { failure.failed.CompareAndSwap(nil, &err) }

func (failure *readFailure) first() error {
	if failed := failure.failed.Load(); failed != nil {
		return *failed
	}
	return nil
}

// storeFault says whether an error is a store's fault, and not the file's.
func storeFault(err error) bool {
	return errors.Is(err, store.ErrRefused) || errors.Is(err, store.ErrTimeout) ||
		errors.Is(err, store.ErrInterrupted) || errors.Is(err, store.ErrChanged) ||
		errors.Is(err, store.ErrFailed) || errors.Is(err, store.ErrUnreachable)
}

// servedStore counts what a media tool is given of a film. A tool reads through
// a socket, which the kernel doesn't count as its reading, so without this a
// slow store would look like a tool that stopped.
type servedStore struct {
	store.Store
	bytes atomic.Int64
}

func (served *servedStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := served.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return servedBody{body, &served.bytes}, object, nil
}

type servedBody struct {
	io.ReadCloser
	count *atomic.Int64
}

func (body servedBody) Read(into []byte) (int, error) {
	read, err := body.ReadCloser.Read(into)
	body.count.Add(int64(read))
	return read, err
}

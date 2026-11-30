// Package library reads what a film file holds: its tracks and chapters, the
// keyframes and image subtitle cue points playback needs, the subtitle files
// beside it, and the pictures of its chapters.
package library

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"

	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// ReadFilm reads what the engine needs of one film in a store: what the probe
// finds, and, where they apply, the keyframe index a copy is cut on and where
// the packets of its image subtitle tracks lie. Only a failed open or probe
// fails it: an index or cue points that could not be read are left unset. A
// failure of the store is returned as the store's, never as the file's.
func ReadFilm(ctx context.Context, films store.Store, object store.Object, log *slog.Logger) (Probe, error) {
	var read readFailure
	input, closeInput, err := store.InputWithFailure(ctx, films, object.Key, object.Size, object.ETag, read.record)
	if err != nil {
		return Probe{}, fmt.Errorf("open input: %w", err)
	}
	defer closeInput()
	description, isMP4, err := readMP4Description(ctx, films, object, &read)
	if failed := read.first(); err != nil && failed != nil {
		return Probe{}, fmt.Errorf("the film could not be read from the store: %w", failed)
	}
	if err != nil {
		return Probe{}, err
	}
	var hidden map[int]bool
	if isMP4 {
		hidden = description.hidden
	}
	probe, parsed, err := probeInput(ctx, input, isMP4, hidden, 1)
	if failed := read.first(); err != nil && failed != nil {
		return Probe{}, fmt.Errorf("the film could not be read from the store: %w", failed)
	}
	if err != nil {
		return Probe{}, err
	}
	if isMP4 {
		chapterData, err := description.readChapters(ctx, films, object, &read)
		if failed := read.first(); err != nil && failed != nil {
			return Probe{}, fmt.Errorf("the film could not be read from the store: %w", failed)
		}
		if err != nil {
			return Probe{}, err
		}
		probe.Chapters = chapterData.chapters
		probe.noteLimit("a name", chapterData.nameCut)
	} else {
		chapters, cut, err := storedChaptersOf(parsed)
		if err != nil {
			return Probe{}, err
		}
		probe.Chapters = chapters
		probe.noteLimit("a name", cut)
	}
	if probe.wantsKeyframes() {
		fillIndex(ctx, films, object, input, &probe, log)
		if failed := read.first(); failed != nil {
			// What was read through a failed read says nothing of the file.
			probe.Keyframes, probe.VideoEnd = nil, 0
			log.Warn("reading the keyframe index failed", "key", object.Key, "error", failed)
		}
	}
	if probe.Container == "mkv" {
		probe.ImageCues = filmImageCues(ctx, films, object, probe.Streams, log)
	}
	return probe, nil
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

// fillIndex fills in what a copied stream is cut from. A file with no index
// gets an empty one and is re-encoded; a failed read leaves it unset, to be
// tried again.
func fillIndex(ctx context.Context, films store.Store, object store.Object, input string, probe *Probe, log *slog.Logger) {
	keyframes, err := readKeyframes(ctx, films, object.Key, object.Size, probe.Container, probe.PictureNumber)
	if err == nil {
		// Reading the video's end costs the film from the last keyframe on,
		// twice. A longer gap can't be cut into segments, so don't pay for it.
		last := keyframes[len(keyframes)-1]
		if probe.RunTimeTicks-last > playback.MaxCopySegment {
			err = noIndex("the last keyframe is more than 12 seconds before the end")
		} else {
			// The interval begins just after its seek point. Start before the
			// final keyframe so a frame on that boundary is still read.
			beforeLast := max(last-ticksPerSecond/100, 0)
			probe.VideoEnd, err = readVideoEnd(ctx, input, beforeLast, probe.PictureNumber, true, 1)
		}
	}
	switch {
	case errors.Is(err, ErrNoIndex):
		probe.Keyframes = []int64{}
		log.Info("the film has no keyframe index to copy from and is re-encoded", "key", object.Key, "why", err)
	case err != nil:
		log.Warn("reading the keyframe index failed", "key", object.Key, "error", err)
	default:
		probe.Keyframes = keyframes
	}
}

// filmImageCues reads where the packets of the image tracks of a Matroska film
// lie, for those of the streams that are image tracks inside the film. A failed
// read gives nil, to be tried again.
func filmImageCues(ctx context.Context, films store.Store, object store.Object, streams []media.MediaStream, log *slog.Logger) ImageCues {
	cues := ImageCues{}
	image := false
	for _, stream := range streams {
		image = image || isFilmImageTrack(stream)
	}
	if !image {
		return cues
	}
	found, err := ReadImageCues(ctx, films, object.Key, object.Size)
	if err != nil {
		log.Warn("reading the image tracks' cue points failed", "key", object.Key, "error", err)
		return nil
	}
	for _, stream := range streams {
		if track, ok := found[stream.Index]; ok && isFilmImageTrack(stream) {
			cues[stream.Index] = track
		}
	}
	return cues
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

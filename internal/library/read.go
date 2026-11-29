// Package library reads what a film file holds: its tracks and chapters, the
// keyframes and image subtitle cue points playback needs, the subtitle files
// beside it, and the pictures of its chapters.
package library

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// ReadFilm reads what the engine needs of one film in a store: what the probe
// finds, and, where they apply, the keyframe index a copy is cut on and where
// the packets of its image subtitle tracks lie. Only a failed open or probe
// fails it: an index or cue points that could not be read are left unset.
func ReadFilm(ctx context.Context, films store.Store, object store.Object, log *slog.Logger) (Probe, error) {
	input, closeInput, err := store.Input(ctx, films, object.Key, object.Size)
	if err != nil {
		return Probe{}, fmt.Errorf("open input: %w", err)
	}
	defer closeInput()
	probe, err := ProbeInput(ctx, input)
	if err != nil {
		return Probe{}, err
	}
	if probe.wantsKeyframes() {
		fillIndex(ctx, films, object, input, &probe, log)
	}
	if probe.Container == "mkv" {
		probe.ImageCues = filmImageCues(ctx, films, object, probe.Streams, log)
	}
	return probe, nil
}

// fillIndex fills in what a copied stream is cut from. A file with no index
// gets an empty one and is re-encoded; a failed read leaves it unset, to be
// tried again.
func fillIndex(ctx context.Context, films store.Store, object store.Object, input string, probe *Probe, log *slog.Logger) {
	keyframes, err := ReadKeyframes(ctx, films, object.Key, object.Size, probe.Container)
	if err == nil {
		// Reading the video's end costs the film from the last keyframe on,
		// twice. A longer gap can't be cut into segments, so don't pay for it.
		last := keyframes[len(keyframes)-1]
		if probe.RunTimeTicks-last > playback.MaxCopySegment {
			err = noIndex("the last keyframe is more than 12 seconds before the end")
		} else {
			probe.VideoEnd, err = ReadVideoEnd(ctx, input, last)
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

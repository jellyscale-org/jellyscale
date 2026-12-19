package library

import (
	"slices"

	"jellyscale/internal/media"
)

// readOriginals records what a Matroska film says of each of its sound tracks.
// ffprobe reports a track's FlagOriginal as the disposition original when it is
// 1 and dub when it is 0, and neither when the file has none. Only Matroska
// carries the mark: ffprobe reports a dub for an MP4 track too when its kind box
// names that role, and WebM and the rest have no such mark, so any other
// container says nothing. It is called once the container is decided.
func (probe *Probe) readOriginals(parsed ffprobeOutput) {
	if probe.Container != "mkv" {
		return
	}
	for _, stream := range parsed.Streams {
		at := slices.IndexFunc(probe.Tracks, func(track media.Track) bool {
			return track.Kind == "audio" && track.Index == stream.Index
		})
		if at >= 0 {
			probe.Tracks[at].Original = originalMark(stream.Disposition.Original, stream.Disposition.Dub)
		}
	}
}

// originalMark is true for a track marked original and false for one marked a
// dub. A track with neither, or with both, which no Matroska file gives, is
// marked nothing.
func originalMark(original, dub int) *bool {
	switch {
	case original == 1 && dub == 0:
		return media.Ptr(true)
	case dub == 1 && original == 0:
		return media.Ptr(false)
	}
	return nil
}

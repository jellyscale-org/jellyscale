package library

import (
	"context"
	"errors"

	"jellyscale/internal/store"
)

// The causes NoCuePointsCause names.
const (
	causeNoCues              = "no-cues"
	causeChainedSeekHead     = "chained-seekhead"
	causeDanglingSeekHead    = "dangling-seekhead"
	causeVideoOnlyCues       = "video-only-cues"
	causeUnsupportedEncoding = "unsupported-encoding"
	causeNoRelativePositions = "no-relative-positions"
	causeOverLimit           = "over-limit"
)

// NoCuePointsCause says why the index of a Matroska film gives no cue point to
// read the image track at streamIndex by, for the log of a read that has to take
// the whole film instead. It reads again the head and the Cues the scan read, and
// answers one of:
//
//	no-cues               the SeekHead names no Cues
//	chained-seekhead      it names another SeekHead, where the Cues may be
//	dangling-seekhead     it names an Info, Tracks or Cues that cannot be read
//	video-only-cues       the Cues hold points of the video and no other track
//	unsupported-encoding  the track is encrypted or compressed in a way not undone
//	no-relative-positions its points do not say where in a cluster their block lies
//	over-limit            the Cues hold more points than are kept
//
// The answer is "" for a track whose points can be read.
func NoCuePointsCause(ctx context.Context, s store.Store, object store.Object, streamIndex int) (string, error) {
	file := &indexFile{ctx: ctx, store: s, key: object.Key, size: object.Size, version: object.ETag}
	_, where, _, err := file.seekHead()
	switch {
	case errors.Is(err, ErrNoIndex):
		return causeNoCues, nil
	case err != nil:
		return "", err
	}
	if _, ok := where[mkvCues]; !ok {
		if _, chained := where[mkvSeekHead]; chained {
			return causeChainedSeekHead, nil
		}
		return causeNoCues, nil
	}
	found, err := readImageCues(file)
	switch {
	case pastLimit(err, imageCueLimit), pastDescriptionBounds(err):
		return causeOverLimit, nil
	case errors.Is(err, ErrNoIndex):
		return causeDanglingSeekHead, nil
	case err != nil:
		return "", err
	}
	if track, ok := found[streamIndex]; ok {
		if !track.HasRelativePos {
			return causeNoRelativePositions, nil
		}
		return "", nil
	}
	// Cues that name no point of the track: its entry in Tracks says whether the
	// reader leaves it out or the muxer wrote points for the video alone.
	_, tracks, _, err := file.element(where[mkvTracks], ebml)
	if err != nil {
		return "", err
	}
	cause := causeVideoOnlyCues
	index := 0
	ebmlChildren(tracks, func(id uint32, entry []byte) {
		if id != mkvTrackEntry {
			return
		}
		defer func() { index++ }()
		if index != streamIndex {
			return
		}
		var kind uint64
		var codec string
		var track ImageTrack
		supported := true
		ebmlChildren(entry, func(id uint32, value []byte) {
			switch id {
			case mkvTrackType:
				kind = ebmlUint(value)
			case mkvTrackCodec:
				codec = imageCodecs[string(value)]
			case mkvEncodings:
				supported = track.compression(value)
			}
		})
		if kind == mkvSubtitleTrack && codec != "" && !supported {
			cause = causeUnsupportedEncoding
		}
	})
	return cause, nil
}

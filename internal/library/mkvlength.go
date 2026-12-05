package library

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"

	"jellyscale/internal/media"
)

const mkvMuxingApp = 0x4D80

// matroskaLength makes the length of a Matroska film whose clock doesn't start
// at zero how long it is. Writers differ in what the header's duration says:
// ffmpeg's muxer (libavformat, "Lavf") writes where the film ends, mkvmerge how
// long it is. Only the muxing application tells them apart: ffprobe's "encoder"
// tag is copied along by a remux.
func (film *Film) matroskaLength(ctx context.Context, probe *Probe) error {
	if probe.LengthMs == nil || probe.StartMs == nil || *probe.StartMs == 0 || *probe.LengthMs <= *probe.StartMs {
		return nil
	}
	writer, err := film.muxingApp(ctx)
	if err != nil {
		return err
	}
	if strings.HasPrefix(writer, "Lavf") {
		probe.LengthMs = media.Ptr(*probe.LengthMs - *probe.StartMs)
	}
	return nil
}

// muxingApp is what a Matroska file says wrote its container, "" when our
// parsing can't make it out.
func (film *Film) muxingApp(ctx context.Context) (string, error) {
	// The segment is opened for the fingerprint, whose hash is not wanted here.
	within, err := film.openSegment(ctx, sha256.New())
	var places map[int64]uint32
	if err == nil {
		places, _, err = film.walkSegment(ctx, within)
	}
	writer := ""
	for offset, id := range places {
		if id != mkvInfo || err != nil {
			continue
		}
		var info []byte
		_, _, info, err = film.whole(ctx, offset, within.end)
		ebmlChildren(info, func(child uint32, value []byte) {
			if child == mkvMuxingApp {
				writer = string(value)
			}
		})
	}
	if errors.Is(err, errUndescribed) || pastDescriptionBounds(err) {
		return "", nil
	}
	return writer, err
}

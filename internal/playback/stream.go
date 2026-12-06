package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// Playlist is a converted playback's multivariant playlist. It opens at the
// playback's start, unless that is the stream's own start or before it: a
// negative offset would count from the end.
func (service *Service) Playlist(link Link) (string, error) {
	stream, ok := link.Plan.Streams[pictureStream]
	if !ok {
		return "", NotOffered
	}
	var out strings.Builder
	out.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	if offset := link.Plan.StartMs - stream.StreamStartMs; offset > 0 {
		fmt.Fprintf(&out, "#EXT-X-START:TIME-OFFSET=%.3f,PRECISE=YES\n", float64(offset)/1000)
	}
	fmt.Fprintf(&out, "#EXT-X-STREAM-INF:%s\n%s/index.m3u8\n", stream.Variant, pictureStream)
	return out.String(), nil
}

// StreamPlaylist is one stream's playlist, cut from the index its playback was
// planned on.
func (service *Service) StreamPlaylist(ctx context.Context, link Link, name string) (string, error) {
	stream, ok := link.Plan.Streams[name]
	if !ok {
		return "", NotOffered
	}
	layout, _, err := service.layout(ctx, link, stream)
	if err != nil {
		return "", err
	}
	return spec.Playlist(layout), nil
}

// Segment is a segment found, to be sent while it is read and then closed.
type Segment struct {
	*transcode.StoredSegment
	cancel context.CancelFunc
}

// Close releases the segment's read.
func (segment Segment) Close() {
	segment.StoredSegment.Close()
	segment.cancel()
}

// Segment is one segment of a stream ("init" or its number), made as the plan
// says. A wait past the hold is WaitAgain; what ends the playback is Ended,
// with the playback ended why.
func (service *Service) Segment(ctx context.Context, link Link, name, segment string) (*Segment, error) {
	stream, ok := link.Plan.Streams[name]
	if !ok {
		return nil, NotOffered
	}
	layout, firstKeyframe, err := service.layout(ctx, link, stream)
	if err != nil {
		return nil, err
	}
	n, ok := segmentNumber(segment, layout.Count())
	if !ok {
		return nil, NotOffered
	}
	start := layout.At(link.PositionMs*ticksPerMs - firstKeyframe)
	// The viewer is the playback: only its own jobs count as its own, never another playback's of its device.
	viewer := transcode.Viewer{PlaySessionID: link.PlaybackID, UserID: link.ProfileID, DeviceID: link.PlaybackID, Item: compact(stream.ReadingID)}
	// The hold ends the wait, never the read of a segment found before it: the
	// read lives with the request.
	reading, cancel := context.WithCancel(ctx)
	held := time.AfterFunc(service.hold(), cancel)
	// The segment asked for is what bounds how far ahead its job runs.
	err = service.Making.Watch(reading, viewer, stream.Hash, n)
	var found *transcode.StoredSegment
	if err == nil {
		found, err = service.Making.PlanSegment(reading, stream.Spec, stream.Hash, stream.OutputVersion, viewer, n, start)
	}
	if err == nil && held.Stop() {
		service.storeAnswers(ctx, link)
		return &Segment{StoredSegment: found, cancel: cancel}, nil
	}
	cancel()
	if err == nil {
		found.Close()
		return nil, WaitAgain
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, service.segmentFailed(ctx, link, reading.Err() != nil, err)
}

// segmentFailed is what a segment that could not be had means for its playback.
func (service *Service) segmentFailed(ctx context.Context, link Link, held bool, err error) error {
	var failed transcode.FailedError
	switch {
	case errors.Is(err, transcode.ErrStopped):
		return Ended
	case errors.Is(err, transcode.ErrNoWorker), errors.Is(err, transcode.ErrOtherVersion), errors.Is(err, transcode.ErrBusy):
		slog.Warn("a conversion stopped: no worker took its job", "error", err)
		return service.end(ctx, link, ConversionStopped)
	case errors.As(err, &failed):
		slog.Warn("a conversion stopped: its job failed", "why", failed.Reason)
		return service.end(ctx, link, service.whyFailed(ctx, link))
	case transcode.IsStoreError(err):
		return service.storeFailed(ctx, link)
	case held:
		return WaitAgain
	}
	slog.Warn("a segment could not be had", "error", err)
	return WaitAgain
}

// whyFailed is why a job of the playback failed, as the viewer is told: its
// film changed or went, else its conversion stopped.
func (service *Service) whyFailed(ctx context.Context, link Link) Refusal {
	state, err := collection.CopyState(ctx, service.Pool, link.Plan.CopyID, link.Plan.Token)
	switch {
	case err != nil:
		slog.Warn("a failed conversion's film could not be looked at", "error", err)
	case state == collection.CopyGone:
		return FilmGone
	case state == collection.CopyChanged:
		return FilmChanged
	}
	return ConversionStopped
}

// storeFailed waits out a made location that fails, until it has failed every
// request of the playback for StoreFailing; then the playback ends.
func (service *Service) storeFailed(ctx context.Context, link Link) error {
	var past bool
	err := service.Pool.QueryRow(ctx, `UPDATE playbacks SET store_failing_since = COALESCE(store_failing_since, now())
		WHERE id = $1::uuid RETURNING store_failing_since < now() - $2::bigint * interval '1 millisecond'`,
		link.PlaybackID, service.storeFailing().Milliseconds()).Scan(&past)
	if err != nil || !past {
		return WaitAgain
	}
	slog.Error("a conversion stopped: the made location kept failing")
	return service.end(ctx, link, ConversionStopped)
}

// storeAnswers forgets that the made location failed the playback.
func (service *Service) storeAnswers(ctx context.Context, link Link) {
	if !link.StoreFailing {
		return
	}
	if _, err := service.Pool.Exec(ctx, `UPDATE playbacks SET store_failing_since = NULL WHERE id = $1::uuid`, link.PlaybackID); err != nil {
		slog.Warn("forgetting that the made location failed a playback failed", "error", err)
	}
}

// end ends the playback why, and answers its link as an ended one.
func (service *Service) end(ctx context.Context, link Link, why Refusal) error {
	if err := service.EndBecause(ctx, link.PlaybackID, why); err != nil {
		slog.Warn("a playback whose conversion stopped could not be ended", "error", err)
		return WaitAgain
	}
	return Ended
}

// layout is the stream's layout, cut from its version's index as it is now,
// and the index's first keyframe. An index other than the one the playback was
// planned on ends the playback.
func (service *Service) layout(ctx context.Context, link Link, stream PlanStream) (spec.Layout, int64, error) {
	keyframes, end, err := collection.KeyframeIndex(ctx, service.Pool, stream.ReadingID)
	if err != nil {
		return spec.Layout{}, 0, WaitAgain
	}
	if len(keyframes) == 0 || indexDigest(keyframes, end) != stream.IndexDigest {
		slog.Warn("a conversion stopped: its film's keyframe index changed")
		return spec.Layout{}, 0, service.end(ctx, link, ConversionStopped)
	}
	layout, ok := spec.CopyLayout(keyframes, end-keyframes[0])
	if !ok {
		return spec.Layout{}, 0, service.end(ctx, link, ConversionStopped)
	}
	return layout, keyframes[0], nil
}

// segmentNumber reads "init" as -1, or a segment's number below count.
func segmentNumber(name string, count int) (int, bool) {
	if name == "init" {
		return -1, true
	}
	if name == "" || len(name) > 7 || strings.TrimLeft(name, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(name)
	return n, err == nil && n < count
}

func (service *Service) hold() time.Duration {
	if service.Hold > 0 {
		return service.Hold
	}
	return Hold
}

func (service *Service) storeFailing() time.Duration {
	if service.StoreFailing > 0 {
		return service.StoreFailing
	}
	return StoreFailing
}

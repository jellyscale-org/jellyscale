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
	"jellyscale/internal/store"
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
	cut, err := service.cut(ctx, link, stream)
	if err != nil {
		return "", err
	}
	return spec.Playlist(cut.layout), nil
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
	cut, err := service.cut(ctx, link, stream)
	if err != nil {
		return nil, err
	}
	n, ok := segmentNumber(segment, cut.layout.Count())
	if !ok {
		return nil, NotOffered
	}
	start := cut.layout.At(link.PositionMs*ticksPerMs - cut.firstKeyframe)
	// The viewer is the playback: only its own jobs count as its own, never another playback's of its device.
	viewer := transcode.Viewer{PlaySessionID: link.PlaybackID, UserID: link.ProfileID, DeviceID: link.PlaybackID, Item: compact(stream.ReadingID)}
	// The hold ends the wait, never the read of a segment found before it: the
	// read lives with the request.
	reading, cancel := context.WithCancel(ctx)
	held := time.AfterFunc(service.hold(), cancel)
	found, err := service.made(reading, stream, cut.fellBack, viewer, n, start)
	var failed transcode.FailedError
	if errors.As(err, &failed) && !cut.fellBack {
		// The job that failed may have found the index wrong under this very request.
		if now, known, cutErr := service.index(reading, stream); cutErr == nil && known && now.fellBack {
			found, err = service.made(reading, stream, true, viewer, n, start)
		}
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

// made is segment n of the stream (-1 its init). Once its index proved wrong,
// the copy's own segment is sent where it is stored, and the fallback's where
// not; each media segment leads with its own init, which a player takes as a
// new one, so either follows the other.
func (service *Service) made(ctx context.Context, stream PlanStream, fellBack bool, viewer transcode.Viewer, n, start int) (*transcode.StoredSegment, error) {
	// The segment asked for is what bounds how far ahead its job runs.
	if !fellBack {
		_, generation, err := service.Making.WatchFirst(ctx, viewer, stream.Hash, n)
		if err != nil {
			return nil, err
		}
		return service.Making.PlanSegment(ctx, stream.Spec, stream.Hash, generation, stream.OutputVersion, viewer, n, start)
	}
	fallback := stream.Fallback
	first, generation, err := service.Making.WatchFirst(ctx, viewer, fallback.Hash, n)
	if err != nil {
		return nil, err
	}
	if first {
		transcode.CountFallback()
		slog.Warn("a stream sent with its picture as it is goes on as an encode of the same codec: its film's keyframe index proved wrong",
			"version", stream.ReadingID, "codec", fallback.Spec.Recode, "playback", viewer.PlaySessionID)
	}
	// The copy's pieces are watched too, as they are sent: no removal takes them meanwhile.
	_, copied, err := service.Making.WatchFirst(ctx, viewer, stream.Hash, n)
	if err != nil {
		return nil, err
	}
	stored, err := service.Making.Stored(ctx, stream.Hash, copied, n)
	if err == nil {
		return service.withInit(ctx, stored, stream.Hash, copied, n)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	encoded, err := service.Making.PlanSegment(ctx, fallback.Spec, fallback.Hash, generation, stream.OutputVersion, viewer, n, start)
	if err != nil {
		return nil, err
	}
	return service.withInit(ctx, encoded, fallback.Hash, generation, n)
}

// withInit puts the init of the segments named hash, at a generation, in front of media segment n.
func (service *Service) withInit(ctx context.Context, segment *transcode.StoredSegment, hash string, generation, n int) (*transcode.StoredSegment, error) {
	if n < 0 {
		return segment, nil
	}
	init, err := service.Making.Init(ctx, hash, generation)
	if err != nil {
		segment.Close()
		return nil, err
	}
	segment.StartWith(init)
	return segment, nil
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
// film changed or went, else its conversion stopped. A made location that failed
// the job is recorded as the cause, so the next Play says cannot-convert-now.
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
	if hash := link.Plan.Streams[pictureStream].Hash; service.storeCaused(ctx, hash, link.PlaybackID) {
		service.noteSlowEnd(ctx, hash, "store")
	}
	return ConversionStopped
}

// storeCaused says whether the playback's own job ended within the store-failure window because the made location could
// not keep up. A helper's failure or another playback's job speaks for neither: only the job this playback waited on.
func (service *Service) storeCaused(ctx context.Context, hash, playSessionID string) bool {
	var cause string
	err := service.Pool.QueryRow(ctx, `SELECT j.slow_cause FROM transcode_jobs j
		JOIN transcode_viewers v ON v.job_id = j.id AND v.spec_hash = j.spec_hash
		WHERE j.spec_hash = $1 AND j.state = 'failed' AND NOT j.helper
			AND v.play_session_id = $3
			AND j.ended_at > now() - $2::bigint * interval '1 millisecond'
		ORDER BY j.ended_at DESC LIMIT 1`,
		hash, service.storeFailing().Milliseconds(), playSessionID).Scan(&cause)
	return err == nil && cause == "store"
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
	service.noteSlowEnd(ctx, link.Plan.Streams[pictureStream].Hash, "store")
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

// streamCut is how a stream is cut into segments, from the index its playback was planned on.
type streamCut struct {
	layout        spec.Layout
	firstKeyframe int64
	// fellBack says a job found that index wrong since: the stream goes on as its fallback, cut the same way.
	fellBack bool
}

// cut is the stream's cut, from its version's index as it is now. An index
// other than the one the playback was planned on ends the playback. A
// re-encoded stream is cut on the fixed grid over its length, which no index
// can change.
func (service *Service) cut(ctx context.Context, link Link, stream PlanStream) (streamCut, error) {
	if stream.Reencoded {
		// The output's own start is where the film's picture starts, as a copy's
		// is its first keyframe: the plan's stream start and its grid agree.
		return streamCut{layout: spec.EncodedLayout(stream.LengthMs * ticksPerMs), firstKeyframe: stream.StreamStartMs * ticksPerMs}, nil
	}
	cut, known, err := service.index(ctx, stream)
	if err != nil {
		return streamCut{}, WaitAgain
	}
	if !known {
		slog.Warn("a conversion stopped: its film's keyframe index changed")
		return streamCut{}, service.end(ctx, link, ConversionStopped)
	}
	return cut, nil
}

// index cuts the stream from the index it was planned on: the version's, or,
// once a job found it wrong, the same index set aside, when the stream has a
// fallback to go on with. known is false when neither is that index.
func (service *Service) index(ctx context.Context, stream PlanStream) (cut streamCut, known bool, err error) {
	keyframes, end, err := collection.KeyframeIndex(ctx, service.Pool, stream.ReadingID)
	if err != nil {
		return streamCut{}, false, err
	}
	if len(keyframes) == 0 && stream.Fallback != nil {
		cut.fellBack = true
		keyframes, end, err = collection.DroppedKeyframeIndex(ctx, service.Pool, stream.ReadingID)
		if err != nil {
			return streamCut{}, false, err
		}
	}
	if len(keyframes) == 0 || indexDigest(keyframes, end) != stream.IndexDigest {
		return streamCut{}, false, nil
	}
	layout, ok := spec.CopyLayout(keyframes, end-keyframes[0])
	if !ok {
		return streamCut{}, false, nil
	}
	cut.layout, cut.firstKeyframe = layout, keyframes[0]
	return cut, true, nil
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

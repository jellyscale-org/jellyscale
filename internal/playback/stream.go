package playback

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/transcode"
)

// Playlist is a converted playback's multivariant playlist. It opens at the
// playback's start, unless that is the stream's own start or before it: a
// negative offset would count from the end.
func (service *Service) Playlist(link Link) (string, error) {
	if link.Plan.isSeparateAudio() {
		if _, ok := link.Plan.Streams[videoStream]; !ok {
			return "", NotOffered
		}
		return formatSeparateMasterPlaylist(link.Plan), nil
	}
	active := link.Plan.activeStream()
	stream, ok := link.Plan.Streams[active]
	if !ok {
		return "", NotOffered
	}
	var out strings.Builder
	out.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	if offset := link.Plan.StartMs - stream.StreamStartMs; offset > 0 {
		fmt.Fprintf(&out, "#EXT-X-START:TIME-OFFSET=%.3f,PRECISE=YES\n", float64(offset)/1000)
	}
	fmt.Fprintf(&out, "#EXT-X-STREAM-INF:%s\n%s/index.m3u8\n", stream.Variant, active)
	return out.String(), nil
}

// StreamPlaylist is one stream's playlist, cut from the index its playback was
// planned on.
func isActiveOrAudioStream(plan Plan, name string, stream PlanStream) bool {
	if plan.isSeparateAudio() && stream.Spec.AudioOnly {
		return true
	}
	return name == plan.activeStream()
}

// fallbackAllowed reports whether a stream carries a copy-to-re-encode fallback
// that is safe to run. A Dolby Vision picture with no base layer (profile 5 or
// compatibility 0) must never fall back to a re-encode, even on a plan
// recorded by an older replica.
func fallbackAllowed(stream PlanStream) bool {
	return stream.Fallback != nil && (stream.Fallback.Source == nil || !stream.Fallback.Source.HasNoBaseLayerDolbyVision())
}

func (service *Service) StreamPlaylist(ctx context.Context, link Link, name string) (string, error) {
	stream, ok := link.Plan.Streams[name]
	if !ok {
		return "", NotOffered
	}
	if !isActiveOrAudioStream(link.Plan, name, stream) {
		return "", StreamMoved
	}
	cut, err := service.cut(ctx, link, stream)
	if err != nil {
		return "", err
	}
	if cut.fellBack && fallbackAllowed(stream) && !link.FallbackRecorded {
		service.recordFallback(ctx, link, stream)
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
func countSegmentRefusalErr(ctx context.Context, err error) {
	switch {
	case errors.Is(err, WaitAgain):
		transcode.RecordSegmentRefusal(ctx, "unavailable")
	case errors.Is(err, Ended):
		transcode.RecordSegmentRefusal(ctx, "playback_ended")
	case errors.Is(err, StreamMoved):
		transcode.RecordSegmentRefusal(ctx, "stream_moved")
	case errors.Is(err, NotOffered):
		transcode.RecordSegmentRefusal(ctx, "not_offered")
	}
}

func (service *Service) Segment(ctx context.Context, link Link, name, segment string) (*Segment, error) {
	stream, ok := link.Plan.Streams[name]
	if !ok {
		transcode.RecordSegmentRefusal(ctx, "not_offered")
		return nil, NotOffered
	}
	// A retired rendition stream (after an in-session stream move) answers
	// stream-moved (409) for every request (media segment, init segment, and
	// retired playlist) so players reload main.m3u8 and resume cleanly.
	if !isActiveOrAudioStream(link.Plan, name, stream) {
		transcode.RecordSegmentRefusal(ctx, "stream_moved")
		return nil, StreamMoved
	}
	cut, err := service.cut(ctx, link, stream)
	if err != nil {
		countSegmentRefusalErr(ctx, err)
		return nil, err
	}
	n, ok := segmentNumber(segment, cut.layout.Count())
	if !ok {
		transcode.RecordSegmentRefusal(ctx, "not_offered")
		return nil, NotOffered
	}
	start := cut.layout.At(link.PositionMs*ticksPerMs - cut.firstKeyframe)
	// The viewer is the playback: only its own jobs count as its own, never another playback's of its device.
	viewer := transcode.Viewer{PlaySessionID: link.PlaybackID, UserID: link.ProfileID, DeviceID: link.PlaybackID, Item: compact(stream.ReadingID)}
	// The hold ends the wait, never the read of a segment found before it: the
	// read lives with the request.
	reading, cancel := context.WithCancel(ctx)
	ask := segmentAsk{begin: time.Now(), expired: make(chan struct{})}
	held := time.AfterFunc(service.hold(), func() {
		close(ask.expired)
		cancel()
	})
	// An ask for a re-encode that waits is noted on its playback, for the operator's
	// figures only. No report judges a copy, so nothing would read the note of one.
	if stream.Reencoded {
		defer service.watchHold(ctx, link.PlaybackID)()
	}
	if cut.fellBack && fallbackAllowed(stream) && !link.FallbackRecorded {
		service.recordFallback(ctx, link, stream)
	}
	// Only when every live worker is at audioBound and this reported active
	// audio stream has neither a running job nor the requested segment stored,
	// leave any unselected audio stream first so a leftover request for an
	// abandoned track cannot keep the slot. When there is room or a segment is
	// already stored, concurrent overlap with an incoming track proceeds
	// undisturbed.
	if link.Plan.isSeparateAudio() && stream.Spec.AudioOnly && !cut.fellBack {
		if full, fErr := service.Making.AudioBoundFull(reading, stream.Hash, stream.OutputVersion); fErr == nil && full {
			if _, gen, wErr := service.Making.WatchFirst(reading, viewer, stream.Hash, n); wErr == nil {
				if stored, sErr := service.Making.Stored(reading, stream.Hash, gen, n); sErr == nil {
					if held.Stop() {
						service.storeAnswers(ctx, link)
						return &Segment{StoredSegment: stored, cancel: cancel}, nil
					}
					stored.Close()
					cancel()
					transcode.RecordSegmentRefusal(ctx, "unavailable")
					return nil, WaitAgain
				} else if errors.Is(sErr, store.ErrNotFound) {
					if _, stopErr := service.stopUnselectedAudio(reading, link.PlaybackID, name); stopErr != nil {
						slog.Warn("leaving unselected audio streams at audio bound failed", "playback", link.PlaybackID, "stream", name, "error", stopErr)
					}
				}
			} else if errors.Is(wErr, transcode.ErrStopped) {
				held.Stop()
				cancel()
				return nil, Ended
			}
		}
	}
	found, activeStream, err := service.madeStream(ctx, reading, link.PlaybackID, name, stream, cut.fellBack && fallbackAllowed(stream), viewer, n, start)
	for attempts := 0; attempts < 3 && errors.Is(err, transcode.ErrBusy) && reading.Err() == nil && link.Plan.isSeparateAudio() && stream.Spec.AudioOnly; attempts++ {
		stopped, stopErr := service.stopUnselectedAudio(reading, link.PlaybackID, name)
		if stopErr != nil || !stopped {
			break
		}
		transcode.ResetSegmentRefusal(ctx)
		found, activeStream, err = service.madeStream(ctx, reading, link.PlaybackID, name, stream, cut.fellBack && fallbackAllowed(stream), viewer, n, start)
	}
	var failed transcode.FailedError
	if errors.As(err, &failed) && !cut.fellBack && fallbackAllowed(stream) {
		// The job that failed may have found the index wrong under this very request.
		if now, known, cutErr := service.index(reading, stream, true); cutErr == nil && known && now.fellBack {
			if !link.FallbackRecorded {
				service.recordFallback(ctx, link, stream)
			}
			transcode.ResetSegmentRefusal(ctx)
			found, activeStream, err = service.madeStream(ctx, reading, link.PlaybackID, name, stream, true, viewer, n, start)
		}
	}
	if err == nil && held.Stop() {
		service.storeAnswers(ctx, link)
		return &Segment{StoredSegment: found, cancel: cancel}, nil
	}
	cancel()
	if err == nil {
		found.Close()
		if retired, _ := service.streamRetired(ctx, link.PlaybackID, name); retired {
			transcode.RecordSegmentRefusal(ctx, "stream_moved")
			return nil, StreamMoved
		}
		transcode.RecordSegmentRefusal(ctx, "unavailable")
		return nil, WaitAgain
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, service.segmentFailed(ctx, link, name, activeStream, ask, err)
}

// made is segment n of the stream (-1 its init). Once its index proved wrong,
// the copy's own segment is sent where it is stored, and the fallback's where
// not; each media segment leads with its own init, which a player takes as a
// new one, so either follows the other.
func (service *Service) made(ctx context.Context, stream PlanStream, fellBack bool, viewer transcode.Viewer, n, start int) (*transcode.StoredSegment, error) {
	seg, _, err := service.madeStream(ctx, ctx, "", "", stream, fellBack, viewer, n, start)
	return seg, err
}

// madeStream is made, returning the stream actually served (which differs when
// a lost prepared rendition pins itself to its live equivalent).
func (service *Service) madeStream(dbCtx, ctx context.Context, playbackID, streamName string, stream PlanStream, fellBack bool, viewer transcode.Viewer, n, start int) (*transcode.StoredSegment, PlanStream, error) {
	// The segment asked for is what bounds how far ahead its job runs.
	if !fellBack {
		_, generation, err := service.Making.WatchFirst(ctx, viewer, stream.Hash, n)
		if err != nil {
			return nil, stream, err
		}
		switchedGen := false
		if stream.Spec.Prepared || stream.Spec.AudioOnly {
			stored, sErr := service.Making.Stored(ctx, stream.Hash, generation, n)
			if sErr == nil {
				if stream.Reencoded || stream.Spec.AudioOnly {
					service.keepAhead(ctx, stream, generation, viewer, n)
				}
				return stored, stream, nil
			}
			if !errors.Is(sErr, store.ErrNotFound) {
				return nil, stream, sErr
			}
			if nextGen, reset := service.Making.ConfirmAndResetLostPrepared(ctx, stream.Hash, generation, n); reset {
				generation = nextGen
				switchedGen = true
			}
			if stream.Spec.Prepared && !stream.Spec.AudioOnly && service.Pool != nil {
				if whole, wErr := transcode.PreparedWhole(ctx, service.Pool, stream.Hash); wErr == nil && !whole {
					if liveSeg, liveStream, ok, lErr := service.preparedLiveFallback(dbCtx, ctx, playbackID, streamName, stream, viewer, n, start); ok {
						return liveSeg, liveStream, lErr
					}
				}
			}
		}
		found, err := service.Making.PlanSegment(ctx, stream.Spec, stream.Hash, generation, stream.OutputVersion, viewer, n, start)
		if err != nil {
			return nil, stream, err
		}
		if stream.Reencoded && !stream.Spec.AudioOnly {
			service.keepAhead(ctx, stream, generation, viewer, n)
		}
		if stream.PreparedFallback || switchedGen {
			found, err = service.withInit(ctx, found, stream.Hash, generation, n)
		}
		return found, stream, err
	}
	fallback := stream.Fallback
	first, generation, err := service.Making.WatchFirst(ctx, viewer, fallback.Hash, n)
	if err != nil {
		return nil, stream, err
	}
	if first {
		transcode.CountFallback()
		service.logFallback(stream, viewer.PlaySessionID, fallbackDetails(stream, nil))
	}
	// The copy's pieces are watched too, as they are sent: no removal takes them meanwhile.
	_, copied, err := service.Making.WatchFirst(ctx, viewer, stream.Hash, n)
	if err != nil {
		return nil, stream, err
	}
	stored, err := service.Making.Stored(ctx, stream.Hash, copied, n)
	if err == nil {
		seg, err := service.withInit(ctx, stored, stream.Hash, copied, n)
		return seg, stream, err
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, stream, err
	}
	encoded, err := service.Making.PlanSegment(ctx, fallback.Spec, fallback.Hash, generation, stream.OutputVersion, viewer, n, start)
	if err != nil {
		return nil, stream, err
	}
	seg, err := service.withInit(ctx, encoded, fallback.Hash, generation, n)
	return seg, stream, err
}

// preparedLiveFallback pins and serves the live equivalent (Prepared = false)
// under its own hash when a prepared rendition's stored segments are missing
// and no worker can hold the slower prepared preset as a viewer job. Pinning
// plan.streams[streamName] keeps fallBehind, whyFailed, and future segment
// requests on the live hash (never mixing raw prepared fragments after a live
// init). It never writes live-preset bytes under the prepared hash, and
// prepends the live stream's init segment so decoders switch cleanly.
func (service *Service) preparedLiveFallback(dbCtx, ctx context.Context, playbackID, streamName string, stream PlanStream, viewer transcode.Viewer, n, start int) (*transcode.StoredSegment, PlanStream, bool, error) {
	if stream.Spec.AudioOnly || stream.OutputVersion != spec.OutputVersion {
		// Never overwrite an old-version prepared stream in place with a hash
		// computed under this build's output version. Let PlanSegment use a
		// live worker of the stream's version if one remains, or return
		// ErrOtherVersion so handleSegmentFailed escalates cleanly or stops
		// with no_worker_of_output_version.
		return nil, stream, false, nil
	}
	live := stream.Spec
	live.Prepared = false
	adm, err := service.Making.LookAt(ctx, stream.Spec, start, viewer.UserID, viewer.DeviceID)
	if err != nil {
		return nil, stream, false, nil
	}
	slow := adm.Reason == spec.NoWorkerHoldsIt && !adm.Joining && !adm.UnconfirmedRehearsal
	memShort := !adm.Joining && adm.Reason == spec.NoWorkerHasTheMemory && preparedNeedsMoreMemory(stream.Spec, live)
	if !slow && !memShort {
		return nil, stream, false, nil
	}
	liveHash := live.Hash()
	liveStream := stream
	liveStream.Spec, liveStream.Hash, liveStream.PreparedFallback = live, liveHash, true
	service.pinPreparedLiveFallback(dbCtx, playbackID, streamName, liveStream)
	first, liveGen, err := service.Making.WatchFirst(ctx, viewer, liveHash, n)
	if err != nil {
		return nil, liveStream, true, err
	}
	if first {
		slog.Info("a prepared rendition's segments are missing and no worker holds its viewer job; serving the live conversion",
			"prepared_spec", stream.Hash, "live_spec", liveHash, "playback", viewer.PlaySessionID, "reason", adm.Reason)
	}
	encoded, err := service.Making.PlanSegment(ctx, live, liveHash, liveGen, stream.OutputVersion, viewer, n, start)
	if err != nil {
		return nil, liveStream, true, err
	}
	if stream.Reencoded && !stream.Spec.AudioOnly {
		service.keepAhead(ctx, liveStream, liveGen, viewer, n)
	}
	seg, err := service.withInit(ctx, encoded, liveHash, liveGen, n)
	return seg, liveStream, true, err
}

// pinPreparedLiveFallback atomically replaces plan.streams[streamName] with
// liveStream while it is still pinned to a prepared spec so subsequent segment
// requests, fallBehind, and whyFailed all follow the active live hash.
func (service *Service) pinPreparedLiveFallback(ctx context.Context, playbackID, streamName string, liveStream PlanStream) {
	if service.Pool == nil || playbackID == "" || streamName == "" {
		return
	}
	raw, err := json.Marshal(liveStream)
	if err != nil {
		slog.Warn("encoding live fallback plan stream failed", "playback", playbackID, "stream", streamName, "error", err)
		return
	}
	dbCtx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	if _, err := service.Pool.Exec(dbCtx, `UPDATE playbacks
		SET plan = jsonb_set(plan, ARRAY['streams', $2], $3::jsonb)
		WHERE id = $1::uuid AND ended_at IS NULL
			AND COALESCE((plan->'streams'->$2->'spec'->>'Prepared')::boolean, false)`,
		playbackID, streamName, raw); err != nil {
		slog.Warn("pinning prepared playback to live fallback failed", "playback", playbackID, "stream", streamName, "live_spec", liveStream.Hash, "error", err)
	}
}

// keepAheadWait bounds a keep-ahead, which has no request to bound it.
const keepAheadWait = 15 * time.Second

// keepAhead has a helper queued ahead of a viewer where what is made ends within
// the lead of segment n (transcode.KeepAhead), or, where no worker has the room for
// one and the viewer is inside the fall-behind window of the made film's end, the
// viewer's own job. It runs beside the ask, one at a time for a stream of a playback:
// a segment found is sent when it is found, and never held up, or turned into a wait,
// by the placement locks keep-ahead may wait on. A job not queued here is queued by a
// later ask, or the viewer's job is started by the ask that finds the segment missing.
func (service *Service) keepAhead(ctx context.Context, stream PlanStream, generation int, viewer transcode.Viewer, n int) {
	if n < 0 {
		return // The init is no place in the film.
	}
	key := viewer.PlaySessionID + "/" + stream.Hash
	if _, running := service.keeping.LoadOrStore(key, struct{}{}); running {
		return
	}
	ctx, cancel := context.WithTimeout(transcode.WithoutSegmentRefusal(context.WithoutCancel(ctx)), keepAheadWait)
	go func() {
		defer cancel()
		defer service.keeping.Delete(key)
		if err := service.queueAhead(ctx, stream, generation, viewer, n); err != nil {
			slog.Warn("queueing a conversion ahead of a playback failed", "playback", viewer.PlaySessionID, "error", err)
		}
	}()
}

// queueAhead is keepAhead's work. It counts the stream's pieces on the cut they are made on: sound beside a copied
// picture is cut on the film's keyframes, so it has fewer pieces than the fixed grid.
func (service *Service) queueAhead(ctx context.Context, stream PlanStream, generation int, viewer transcode.Viewer, n int) error {
	layout := spec.EncodedLayout(stream.LengthMs * ticksPerMs)
	if stream.IndexDigest != "" {
		// An index that is no longer the one planned on queues nothing; the ask for a missing piece deals with it.
		cut, known, err := service.index(ctx, stream, true)
		if err != nil || !known {
			return err
		}
		layout = cut.layout
	}
	return service.Making.KeepAhead(ctx, stream.Spec, stream.Hash, generation, stream.OutputVersion, layout, viewer, n)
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

// streamRetired reports whether a live playback has moved its active stream off
// streamName since the request started.
func (service *Service) streamRetired(ctx context.Context, playbackID, streamName string) (bool, error) {
	if service.Pool == nil || playbackID == "" || streamName == "" {
		return false, nil
	}
	var planRaw []byte
	if err := service.Pool.QueryRow(ctx, `SELECT plan FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, playbackID).Scan(&planRaw); err != nil {
		return false, err
	}
	var plan Plan
	if err := json.Unmarshal(planRaw, &plan); err != nil {
		return false, err
	}
	if s, ok := plan.Streams[streamName]; ok {
		return !isActiveOrAudioStream(plan, streamName, s), nil
	}
	return plan.activeStream() != streamName, nil
}

// isActiveAudioStream reports whether streamName is the active audio rendition
// for a separate-audio playback (falling back to the default plan member when
// the client has not reported an active rendition yet).
func (service *Service) isActiveAudioStream(ctx context.Context, link Link, streamName string) bool {
	if service.Pool == nil || link.PlaybackID == "" {
		return false
	}
	var trackID, rendID *string
	if err := service.Pool.QueryRow(ctx, `SELECT delivered_audio_track_id, delivered_hls_rendition_id
		FROM playbacks WHERE id = $1::uuid`, link.PlaybackID).Scan(&trackID, &rendID); err != nil {
		return false
	}
	var t, r string
	if trackID != nil {
		t = *trackID
	}
	if rendID != nil {
		r = *rendID
	}
	if member, ok := findPlanAudioMember(link.Plan, t, r); ok {
		return member.Stream == streamName
	}
	if member, ok := defaultPlanAudioMember(link.Plan); ok {
		return member.Stream == streamName
	}
	return false
}

// segmentFailed is what a segment that could not be had means for its playback.
// What the server cannot make or read for now is waited out within the playback's
// recovery budget; what no wait will mend ends the playback at once. A failure
// on a non-active alternate audio rendition fails only that stream so video and
// the active audio track continue undisturbed.
func (service *Service) segmentFailed(ctx context.Context, link Link, streamName string, stream PlanStream, ask segmentAsk, err error) error {
	// Transcode already counts these four reasons in jellyscale_segment_requests_refused_total.
	alreadyCounted := errors.Is(err, transcode.ErrStopped) ||
		errors.Is(err, transcode.ErrNoWorker) ||
		errors.Is(err, transcode.ErrOtherVersion) ||
		errors.Is(err, transcode.ErrBusy)
	ret := service.handleSegmentFailed(ctx, link, streamName, stream, ask, err)
	if !alreadyCounted {
		countSegmentRefusalErr(ctx, ret)
	}
	return ret
}

func otherVersionLogAttrs(link Link, streamName string, stream PlanStream, err error) []any {
	jobVersion := stream.OutputVersion
	var workerVersions []int
	var ov transcode.OtherVersionError
	if errors.As(err, &ov) {
		if ov.JobVersion > 0 {
			jobVersion = ov.JobVersion
		}
		workerVersions = ov.WorkerVersions
	}
	attrs := []any{
		"playback", link.PlaybackID,
		"stream", streamName,
		"spec", stream.Hash,
		"job_output_version", jobVersion,
		"replica_output_version", spec.OutputVersion,
	}
	if len(workerVersions) > 0 {
		attrs = append(attrs, "worker_output_versions", workerVersions)
	}
	return attrs
}

func (service *Service) handleSegmentFailed(ctx context.Context, link Link, streamName string, stream PlanStream, ask segmentAsk, err error) error {
	if retired, _ := service.streamRetired(ctx, link.PlaybackID, streamName); retired {
		return StreamMoved
	}
	if link.Plan.isSeparateAudio() && stream.Spec.AudioOnly && !service.isActiveAudioStream(ctx, link, streamName) {
		var failed transcode.FailedError
		switch {
		case errors.Is(err, transcode.ErrStopped):
			return Ended
		case errors.Is(err, transcode.ErrOtherVersion):
			attrs := append(otherVersionLogAttrs(link, streamName, stream, err), "error", err)
			service.log().Warn("an alternate audio rendition could not start: no worker of its output version is running", attrs...)
			return NotOffered
		case errors.As(err, &failed):
			slog.Warn("an alternate audio rendition failed; keeping playback alive", "playback", link.PlaybackID, "stream", streamName, "why", failed.Reason)
			return NotOffered
		case errors.Is(err, transcode.ErrSuperseded):
			return service.heldBack(ctx, err)
		default:
			return WaitAgain
		}
	}
	var failed transcode.FailedError
	switch {
	case errors.Is(err, transcode.ErrStopped):
		return Ended
	case errors.Is(err, transcode.ErrOtherVersion):
		attrs := otherVersionLogAttrs(link, streamName, stream, err)
		escalated, applied, locked, escErr := service.escalate(ctx, link, bottleneckWorkerLost, jobOutputVersionMismatch)
		if errors.Is(escErr, Ended) {
			return Ended
		}
		if errors.Is(escErr, WaitAgain) {
			return WaitAgain
		}
		if escErr != nil {
			service.log().Warn("escalating a playback with no compatible worker failed", append(slices.Clone(attrs), "error", escErr)...)
		}
		if escalated {
			if applied {
				service.recordRecovery(recoveryEscalated, link.PlaybackID, jobOutputVersionMismatch, 0)
				service.log().Warn("a playback moved to a new rendition stream after an output-version mismatch", attrs...)
			}
			return StreamMoved
		}
		endCause := jobOutputVersionMismatch
		if locked {
			endCause = renditionLockedUnsustainable
		}
		service.log().Warn("a conversion stopped: no worker of the job's output version is running", append(slices.Clone(attrs), "error", err)...)
		return service.end(ctx, link, ConversionStopped, endCause)
	case errors.Is(err, transcode.ErrNoWorker):
		return service.waitOut(ctx, link, streamName, ask, noWorkerTook, bottleneckWorkerLost, true, func() {
			slog.Warn("a conversion stopped: no worker took its job", "error", err)
		})
	case errors.Is(err, transcode.ErrBusy):
		return service.waitOut(ctx, link, streamName, ask, noWorkerTook, bottleneckStarvation, false, func() {
			slog.Warn("a conversion stopped: no worker took its job", "error", err)
		})
	case errors.As(err, &failed):
		slog.Warn("a conversion stopped: its job failed", "why", failed.Reason)
		why, storeHash := service.whyFailed(ctx, link, stream)
		if storeHash != "" {
			escalated, applied, locked, escErr := service.escalate(ctx, link, bottleneckStore, storeSlow)
			if errors.Is(escErr, Ended) {
				return Ended
			}
			if errors.Is(escErr, WaitAgain) {
				return WaitAgain
			}
			if escErr != nil {
				slog.Warn("escalating a store-bound failed playback failed", "playback", link.PlaybackID, "error", escErr)
			}
			if escalated {
				if applied {
					service.recordRecovery(recoveryEscalated, link.PlaybackID, storeSlow, 0)
				}
				return StreamMoved
			}
			endCause := storeSlow
			if locked {
				endCause = renditionLockedUnsustainable
			}
			return service.endWith(ctx, link, why, endCause, func() { service.noteSlowEnd(ctx, storeHash, "store") })
		}
		if why == ConversionStopped {
			escalated, applied, locked, escErr := service.escalate(ctx, link, bottleneckWorkerLost, jobFailed)
			if errors.Is(escErr, Ended) {
				return Ended
			}
			if errors.Is(escErr, WaitAgain) {
				return WaitAgain
			}
			if escErr != nil {
				slog.Warn("escalating a failed playback failed", "playback", link.PlaybackID, "error", escErr)
			}
			if escalated {
				if applied {
					service.recordRecovery(recoveryEscalated, link.PlaybackID, jobFailed, 0)
				}
				return StreamMoved
			}
			endCause := jobFailed
			if locked {
				endCause = renditionLockedUnsustainable
			}
			return service.end(ctx, link, why, endCause)
		}
		return service.end(ctx, link, why, causeOf(why))
	case transcode.IsStoreError(err):
		return service.waitOut(ctx, link, streamName, ask, storeKeptFailing, bottleneckStore, false, func() {
			slog.Error("a conversion stopped: the made location kept failing")
			service.noteSlowEnd(ctx, stream.Hash, "store")
		})
	case errors.Is(err, transcode.ErrSuperseded): // The viewer seeked on: the player asks again where it landed.
		return service.heldBack(ctx, err)
	}
	select {
	case <-ask.expired: // The wait that ran out is the player's to ask again.
	default:
		slog.Warn("a segment could not be had", "error", err)
	}
	return WaitAgain
}

// heldBack holds a request the viewer left behind (err is what transcode answered it with) until its client is told to
// ask again. It is held on the request's own context, which only its client's leaving ends, and not on the wait for a
// segment that the hold bounds: a client that asks again at once, as it is told to, would replace the job of the
// viewer's later ask before that job made its first segment, however long the encoder takes to make one.
func (service *Service) heldBack(ctx context.Context, err error) error {
	var left transcode.SupersededError
	if errors.As(err, &left) {
		if err := service.Making.HoldBack(ctx, left); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Warn("a segment could not be had", "error", err)
		}
	}
	return WaitAgain
}

// whyFailed is why a job of the playback failed, as the viewer is told: its
// film changed or went, else its conversion stopped. storeHash is the spec hash
// when the playback's own job ended because the made location failed or could
// not keep up, so the next Play answers cannot-convert-now.
func (service *Service) whyFailed(ctx context.Context, link Link, stream PlanStream) (Refusal, string) {
	state, err := collection.CopyState(ctx, service.Pool, link.Plan.CopyID, link.Plan.Token)
	// Looked at after the state is read: the record keeps a move and the next Play
	// off a gone file, and leaves what this playback is told as it was.
	if service.Look != nil && state == collection.CopyHere {
		bounded, cancel := context.WithTimeout(ctx, cmp.Or(service.LookBound, lookBound))
		service.Look(bounded, link.Plan.CopyID)
		cancel()
	}
	switch {
	case err != nil:
		slog.Warn("a failed conversion's film could not be looked at", "error", err)
	case state == collection.CopyGone:
		return FilmGone, ""
	case state == collection.CopyChanged:
		return FilmChanged, ""
	}
	if service.Making == nil {
		return ConversionStopped, ""
	}
	hashes := []string{stream.Hash}
	if stream.Fallback != nil && stream.Fallback.Hash != "" {
		hashes = append(hashes, stream.Fallback.Hash)
	}
	if video, ok := primaryVideoStream(link.Plan); ok && video.Hash != "" && video.Hash != stream.Hash {
		hashes = append(hashes, video.Hash)
		if video.Fallback != nil && video.Fallback.Hash != "" {
			hashes = append(hashes, video.Fallback.Hash)
		}
	}
	if hash, ok := service.Making.StoreCaused(ctx, link.PlaybackID, hashes...); ok {
		return ConversionStopped, hash
	}
	return ConversionStopped, ""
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

// end ends the playback why, for the cause the operator's log names, and
// answers its link as an ended one.
func (service *Service) end(ctx context.Context, link Link, why Refusal, because cause) error {
	return service.endWith(ctx, link, why, because, nil)
}

func (service *Service) endWith(ctx context.Context, link Link, why Refusal, because cause, beforeStop func()) error {
	if _, err := service.endBecause(ctx, link.PlaybackID, why, because, beforeStop); err != nil {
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
	if stream.Reencoded || (stream.Spec.AudioOnly && stream.IndexDigest == "") {
		// The output's own start is where the film's picture starts, as a copy's
		// is its first keyframe: the plan's stream start and its grid agree.
		return streamCut{layout: spec.EncodedLayout(stream.LengthMs * ticksPerMs), firstKeyframe: stream.StreamStartMs * ticksPerMs}, nil
	}
	allowDropped := fallbackAllowed(stream)
	if stream.Spec.AudioOnly {
		if video, ok := link.Plan.Streams[videoStream]; ok && fallbackAllowed(video) {
			allowDropped = true
		}
	}
	var cut streamCut
	var known bool
	err := service.readAgain(ctx, func() (err error) {
		cut, known, err = service.index(ctx, stream, allowDropped)
		return err
	})
	if err != nil {
		if ctx.Err() != nil {
			return streamCut{}, ctx.Err()
		}
		if errors.Is(err, context.Canceled) {
			return streamCut{}, err
		}
		return streamCut{}, WaitAgain
	}
	if !known {
		slog.Warn("a conversion stopped: its film's keyframe index changed")
		return streamCut{}, service.end(ctx, link, ConversionStopped, indexChanged)
	}
	return cut, nil
}

// index cuts the stream from the index it was planned on: the version's, or,
// once a job found it wrong, the same index set aside, when the stream (or its
// paired video stream) has a fallback to go on with. known is false when
// neither is that index.
func (service *Service) index(ctx context.Context, stream PlanStream, allowDropped bool) (cut streamCut, known bool, err error) {
	if allowDropped && stream.Fallback != nil && !fallbackAllowed(stream) {
		allowDropped = false
	}
	keyframes, end, err := collection.KeyframeIndex(ctx, service.Pool, stream.ReadingID)
	if err != nil {
		return streamCut{}, false, err
	}
	if len(keyframes) == 0 && allowDropped {
		if (stream.Fallback == nil || stream.Fallback.Source == nil) && service.Pool != nil && idShape.MatchString(stream.ReadingID) {
			var readingRaw []byte
			err := service.Pool.QueryRow(ctx, `SELECT tracks FROM readings WHERE id = $1::uuid`, stream.ReadingID).Scan(&readingRaw)
			if errors.Is(err, pgx.ErrNoRows) {
				return streamCut{}, false, nil
			}
			if err != nil {
				return streamCut{}, false, err
			}
			var reading media.Reading
			if err := json.Unmarshal(readingRaw, &reading); err != nil {
				return streamCut{}, false, err
			}
			if reading.Picture != nil && reading.Picture.HasNoBaseLayerDolbyVision() {
				return streamCut{}, false, nil
			}
		}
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

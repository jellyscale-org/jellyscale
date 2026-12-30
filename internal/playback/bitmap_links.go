package playback

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/transcode"
)

// BitmapManifest opens the manifest of the cues of picture subtitle trackID, which the
// stored plan gives to the app as bitmap cues. It answers at once: a manifest being
// extracted by a live worker is SubtitlePending, and other transient failures are WaitAgain.
func (service *Service) BitmapManifest(ctx context.Context, link Link, trackID string) (io.ReadCloser, error) {
	stream, err := service.bitmapStream(link, trackID)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	body, err := service.Making.OpenBitmapManifestAt(ctx, link.TitleID, link.Plan.CopyID, link.Plan.Token, stream, link.PositionMs)
	if ctx.Err() == nil {
		outcome := "served"
		switch {
		case errors.Is(err, transcode.ErrNotYetRead):
			outcome = "pending"
		case err != nil:
			outcome = "failed"
		}
		transcode.ObserveSubtitleWait("bitmap", outcome, time.Since(started))
	}
	return body, bitmapRefusal(ctx, err)
}

// BitmapWindow opens the pack of one window of the same cues, and its size.
func (service *Service) BitmapWindow(ctx context.Context, link Link, trackID string, window int) (io.ReadCloser, int64, error) {
	stream, err := service.bitmapStream(link, trackID)
	if err != nil {
		return nil, 0, err
	}
	body, size, err := service.Making.OpenBitmapWindow(ctx, link.TitleID, link.Plan.CopyID, link.Plan.Token, stream, window)
	return body, size, bitmapRefusal(ctx, err)
}

// bitmapStream is the stream in the copy of the picture subtitle the plan gives as cues
// under trackID. A track the playback does not list is TrackNotFound; one it lists but
// the plan does not give as cues is TrackUnavailable; an older plan, or a role that can't
// serve the cues, does not offer them.
func (service *Service) bitmapStream(link Link, trackID string) (int, error) {
	if _, _, _, ok := collection.ParseTrackID(trackID); !ok {
		return 0, TrackNotFound
	}
	if !link.Plan.bitmapOffered() {
		return 0, NotOffered
	}
	if !slices.Contains(link.Plan.SubtitleTracks, trackID) {
		return 0, TrackNotFound
	}
	stream, offered := link.Plan.Bitmap[trackID]
	if !offered {
		return 0, TrackUnavailable
	}
	if service.Making == nil {
		slog.Error("bitmap cues were asked of a role that can't serve them")
		return 0, NotOffered
	}
	return stream, nil
}

// bitmapOffered reports whether bitmap cues were offered on this playback,
// preserving backward compatibility for stored revision 9-11 plans while
// preventing revision 12+ plans without bitmap-cues-png from claiming offer.
func (plan Plan) bitmapOffered() bool {
	if plan.BitmapOffered {
		return true
	}
	if plan.Revision < bitmapPlanRevision {
		return false
	}
	return plan.Revision < textSubtitleLinksPlanRevision && plan.SubtitleTracks != nil
}

// bitmapRefusal is what a link is answered when its cues could not be opened. What is not
// the film's or the window's own is a wait: the player asks again.
func bitmapRefusal(ctx context.Context, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, transcode.ErrUnreadable):
		return TrackUnavailable
	case errors.Is(err, transcode.ErrNoSuchWindow):
		return Invalid
	case errors.Is(err, transcode.ErrNotYetRead):
		return SubtitlePending
	case ctx.Err() == nil:
		slog.Warn("a picture subtitle's cues could not be read", "error", err)
		return WaitAgain
	}
	return err
}

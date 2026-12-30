package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"jellyscale/internal/transcode"
)

// SubtitlePending says a live worker is still extracting the requested subtitle.
// It wraps WaitAgain so callers that treat pending as retryable still match,
// while HTTP handlers emit 503 subtitle-preparing with Retry-After: 1 without
// counting active extraction progress as an unavailable refusal.
var SubtitlePending = fmt.Errorf("the selected subtitle is still being read: %w", WaitAgain)

// Subtitle opens only the text track named by the stored plan.
func (service *Service) Subtitle(ctx context.Context, link Link) (io.ReadCloser, error) {
	if link.Plan.WebVTT == nil {
		return nil, NotOffered
	}
	if service.Making == nil {
		service.log().Error("a subtitle was asked of a role that can't serve it")
		return nil, WaitAgain
	}
	open := service.Making.OpenWebVTT
	kind := "webvtt"
	if link.Plan.Derived {
		open = service.Making.OpenDerivedWebVTT
		kind = "derived"
	}
	started := time.Now()
	waiting, cancel := context.WithTimeout(ctx, service.hold())
	body, err := open(waiting, ctx, link.TitleID, link.Plan.CopyID, link.Plan.Token, *link.Plan.WebVTT)
	cancel()
	if ctx.Err() == nil {
		outcome := "served"
		switch {
		case errors.Is(err, transcode.ErrNotYetRead):
			outcome = "pending"
		case err != nil:
			outcome = "failed"
		}
		transcode.ObserveSubtitleWait(kind, outcome, time.Since(started))
	}
	return service.subtitleResult(ctx, body, err)
}

func (service *Service) subtitleResult(ctx context.Context, body io.ReadCloser, err error) (io.ReadCloser, error) {
	if ctx.Err() != nil {
		if body != nil {
			_ = body.Close()
		}
		return nil, ctx.Err()
	}
	switch {
	case errors.Is(err, transcode.ErrUnreadable):
		return nil, TrackUnavailable
	case errors.Is(err, transcode.ErrNotYetRead):
		return nil, SubtitlePending
	case err != nil:
		service.log().Warn("a selected subtitle could not be read", "error", err)
		return nil, WaitAgain
	}
	return body, nil
}

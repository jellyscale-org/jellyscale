package playback

import (
	"context"
	"errors"
	"io"
	"log/slog"

	"jellyscale/internal/transcode"
)

// Subtitle opens only the text track named by the stored plan.
func (service *Service) Subtitle(ctx context.Context, link Link) (io.ReadCloser, error) {
	if link.Plan.WebVTT == nil {
		return nil, NotOffered
	}
	if service.Making == nil {
		slog.Error("a subtitle was asked of a role that can't serve it")
		return nil, WaitAgain
	}
	open := service.Making.OpenWebVTT
	if link.Plan.Derived {
		open = service.Making.OpenDerivedWebVTT
	}
	waiting, cancel := context.WithTimeout(ctx, service.hold())
	body, err := open(waiting, ctx, link.TitleID, link.Plan.CopyID, link.Plan.Token, *link.Plan.WebVTT)
	cancel()
	switch {
	case errors.Is(err, transcode.ErrUnreadable):
		return nil, TrackUnavailable
	case err != nil && ctx.Err() == nil:
		slog.Warn("a selected subtitle could not be read", "error", err)
		return nil, WaitAgain
	}
	return body, err
}

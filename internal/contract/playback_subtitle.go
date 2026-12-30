package contract

import (
	"context"
	"errors"
	"io"
	"net/http"

	"jellyscale/internal/playback"
)

const (
	selectedSubtitlePath = "/subtitles/selected.vtt"
	textSubtitleSuffix   = "/text.vtt"
)

func init() {
	registerIn("playback.json", "getPlaybackSubtitle", (*Server).sendPlaybackSubtitle)
	registerIn("playback.json", "getPlaybackTextSubtitle", (*Server).sendPlaybackTextSubtitle)
}

func (server *Server) sendPlaybackSubtitle(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	const operation = "getPlaybackSubtitle"
	link, ok := server.openPlaybackMedia(writer, request, operation, params["link"])
	if !ok {
		return
	}
	if link.Plan.WebVTT == nil {
		server.refuse(writer, "not-offered", "")
		return
	}

	sending, cancel := context.WithCancel(request.Context())
	defer cancel()
	send := &mediaWriter{ResponseWriter: writer, server: server, progress: server.deps.SendProgress, cancel: cancel}
	defer send.finish()
	server.links.startSend(link.PlaybackID, send)
	defer server.links.endSend(link.PlaybackID, send)
	go server.keepChecking(sending, params["link"], send)

	body, err := server.deps.Playback.Subtitle(sending, link)
	if body != nil {
		defer body.Close()
	}
	switch {
	case sending.Err() != nil:
		return
	case errors.Is(err, playback.TrackUnavailable):
		server.refuse(writer, string(playback.TrackUnavailable), "")
		return
	case errors.Is(err, playback.SubtitlePending):
		server.subtitlePreparing(writer)
		return
	case errors.Is(err, playback.WaitAgain):
		server.subtitleUnavailable(writer)
		return
	case err != nil:
		server.refuseStream(writer, operation, err, nil)
		return
	}
	streamHeaders(writer.Header(), "text/vtt")
	if _, err := io.Copy(send, body); err != nil && sending.Err() == nil {
		LogFailure(operation, "a subtitle could not be sent whole")
	}
}

func (server *Server) sendPlaybackTextSubtitle(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	const operation = "getPlaybackTextSubtitle"
	link, ok := server.openPlaybackMedia(writer, request, operation, params["link"])
	if !ok {
		return
	}
	server.sendTextSubtitle(writer, request, operation, params["link"], func(ctx context.Context) (io.ReadCloser, error) {
		return server.deps.Playback.TextSubtitle(ctx, link, params["trackId"])
	})
}

func (server *Server) sendTextSubtitle(writer http.ResponseWriter, request *http.Request, operation, secret string, open func(context.Context) (io.ReadCloser, error)) {
	sending, cancel := context.WithCancel(request.Context())
	defer cancel()
	send := &mediaWriter{ResponseWriter: writer, server: server, progress: server.deps.SendProgress, cancel: cancel}
	defer send.finish()
	// Per-track subtitle asks stay out of the media send cap so turning on or
	// switching subtitles never evicts an active film or HLS stream.
	go server.keepChecking(sending, secret, send)

	body, err := open(sending)
	if body != nil {
		defer body.Close()
	}
	switch {
	case request.Context().Err() != nil:
		return
	case sending.Err() != nil:
		server.refuse(writer, string(playback.Ended), "")
		return
	case errors.Is(err, playback.TrackNotFound):
		server.refuse(writer, string(playback.TrackNotFound), "")
		return
	case errors.Is(err, playback.TrackUnavailable):
		server.refuse(writer, string(playback.TrackUnavailable), "")
		return
	case errors.Is(err, playback.SubtitlePending):
		server.subtitlePreparing(writer)
		return
	case errors.Is(err, playback.WaitAgain):
		server.subtitleUnavailable(writer)
		return
	case err != nil:
		server.refuseStream(writer, operation, err, nil)
		return
	}
	streamHeaders(writer.Header(), "text/vtt")
	if _, err := io.Copy(send, body); err != nil && sending.Err() == nil {
		LogFailure(operation, "a subtitle could not be sent whole")
	}
}

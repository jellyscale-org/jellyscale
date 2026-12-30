package contract

import (
	"context"
	"errors"
	"io"
	"net/http"

	"jellyscale/internal/playback"
)

const selectedSubtitlePath = "/subtitles/selected.vtt"

func init() {
	registerIn("playback.json", "getPlaybackSubtitle", (*Server).sendPlaybackSubtitle)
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

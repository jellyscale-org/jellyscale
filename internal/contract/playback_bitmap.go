package contract

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"

	"jellyscale/internal/playback"
)

// bitmapManifestSuffix follows a track's id in the link of its bitmap cues,
// whose window packs are beside it under windows/.
const bitmapManifestSuffix = "/bitmap/manifest.json"

func init() {
	registerIn("bitmap.json", "getPlaybackBitmapManifest", (*Server).sendPlaybackBitmapManifest)
	registerIn("bitmap.json", "getPlaybackBitmapWindow", (*Server).sendPlaybackBitmapWindow)
}

// sendPlaybackBitmapManifest sends the cues of a picture subtitle read so far, or asks
// the app to come back, at once.
func (server *Server) sendPlaybackBitmapManifest(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	const operation = "getPlaybackBitmapManifest"
	link, ok := server.openPlaybackMedia(writer, request, operation, params["link"])
	if !ok {
		return
	}
	server.sendBitmap(writer, request, operation, params["link"], link, "application/json", func(ctx context.Context) (io.ReadCloser, int64, error) {
		body, err := server.deps.Playback.BitmapManifest(ctx, link, params["trackId"])
		return body, -1, err
	})
}

// sendPlaybackBitmapWindow sends the pictures of one window of the same cues.
func (server *Server) sendPlaybackBitmapWindow(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	const operation = "getPlaybackBitmapWindow"
	link, ok := server.openPlaybackMedia(writer, request, operation, params["link"])
	if !ok {
		return
	}
	// A whole number from 0, as a window is named, so that one pack has one address.
	window, err := strconv.Atoi(params["window"])
	if err != nil || window < 0 || strconv.Itoa(window) != params["window"] {
		server.refuse(writer, string(playback.Invalid), "")
		return
	}
	server.sendBitmap(writer, request, operation, params["link"], link, "application/octet-stream", func(ctx context.Context) (io.ReadCloser, int64, error) {
		return server.deps.Playback.BitmapWindow(ctx, link, params["trackId"], window)
	})
}

// sendBitmap sends what open gives, a manifest or a pack, for as long as the playback
// lives. A size of -1 is not known beforehand.
func (server *Server) sendBitmap(writer http.ResponseWriter, request *http.Request, operation, secret string, link playback.Link, contentType string, open func(context.Context) (io.ReadCloser, int64, error)) {
	sending, cancel := context.WithCancel(request.Context())
	defer cancel()
	send := &mediaWriter{ResponseWriter: writer, server: server, progress: server.deps.SendProgress, cancel: cancel}
	defer send.finish()
	// Bitmap asks are short polls and packs; they stay out of the media send cap
	// so reading cues never cuts an active film or HLS stream.
	go server.keepChecking(sending, secret, send)

	body, size, err := open(sending)
	if body != nil {
		defer body.Close()
	}
	switch {
	case sending.Err() != nil:
		// Cut before headers: answer a refusal, never a synthesized empty 200
		// that a window endpoint would take as a valid pack of no cues.
		server.refuse(writer, string(playback.Ended), "")
		return
	case err != nil:
		server.refuseBitmap(writer, operation, err)
		return
	}
	streamHeaders(writer.Header(), contentType)
	if size >= 0 {
		writer.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	if _, err := io.Copy(send, body); err != nil && sending.Err() == nil {
		LogFailure(operation, "cues could not be sent whole")
	}
}

// refuseBitmap answers what a track's cues could not be: the refusals about the track and
// the window, and a stream's own.
func (server *Server) refuseBitmap(writer http.ResponseWriter, operation string, err error) {
	for _, refusal := range []playback.Refusal{playback.TrackNotFound, playback.TrackUnavailable, playback.Invalid} {
		if errors.Is(err, refusal) {
			server.refuse(writer, string(refusal), "")
			return
		}
	}
	switch {
	case errors.Is(err, playback.SubtitlePending):
		server.subtitlePreparing(writer)
		return
	case errors.Is(err, playback.WaitAgain):
		server.subtitleUnavailable(writer)
		return
	}
	server.refuseStream(writer, operation, err, nil)
}

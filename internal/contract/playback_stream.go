package contract

import (
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"strings"

	"jellyscale/internal/playback"
	"jellyscale/internal/transcode"
)

func init() {
	registerIn("playback.json", "getPlaybackPlaylist", (*Server).sendPlaybackPlaylist)
	registerIn("playback.json", "getPlaybackStreamPlaylist", (*Server).sendPlaybackPlaylist)
	registerIn("playback.json", "getPlaybackSegment", (*Server).sendPlaybackSegment)
}

// sendPlaybackPlaylist sends a converted playback's playlist, or one of its
// streams', as its stored plan says. It reads no sign-in.
func (server *Server) sendPlaybackPlaylist(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	link, ok := server.openStream(writer, request, "getPlaybackPlaylist", params)
	if !ok {
		return
	}
	var playlist string
	var err error
	if name, named := params["stream"]; named {
		playlist, err = server.deps.Playback.StreamPlaylist(request.Context(), link, name)
	} else {
		playlist, err = server.deps.Playback.Playlist(link)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || request.Context().Err() != nil {
			return
		}
		server.refuseStream(writer, "getPlaybackStreamPlaylist", err, nil)
		return
	}
	streamHeaders(writer.Header(), "application/vnd.apple.mpegurl")
	if !strings.Contains(request.Header.Get("Accept-Encoding"), "gzip") {
		_, _ = writer.Write([]byte(playlist))
		return
	}
	writer.Header().Set("Content-Encoding", "gzip")
	writer.Header().Set("Vary", "Accept-Encoding")
	zipped := gzip.NewWriter(writer)
	_, _ = zipped.Write([]byte(playlist))
	_ = zipped.Close()
}

// sendPlaybackSegment sends one segment of a converted playback's stream while
// it is read, for as long as the playback lives and its device is signed in.
func (server *Server) sendPlaybackSegment(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	link, ok := server.openStream(writer, request, "getPlaybackSegment", params)
	if !ok {
		return
	}
	ctx, refusal := transcode.TrackSegmentRefusal(request.Context())
	segment, err := server.deps.Playback.Segment(ctx, link, params["stream"], params["segment"])
	if err != nil {
		if errors.Is(err, context.Canceled) || request.Context().Err() != nil {
			return
		}
		server.refuseStream(writer, "getPlaybackSegment", err, refusal)
		return
	}
	defer segment.Close()
	sending, cancel := context.WithCancel(request.Context())
	defer cancel()
	send := &mediaWriter{ResponseWriter: writer, server: server, progress: server.deps.SendProgress, cancel: cancel}
	defer send.finish()
	server.links.startSend(link.PlaybackID, send)
	defer server.links.endSend(link.PlaybackID, send)
	go server.keepChecking(sending, params["link"], send)
	streamHeaders(writer.Header(), "video/mp4")
	if err := segment.Send(send, false); err != nil && sending.Err() == nil {
		LogFailure("getPlaybackSegment", "a segment could not be sent whole")
	}
}

// openStream is the converted playback a link opens, or false once the
// request is answered.
func (server *Server) openStream(writer http.ResponseWriter, request *http.Request, operation string, params map[string]string) (playback.Link, bool) {
	link, reason, ok := server.openPlaybackMediaReason(writer, request, operation, params["link"])
	if ok && link.Plan.Delivery != "hls" {
		reason = "not_offered"
		server.refuse(writer, "not-offered", "")
		ok = false
	}
	if !ok && operation == "getPlaybackSegment" && reason != "" {
		transcode.CountSegmentRefusal(reason)
	}
	return link, ok
}

func (server *Server) openPlaybackMedia(writer http.ResponseWriter, request *http.Request, operation, secret string) (playback.Link, bool) {
	link, _, ok := server.openPlaybackMediaReason(writer, request, operation, secret)
	return link, ok
}

func (server *Server) openPlaybackMediaReason(writer http.ResponseWriter, request *http.Request, operation, secret string) (playback.Link, string, bool) {
	link, err := server.links.open(request.Context(), server.deps.Playback, secret)
	switch {
	case errors.Is(err, playback.Ended):
		server.refuse(writer, string(playback.Ended), "")
		return link, "playback_ended", false
	case errors.Is(err, errGaveUp):
		LogFailure(operation, "a request ended while it waited for a link lookup")
		return link, "", false
	case errors.Is(err, errTooBusy):
		LogFailure(operation, "the bound on link lookups was reached")
		server.refuse(writer, "too-busy", "")
		return link, "too_busy", false
	case errors.Is(err, playback.WaitAgain):
		server.askAgain(writer)
		return link, "unavailable", false
	case errors.Is(err, context.Canceled), err != nil && request.Context().Err() != nil:
		// Nobody is left to answer.
		return link, "", false
	case err != nil:
		LogFailure(operation, "a link could not be checked")
		server.refuse(writer, "unavailable", "")
		return link, "unavailable", false
	}
	markConnPhase(request.Context(), phaseVerified)
	return link, "", true
}

// refuseStream answers what a converted playback's request could not have.
// refusal is non-nil only for getPlaybackSegment, committing one count per
// refused HTTP response (and zero when the client canceled).
func (server *Server) refuseStream(writer http.ResponseWriter, operation string, err error, refusal *transcode.SegmentRefusal) {
	switch {
	case errors.Is(err, playback.WaitAgain):
		server.askAgain(writer)
		if operation == "getPlaybackSegment" {
			refusal.Commit("unavailable")
		}
	case errors.Is(err, playback.StreamMoved):
		server.refuse(writer, string(playback.StreamMoved), "")
		if operation == "getPlaybackSegment" {
			refusal.Commit("stream_moved")
		}
	case errors.Is(err, playback.NotOffered):
		server.refuse(writer, "not-offered", "")
		if operation == "getPlaybackSegment" {
			refusal.Commit("not_offered")
		}
	case errors.Is(err, playback.Ended):
		server.refuse(writer, string(playback.Ended), "")
		if operation == "getPlaybackSegment" {
			refusal.Commit("playback_ended")
		}
	case errors.Is(err, context.Canceled):
		// Nobody is left to answer.
	default:
		name := server.refuseError(writer, operation, err)
		if operation == "getPlaybackSegment" {
			refusal.Commit(strings.ReplaceAll(name, "-", "_"))
		}
	}
}

// askAgain answers a wait that will pass: the player asks again in a second.
func (server *Server) askAgain(writer http.ResponseWriter) {
	server.askAgainWith(writer, true)
}

func (server *Server) askAgainWith(writer http.ResponseWriter, count bool) {
	writer.Header().Set("Retry-After", "1")
	writer.Header().Set("Cache-Control", "private, no-store")
	server.writeReason(writer, "unavailable", "", count)
}

// subtitlePreparing answers an active cold subtitle extraction: the client
// asks again in a second without logging or counting an unavailable refusal.
func (server *Server) subtitlePreparing(writer http.ResponseWriter) {
	writer.Header().Set("Retry-After", "1")
	writer.Header().Set("Cache-Control", "private, no-store")
	server.writeReason(writer, "subtitle-preparing", "", false)
}

// subtitleUnavailable answers a genuine subtitle worker, database, or store
// failure without Retry-After so the client backs off and bounds its own wait.
func (server *Server) subtitleUnavailable(writer http.ResponseWriter) {
	writer.Header().Set("Cache-Control", "private, no-store")
	server.writeReason(writer, "unavailable", "", true)
}

func streamHeaders(header http.Header, contentType string) {
	header.Set("Content-Type", contentType)
	header.Set("Cache-Control", "private, no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
}

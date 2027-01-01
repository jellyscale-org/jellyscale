package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/playback"
	"jellyscale/internal/store"
)

// maxRanges is the most ranges a Range header may name; past it the whole file
// is sent.
const maxRanges = 8

var errSendCut = errors.New("the playback ended during the send")

// sendPlaybackFile sends a playback's film as it is, by ranges, for as long as
// the playback lives and its device is signed in. It reads no sign-in.
func (server *Server) sendPlaybackFile(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if !strings.HasPrefix(params["file"], "film.") {
		server.refuse(writer, "not-offered", "")
		return
	}
	link, err := server.links.open(request.Context(), server.deps.Playback, params["link"])
	if errors.Is(err, playback.Ended) {
		server.refuse(writer, string(playback.Ended), "")
		return
	}
	if errors.Is(err, errGaveUp) {
		// Nobody is left to answer.
		LogFailure("getPlaybackFile", "a request ended while it waited for a link lookup")
		return
	}
	if errors.Is(err, errTooBusy) {
		LogFailure("getPlaybackFile", "the bound on link lookups was reached")
		server.refuse(writer, "too-busy", "")
		return
	}
	if errors.Is(err, playback.WaitAgain) {
		server.askAgain(writer)
		return
	}
	if err != nil && (errors.Is(err, context.Canceled) || request.Context().Err() != nil) {
		// Nobody is left to answer.
		return
	}
	if err != nil {
		LogFailure("getPlaybackFile", "a link could not be checked")
		server.refuse(writer, "unavailable", "")
		return
	}
	plan := link.Plan
	if plan.Delivery == "hls" {
		server.refuse(writer, "not-offered", "")
		return
	}
	if params["file"] != "film"+plan.Extension {
		server.refuse(writer, string(playback.Ended), "")
		return
	}
	markConnPhase(request.Context(), phaseVerified)
	files := server.deps.Stores[plan.Location]
	if files == nil {
		LogFailure("getPlaybackFile", "a playback names a location this role does not have")
		writeRefusal(writer, http.StatusInternalServerError, "failed", "retry")
		return
	}
	object, err := files.Stat(request.Context(), plan.Key)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// Recorded, so that the next Play does not choose the file again.
		collection.RecordIfGone(request.Context(), server.deps.DB, files, plan.Location, plan.Key, plan.Token)
		server.endLink(writer, request.Context(), link, playback.FilmGone)
		return
	case errors.Is(err, context.Canceled), err != nil && request.Context().Err() != nil:
		// Nobody is left to answer, and the location did not fail.
		return
	case err != nil:
		LogFailure("getPlaybackFile", "the film's location did not answer")
		server.refuse(writer, "unavailable", "")
		return
	case object.ETag != plan.Token:
		server.endLink(writer, request.Context(), link, playback.FilmChanged)
		return
	}

	// The read deadline stays: net/http lifts it once a request without a body
	// is read, and a request that declares a body must send it in time.
	sending, cancel := context.WithCancel(request.Context())
	defer cancel()
	send := &mediaWriter{ResponseWriter: writer, server: server, progress: server.deps.SendProgress, cancel: cancel}
	defer send.finish()
	server.links.startSend(link.PlaybackID, send)
	defer server.links.endSend(link.PlaybackID, send)
	go server.keepChecking(sending, params["link"], send)

	header := writer.Header()
	header.Set("Content-Type", plan.MimeType)
	header.Set("Cache-Control", "private, no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("ETag", strongETag(plan.Token))
	if ranges := strings.Join(request.Header.Values("Range"), ","); strings.Count(ranges, ",") >= maxRanges {
		request.Header.Del("Range")
	}
	reader := store.NewPinnedReader(sending, files, plan.Key, object.Size, plan.Token)
	defer reader.Close()
	http.ServeContent(send, request, "", time.Time{}, reader)
}

// endLink ends the playback for what its link found, and refuses the link as
// any ended one is.
func (server *Server) endLink(writer http.ResponseWriter, ctx context.Context, link playback.Link, reason playback.Refusal) {
	if err := server.deps.Playback.EndBecause(ctx, link.PlaybackID, reason); err != nil {
		LogFailure("getPlaybackFile", "a changed or missing film's playback could not be ended")
	}
	server.refuse(writer, string(playback.Ended), "")
}

// keepChecking asks again, every playback.Recheck, whether the link's playback lives and
// its device is signed in, and cuts the send when it doesn't or can't be asked.
// It ends with the send.
func (server *Server) keepChecking(ctx context.Context, secret string, send *mediaWriter) {
	ticker := time.NewTicker(playback.Recheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		_, err := server.links.recheck(ctx, server.deps.Playback, secret)
		if err == nil {
			continue
		}
		if !errors.Is(err, playback.Ended) && ctx.Err() == nil {
			LogFailure("getPlaybackFile", "a link being sent could not be checked again")
		}
		send.cut()
		return
	}
}

// strongETag names the version of the file a playback plays, without showing
// the store's own token.
func strongETag(token string) string {
	sum := sha256.Sum256([]byte(token))
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// mediaWriter sends a film: each write may take at most progress, so a client
// that stops reading is cut while a slow one gets every byte; a cut stops the
// send at once; and ServeContent's own text for a range past the end becomes
// the invalid-range refusal.
type mediaWriter struct {
	http.ResponseWriter
	server   *Server
	progress time.Duration
	cancel   context.CancelFunc
	refused  bool

	mu       sync.Mutex
	cutOff   bool
	finished bool
}

func (send *mediaWriter) WriteHeader(status int) {
	if status != http.StatusRequestedRangeNotSatisfiable {
		send.ResponseWriter.WriteHeader(status)
		return
	}
	send.refused = true
	send.Header().Set("Cache-Control", "private, no-store")
	send.server.refuse(send.ResponseWriter, "invalid-range", "")
}

func (send *mediaWriter) Write(data []byte) (int, error) {
	if send.refused {
		return len(data), nil
	}
	send.mu.Lock()
	if send.cutOff {
		send.mu.Unlock()
		return 0, errSendCut
	}
	_ = http.NewResponseController(send.ResponseWriter).SetWriteDeadline(time.Now().Add(send.progress))
	send.mu.Unlock()
	return send.ResponseWriter.Write(data)
}

// cut stops the send: a write waiting for the client ends now, and so does a
// read from the store. Once the handler has finished it does nothing, since the
// connection may carry another request by then.
func (send *mediaWriter) cut() {
	send.mu.Lock()
	defer send.mu.Unlock()
	if send.finished {
		return
	}
	send.cutOff = true
	send.cancel()
	_ = http.NewResponseController(send.ResponseWriter).SetWriteDeadline(time.Now())
}

func (send *mediaWriter) finish() {
	send.mu.Lock()
	send.finished = true
	send.mu.Unlock()
}

func (send *mediaWriter) Unwrap() http.ResponseWriter { return send.ResponseWriter }

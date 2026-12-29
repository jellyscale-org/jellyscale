package contract

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/playback"
	"jellyscale/internal/transcode"
)

// reachBound only ends a wait that never comes: a right build answers in milliseconds.
const reachBound = 10 * time.Second

// streamServer serves GET /stream from answer, on the real server, and returns its URL.
func streamServer(t *testing.T, operationID string, answer func(http.ResponseWriter)) string {
	t.Helper()
	server := probeServer(t, operationID, "/stream")
	register(operationID, func(_ *Server, writer http.ResponseWriter, _ *http.Request, _ map[string]string) {
		answer(writer)
	})
	listener := httptest.NewServer(server)
	t.Cleanup(listener.Close)
	return listener.URL + "/stream"
}

// chunkRead is the text a client read, and the error that ended the read.
type chunkRead struct {
	text string
	err  error
}

// A chunk the handler flushes reaches the client while the handler is still running, and
// the whole answer is each chunk once. The handler flushes twice, so a build that sends a
// flushed chunk again with the next flush shows the chunk twice in the body.
func TestAFlushedChunkReachesTheClientWhileTheHandlerRuns(t *testing.T) {
	flushes := make(chan error, 2)
	release := make(chan struct{})
	url := streamServer(t, "stream-flush", func(writer http.ResponseWriter) {
		writer.Header().Set("Content-Type", "text/plain")
		_, _ = writer.Write([]byte("first chunk\n"))
		flushes <- http.NewResponseController(writer).Flush()
		<-release
		_, _ = writer.Write([]byte("last chunk\n"))
		flushes <- http.NewResponseController(writer).Flush()
	})
	// Registered after the server, so it runs before the server's Close waits for the handler.
	stop := sync.OnceFunc(func() { close(release) })
	t.Cleanup(stop)
	firsts, rests := readAnswerParts(url)

	awaitFlush(t, flushes)
	var answer string
	select {
	case first := <-firsts:
		answer = first.text
		if first.err != nil || first.text != "first chunk\n" {
			t.Errorf("while the handler ran, the client read %q (%v); want the flushed chunk", first.text, first.err)
		}
	case <-time.After(reachBound):
		t.Fatalf("the flushed chunk did not reach the client within %v while the handler was still running", reachBound)
	}

	stop()
	awaitFlush(t, flushes)
	select {
	case rest := <-rests:
		body := answer + rest.text
		if rest.err != nil || body != "first chunk\nlast chunk\n" {
			t.Errorf("the answer is %q (%v); want each chunk once: %q", body, rest.err, "first chunk\nlast chunk\n")
		}
	case <-time.After(reachBound):
		t.Fatalf("the answer did not end within %v", reachBound)
	}
}

// awaitFlush waits for the handler's next flush, and fails the check if that flush failed.
func awaitFlush(t *testing.T, flushes <-chan error) {
	t.Helper()
	select {
	case err := <-flushes:
		if err != nil {
			t.Fatalf("the handler could not flush: %v", err)
		}
	case <-time.After(reachBound):
		t.Fatalf("the handler did not flush within %v", reachBound)
	}
}

// readAnswerParts reads GET url on a goroutine of its own, so that a check can give up on a
// wait: the first line of the answer, then everything after it.
func readAnswerParts(url string) (<-chan chunkRead, <-chan chunkRead) {
	firsts := make(chan chunkRead, 1)
	rests := make(chan chunkRead, 1)
	go func() {
		response, err := http.Get(url)
		if err != nil {
			firsts <- chunkRead{err: err}
			rests <- chunkRead{err: err}
			return
		}
		defer response.Body.Close()
		reader := bufio.NewReader(response.Body)
		first, err := reader.ReadString('\n')
		firsts <- chunkRead{text: first, err: err}
		rest, err := io.ReadAll(reader)
		rests <- chunkRead{text: string(rest), err: err}
	}()
	return firsts, rests
}

// A panic after a flushed chunk has reached the client breaks the connection: the client
// keeps the chunk and then gets a read error. It never gets a refusal inside the success,
// and never a clean end.
func TestAPanicAfterAFlushedChunkBreaksTheConnection(t *testing.T) {
	var logged lockedBuffer
	captureLog(t, &logged)
	flushed := make(chan error, 1)
	release := make(chan struct{})
	url := streamServer(t, "stream-panic", func(writer http.ResponseWriter) {
		writer.Header().Set("Content-Type", "text/plain")
		_, _ = writer.Write([]byte("first chunk\n"))
		flushed <- http.NewResponseController(writer).Flush()
		<-release
		panic("test probe: a crash after a flush")
	})
	// Registered after the server, so it runs before the server's Close waits for the handler.
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)

	type opening struct {
		status int
		chunk  chunkRead
	}
	openings := make(chan opening, 1)
	endings := make(chan chunkRead, 1)
	go func() {
		response, err := http.Get(url)
		if err != nil {
			openings <- opening{chunk: chunkRead{err: err}}
			return
		}
		defer response.Body.Close()
		reader := bufio.NewReader(response.Body)
		text, err := reader.ReadString('\n')
		openings <- opening{status: response.StatusCode, chunk: chunkRead{text: text, err: err}}
		rest, err := io.ReadAll(reader)
		endings <- chunkRead{text: string(rest), err: err}
	}()

	select {
	case err := <-flushed:
		if err != nil {
			t.Fatalf("the handler could not flush: %v", err)
		}
	case <-time.After(reachBound):
		t.Fatalf("the handler did not reach its flush within %v", reachBound)
	}
	select {
	case got := <-openings:
		if got.chunk.err != nil || got.status != http.StatusOK || got.chunk.text != "first chunk\n" {
			t.Errorf("the answer began with status %d and %q (%v); want 200 and the flushed chunk", got.status, got.chunk.text, got.chunk.err)
		}
	case <-time.After(reachBound):
		t.Fatalf("the flushed chunk did not reach the client within %v", reachBound)
	}

	finish()
	select {
	case got := <-endings:
		if got.err == nil {
			t.Errorf("the answer ended cleanly after the panic: %q", got.text)
		}
		if strings.Contains(got.text, "reason") {
			t.Errorf("a refusal reached the client inside the success: %q", got.text)
		}
	case <-time.After(reachBound):
		t.Fatalf("the answer did not end within %v", reachBound)
	}
}

func contractSegmentRefusalCount(t *testing.T, reason string) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	for _, c := range transcode.Collectors() {
		if err := reg.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "jellyscale_segment_requests_refused_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, lbl := range m.GetLabel() {
				if lbl.GetName() == "reason" && lbl.GetValue() == reason {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	t.Fatalf("missing jellyscale_segment_requests_refused_total{reason=%q}", reason)
	return 0
}

func TestStreamRefuseSegmentCountsBoundedReasons(t *testing.T) {
	server, err := New(&Dependencies{Role: "stream", LinkLookupWait: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	// Default error on getPlaybackSegment counts as failed (500).
	beforeFailed := contractSegmentRefusalCount(t, "failed")
	rec := httptest.NewRecorder()
	server.refuseStream(rec, "getPlaybackSegment", errors.New("boom /private/path"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if got := contractSegmentRefusalCount(t, "failed") - beforeFailed; got != 1 {
		t.Errorf("failed rose by %v, want 1", got)
	}

	// Default error on getPlaybackStreamPlaylist must NOT count as a segment refusal.
	beforeFailed = contractSegmentRefusalCount(t, "failed")
	rec = httptest.NewRecorder()
	server.refuseStream(rec, "getPlaybackStreamPlaylist", errors.New("boom"))
	if got := contractSegmentRefusalCount(t, "failed") - beforeFailed; got != 0 {
		t.Errorf("playlist refusal incremented segment refusal metric by %v, want 0", got)
	}

	// Deadline exceeded on getPlaybackSegment maps to unavailable via reasonFor.
	beforeUnavail := contractSegmentRefusalCount(t, "unavailable")
	rec = httptest.NewRecorder()
	server.refuseStream(rec, "getPlaybackSegment", context.DeadlineExceeded)
	if got := contractSegmentRefusalCount(t, "unavailable") - beforeUnavail; got != 1 {
		t.Errorf("DeadlineExceeded on getPlaybackSegment rose unavailable by %v, want 1", got)
	}

	// Canceled request is never counted as refused.
	beforeUnavail = contractSegmentRefusalCount(t, "unavailable")
	rec = httptest.NewRecorder()
	server.refuseStream(rec, "getPlaybackSegment", context.Canceled)
	if got := contractSegmentRefusalCount(t, "unavailable") - beforeUnavail; got != 0 {
		t.Errorf("canceled request incremented unavailable by %v, want 0", got)
	}

	// Pre-lookup too_busy on openStream counts for getPlaybackSegment only.
	server.links.lookups = make(chan struct{}, 1)
	server.links.lookups <- struct{}{} // Fill single slot so open() hits errTooBusy.
	beforeTooBusy := contractSegmentRefusalCount(t, "too_busy")
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stream/v1/playbacks/secret/video/0.m4s", nil)
	if _, ok := server.openStream(rec, req, "getPlaybackSegment", map[string]string{"link": "secret-link-token"}); ok {
		t.Fatal("expected openStream to refuse when lookup slots are full")
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("too_busy status = %d, want 429", rec.Code)
	}
	if got := contractSegmentRefusalCount(t, "too_busy") - beforeTooBusy; got != 1 {
		t.Errorf("too_busy rose by %v, want 1", got)
	}

	// Playlist openStream hitting too_busy must NOT count as segment refusal.
	beforeTooBusy = contractSegmentRefusalCount(t, "too_busy")
	rec = httptest.NewRecorder()
	if _, ok := server.openStream(rec, req, "getPlaybackPlaylist", map[string]string{"link": "secret-link-token"}); ok {
		t.Fatal("expected playlist openStream to refuse when lookup slots are full")
	}
	if got := contractSegmentRefusalCount(t, "too_busy") - beforeTooBusy; got != 0 {
		t.Errorf("playlist too_busy rose segment refusal metric by %v, want 0", got)
	}

	// Non-HLS WaitAgain / Ended via refuseStream do not double-count here (playback.Segment counts them).
	beforeEnded := contractSegmentRefusalCount(t, "playback_ended")
	rec = httptest.NewRecorder()
	server.refuseStream(rec, "getPlaybackSegment", playback.Ended)
	if rec.Code != http.StatusGone {
		t.Fatalf("ended status = %d, want 410", rec.Code)
	}
	if got := contractSegmentRefusalCount(t, "playback_ended") - beforeEnded; got != 0 {
		t.Errorf("refuseStream double-counted playback_ended by %v, want 0", got)
	}
}

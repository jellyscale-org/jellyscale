package contract

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/playback"
)

func bitmapSendTestServer() *Server {
	return &Server{
		reasons: map[string]reason{
			"playback-ended": {Status: http.StatusGone, Action: "play-again"},
		},
		links: newPlaybackLinks(time.Second),
		deps:  &Dependencies{},
	}
}

// Bitmap asks stay out of the media send cap: a manifest or pack request must
// never cut one of the playback's four active film or HLS sends.
func TestABitmapRequestDoesNotEvictTheMediaSends(t *testing.T) {
	server := bitmapSendTestServer()
	playbackID := "playback-with-four-sends"
	var active []*mediaWriter
	for range sendsPerPlayback {
		send := &mediaWriter{ResponseWriter: httptest.NewRecorder(), server: server, progress: time.Second, cancel: func() {}}
		server.links.startSend(playbackID, send)
		active = append(active, send)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/bitmap/manifest.json", nil)
	server.sendBitmap(recorder, request, "getPlaybackBitmapManifest", "secret", playback.Link{PlaybackID: playbackID}, "application/json",
		func(context.Context) (io.ReadCloser, int64, error) {
			return io.NopCloser(strings.NewReader(`{"complete":false}`)), -1, nil
		})
	if recorder.Code != http.StatusOK || recorder.Body.String() != `{"complete":false}` {
		t.Fatalf("the manifest answered %d %q, want 200 with its body", recorder.Code, recorder.Body.String())
	}

	server.links.mu.Lock()
	running := slices.Clone(server.links.sends[playbackID])
	server.links.mu.Unlock()
	if len(running) != sendsPerPlayback {
		t.Fatalf("%d sends are running after a bitmap request, want the %d film sends", len(running), sendsPerPlayback)
	}
	for i, send := range active {
		send.mu.Lock()
		cut := send.cutOff
		send.mu.Unlock()
		if cut || !slices.Contains(running, send) {
			t.Errorf("film send %d was evicted or cut by a bitmap request", i)
		}
	}
}

// A bitmap send cut before its headers (the playback ended or the request left)
// is refused, never answered as an empty 200 a client would cache as a pack.
func TestACancelledBitmapSendBeforeHeadersIsRefused(t *testing.T) {
	server := bitmapSendTestServer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequest(http.MethodGet, "/bitmap/windows/0.pack", nil).WithContext(ctx)
	recorder := httptest.NewRecorder()
	opened := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.sendBitmap(recorder, request, "getPlaybackBitmapWindow", "secret", playback.Link{PlaybackID: "playback-ended"},
			"application/octet-stream", func(ctx context.Context) (io.ReadCloser, int64, error) {
				close(opened)
				<-ctx.Done()
				return nil, 0, ctx.Err()
			})
	}()
	<-opened
	cancel()
	<-done

	if recorder.Code != http.StatusGone {
		t.Fatalf("a bitmap send cut before headers answered %d, want 410", recorder.Code)
	}
	var refusal struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("the refusal body %q: %v", recorder.Body.String(), err)
	}
	if refusal.Service != "jellyscale" || refusal.Reason != "playback-ended" {
		t.Errorf("the refusal is %+v, want jellyscale playback-ended", refusal)
	}
}

package contract

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/playback"
)

func TestDeviceStatementDescribesUnselectedTextWithoutRequiringIt(t *testing.T) {
	_, document := publishedContract(t)
	props := at(t, document, "components", "schemas", "DeviceStatement", "properties", "subtitles", "properties").(map[string]any)
	field, ok := props["unselectedText"].(map[string]any)
	if !ok || field["type"] != "boolean" {
		t.Fatalf("DeviceStatement.subtitles.unselectedText = %+v, want optional boolean", field)
	}
	required, _ := at(t, document, "components", "schemas", "DeviceStatement", "required").([]any)
	if slices.Contains(required, any("subtitles")) {
		t.Error("DeviceStatement must not require subtitles")
	}
}

func TestTextSubtitleOperationMatchesItsPathUniquely(t *testing.T) {
	served, _ := publishedContract(t)
	const secret = "q3J8vX0bF2kT9mN4wZ7cH1sL6pR5yE8uA0dG3jK2nB4"
	for _, tc := range []struct {
		path    string
		wantID  string
		trackID string
	}{
		{"/api/stream/v1/playbacks/" + secret + "/subtitles/selected.vtt", "getPlaybackSubtitle", ""},
		{"/api/stream/v1/playbacks/" + secret + "/subtitles/b6c1d9a2-4e8f-4a37-9b25-7c0d1e2f3a45.3/text.vtt", "getPlaybackTextSubtitle", "b6c1d9a2-4e8f-4a37-9b25-7c0d1e2f3a45.3"},
		{"/api/stream/v1/playbacks/" + secret + "/subtitles/b6c1d9a2-4e8f-4a37-9b25-7c0d1e2f3a45.4.ocr/text.vtt", "getPlaybackTextSubtitle", "b6c1d9a2-4e8f-4a37-9b25-7c0d1e2f3a45.4.ocr"},
		{"/api/stream/v1/playbacks/" + secret + "/subtitles/b6c1d9a2-4e8f-4a37-9b25-7c0d1e2f3a45.4/bitmap/manifest.json", "getPlaybackBitmapManifest", "b6c1d9a2-4e8f-4a37-9b25-7c0d1e2f3a45.4"},
	} {
		var matched []route
		var params map[string]string
		for _, item := range served.routes {
			if found, ok := matchPath(item.path, tc.path); ok {
				matched, params = append(matched, item), found
			}
		}
		if len(matched) != 1 || matched[0].operation.OperationID != tc.wantID {
			t.Errorf("%s matched %v, want only %s", tc.path, matched, tc.wantID)
			continue
		}
		op := matched[0].operation
		if !strings.EqualFold(matched[0].method, "get") || op.WhoMayCall != "playback-link" || op.ServedBy != "stream" {
			t.Errorf("%s is %s by %q served by %q, want GET playback-link stream", tc.wantID, matched[0].method, op.WhoMayCall, op.ServedBy)
		}
		if tc.trackID != "" && params["trackId"] != tc.trackID {
			t.Errorf("%s trackId = %q, want %q", tc.path, params["trackId"], tc.trackID)
		}
	}

	identity := httptest.NewRecorder()
	readyServer(t).ServeHTTP(identity, httptest.NewRequest(http.MethodGet, "/api", nil))
	var published struct {
		Versions []struct {
			Operations []string `json:"operations"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(identity.Body.Bytes(), &published); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(published.Versions[0].Operations, "getPlaybackTextSubtitle") {
		t.Error("identity does not list getPlaybackTextSubtitle")
	}
}

func TestPlayAnswerLinksSelectedAndUnselectedTextSubtitles(t *testing.T) {
	const secret = "q3J8vX0bF2kT9mN4wZ7cH1sL6pR5yE8uA0dG3jK2nB4"
	const folder = "/api/stream/v1/playbacks/" + secret
	zero := 0
	started := playback.Started{
		Secret:                  secret,
		SelectedSubtitleTrackID: "list.1",
		Subtitles: []playback.TrackSent{
			{TrackID: "list.1", Delivery: "webvtt"},
			{TrackID: "list.2", Delivery: "webvtt"},
			{TrackID: "list.3", Delivery: "in-file", FileOrder: &zero},
			{TrackID: "list.4", Delivery: "bitmap-cues"},
			{TrackID: "side.0", Delivery: "webvtt"},
			{TrackID: "list.4.ocr", Delivery: "webvtt"},
		},
	}
	got := playAnswerOf(started, "v1", &playback.Service{}).Subtitles
	want := []trackAsked{
		{TrackID: "list.1", Delivery: "webvtt", Link: folder + "/subtitles/selected.vtt"},
		{TrackID: "list.2", Delivery: "webvtt", Link: folder + "/subtitles/list.2/text.vtt"},
		{TrackID: "list.3", Delivery: "in-file", FileOrder: &zero},
		{TrackID: "list.4", Delivery: "bitmap-cues", Link: folder + "/subtitles/list.4/bitmap/manifest.json"},
		{TrackID: "side.0", Delivery: "webvtt", Link: folder + "/subtitles/side.0/text.vtt"},
		{TrackID: "list.4.ocr", Delivery: "webvtt", Link: folder + "/subtitles/list.4.ocr/text.vtt"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("subtitles = %+v, want %+v", got, want)
	}
}

func TestTextSubtitleSendStaysOutOfMediaCapAndMapsResponses(t *testing.T) {
	server := bitmapSendTestServer()
	server.reasons["track-not-found"] = reason{Status: http.StatusNotFound, Action: "reload"}
	server.reasons["track-unavailable"] = reason{Status: http.StatusUnprocessableEntity, Action: "choose-another"}
	server.reasons["not-offered"] = reason{Status: http.StatusNotFound, Action: "ask-operator"}
	server.reasons["unavailable"] = reason{Status: http.StatusServiceUnavailable, Action: "retry"}
	server.reasons["subtitle-preparing"] = reason{Status: http.StatusServiceUnavailable, Action: "retry"}

	playbackID := "playback-with-four-sends"
	var active []*mediaWriter
	for range sendsPerPlayback {
		send := &mediaWriter{ResponseWriter: httptest.NewRecorder(), server: server, progress: time.Second, cancel: func() {}}
		server.links.startSend(playbackID, send)
		active = append(active, send)
	}

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/text.vtt", nil)
	server.sendTextSubtitle(recorder, request, "getPlaybackTextSubtitle", "secret",
		func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("WEBVTT\n")), nil
		})
	if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != "text/vtt" ||
		recorder.Header().Get("Cache-Control") != "private, no-store" || recorder.Body.String() != "WEBVTT\n" {
		t.Fatalf("success = %d %v %q", recorder.Code, recorder.Header(), recorder.Body.String())
	}
	server.links.mu.Lock()
	running := slices.Clone(server.links.sends[playbackID])
	server.links.mu.Unlock()
	if len(running) != sendsPerPlayback {
		t.Fatalf("%d active sends after text subtitle request, want %d", len(running), sendsPerPlayback)
	}
	for i, send := range active {
		send.mu.Lock()
		cut := send.cutOff
		send.mu.Unlock()
		if cut || !slices.Contains(running, send) {
			t.Errorf("film send %d was evicted or cut", i)
		}
	}

	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantReason string
		wantRetry  string
	}{
		{"track not found", playback.TrackNotFound, http.StatusNotFound, "track-not-found", ""},
		{"track unavailable", playback.TrackUnavailable, http.StatusUnprocessableEntity, "track-unavailable", ""},
		{"not offered", playback.NotOffered, http.StatusNotFound, "not-offered", ""},
		{"pending", playback.SubtitlePending, http.StatusServiceUnavailable, "subtitle-preparing", "1"},
		{"wait again", playback.WaitAgain, http.StatusServiceUnavailable, "unavailable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/text.vtt", nil)
			server.sendTextSubtitle(w, r, "getPlaybackTextSubtitle", "secret",
				func(context.Context) (io.ReadCloser, error) { return nil, tc.err })
			var body struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body %q: %v", w.Body.String(), err)
			}
			if w.Code != tc.wantStatus || body.Reason != tc.wantReason || w.Header().Get("Retry-After") != tc.wantRetry {
				t.Errorf("got status %d reason %q Retry-After %q, want %d %q %q",
					w.Code, body.Reason, w.Header().Get("Retry-After"), tc.wantStatus, tc.wantReason, tc.wantRetry)
			}
		})
	}

	// Client disconnect before headers returns silently without a spurious 410 refusal.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/text.vtt", nil).WithContext(ctx)
	opened, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		server.sendTextSubtitle(w, r, "getPlaybackTextSubtitle", "secret", func(ctx context.Context) (io.ReadCloser, error) {
			close(opened)
			<-ctx.Done()
			return nil, ctx.Err()
		})
	}()
	<-opened
	cancel()
	<-done
	if w.Body.Len() != 0 {
		t.Fatalf("client cancel wrote unexpected body %q (status %d), want empty silent return", w.Body.String(), w.Code)
	}
}

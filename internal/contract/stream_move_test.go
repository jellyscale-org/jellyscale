package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"jellyscale/internal/playback"
)

func TestStreamMoveContractAnd409Answer(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()

	identity := httptest.NewRecorder()
	server.ServeHTTP(identity, httptest.NewRequest(http.MethodGet, "/api", nil))
	if identity.Code != http.StatusOK {
		t.Fatalf("GET /api status = %d", identity.Code)
	}
	var idBody struct {
		Versions []struct {
			Version        string              `json:"version"`
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(identity.Body.Bytes(), &idBody); err != nil {
		t.Fatal(err)
	}
	if len(idBody.Versions) == 0 || !slices.Contains(idBody.Versions[0].OptionalFields["startPlayback"], "device.hls.streamMove") {
		t.Fatalf("identity startPlayback optionalFields = %+v, want device.hls.streamMove", idBody.Versions)
	}

	rawContract := httptest.NewRecorder()
	server.ServeHTTP(rawContract, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if rawContract.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/contract status = %d", rawContract.Code)
	}
	var doc struct {
		Reasons map[string]struct {
			Status int    `json:"status"`
			Action string `json:"action"`
		} `json:"x-reasons"`
		Actions map[string]string `json:"x-actions"`
		Paths   map[string]map[string]struct {
			OperationID string         `json:"operationId"`
			Refusals    []string       `json:"x-refusals"`
			Responses   map[string]any `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(rawContract.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	reason, ok := doc.Reasons["stream-moved"]
	if !ok || reason.Status != http.StatusConflict || reason.Action != "reload-playlist" {
		t.Fatalf("stream-moved reason = %+v, want 409 reload-playlist", reason)
	}
	if doc.Actions["reload-playlist"] == "" {
		t.Fatalf("x-actions missing reload-playlist")
	}
	for _, path := range []string{
		"/api/stream/{version}/playbacks/{link}/{stream}/index.m3u8",
		"/api/stream/{version}/playbacks/{link}/{stream}/{segment}.mp4",
	} {
		op := doc.Paths[path]["get"]
		if !slices.Contains(op.Refusals, "stream-moved") {
			t.Errorf("%s refusals missing stream-moved", op.OperationID)
		}
		if _, has409 := op.Responses["409"]; !has409 {
			t.Errorf("%s responses missing 409", op.OperationID)
		}
	}

	recorder := httptest.NewRecorder()
	server.refuseStream(recorder, "getPlaybackSegment", playback.StreamMoved)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("refuseStream(StreamMoved) status = %d, want 409", recorder.Code)
	}
	var body struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
		Action  string `json:"action"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Service != "jellyscale" || body.Reason != "stream-moved" || body.Action != "reload-playlist" {
		t.Fatalf("refuseStream(StreamMoved) body = %+v, want jellyscale / stream-moved / reload-playlist", body)
	}
}

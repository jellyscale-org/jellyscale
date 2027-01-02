package contract

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/playback"
)

func TestDeviceStatementRequiresDeliveryVideoAudioAndFileFields(t *testing.T) {
	captureLog(t, io.Discard)
	server := readyServer(t)

	for _, tc := range []struct {
		name string
		body string
		ok   bool
	}{
		{"valid hls statement", `{"device":{"delivery":["hls"],"video":[],"audio":[]}}`, true},
		{"valid file statement", `{"device":{"delivery":["file"],"file":{"containers":["mp4"],"choosesAudio":false},"video":[],"audio":[]}}`, true},
		{"missing delivery", `{"device":{"video":[],"audio":[]}}`, false},
		{"null delivery", `{"device":{"delivery":null,"video":[],"audio":[]}}`, false},
		{"missing video", `{"device":{"delivery":["hls"],"audio":[]}}`, false},
		{"null video", `{"device":{"delivery":["hls"],"video":null,"audio":[]}}`, false},
		{"missing audio", `{"device":{"delivery":["hls"],"video":[]}}`, false},
		{"null audio", `{"device":{"delivery":["hls"],"video":[],"audio":null}}`, false},
		{"file missing containers", `{"device":{"delivery":["file"],"file":{"choosesAudio":true},"video":[],"audio":[]}}`, false},
		{"file null containers", `{"device":{"delivery":["file"],"file":{"containers":null,"choosesAudio":true},"video":[],"audio":[]}}`, false},
		{"file missing choosesAudio", `{"device":{"delivery":["file"],"file":{"containers":["mkv"]},"video":[],"audio":[]}}`, false},
		{"file null choosesAudio", `{"device":{"delivery":["file"],"file":{"containers":["mkv"],"choosesAudio":null},"video":[],"audio":[]}}`, false},
		{"null file object", `{"device":{"delivery":["file"],"file":null,"video":[],"audio":[]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/titles/"+testTitleID+"/playability", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			_, _, ok := server.playabilityAsked(rec, req)
			if ok != tc.ok {
				t.Fatalf("playabilityAsked accepted=%v (status %d, body %s), want %v", ok, rec.Code, rec.Body, tc.ok)
			}
			if !tc.ok {
				assertRefusal(t, rec, http.StatusBadRequest, "invalid-request", "update-app")
			}

			startBody := `{"titleId":"` + testTitleID + `",` + tc.body[1:]
			startReq := httptest.NewRequest(http.MethodPost, "/api/v1/playbacks", strings.NewReader(startBody))
			startReq.Header.Set("Content-Type", "application/json")
			startRec := httptest.NewRecorder()
			if !tc.ok {
				server.startPlayback(startRec, startReq, map[string]string{})
				assertRefusal(t, startRec, http.StatusBadRequest, "invalid-request", "update-app")
			}
		})
	}
}

// A size limit is a box: both sides, whole numbers of at least one.
func TestAPlaysSizeLimitNeedsBothSides(t *testing.T) {
	captureLog(t, io.Discard)
	server := readyServer(t)

	for _, limit := range []string{`{}`, `{"width":1280}`, `{"height":720}`, `{"width":0,"height":720}`, `{"width":1280,"height":-1}`, `{"width":1280.5,"height":720}`, `"720p"`} {
		body := `{"titleId":"` + testTitleID + `","device":{"delivery":["hls"],"video":[],"audio":[]},"maxPicture":` + limit + `}`
		request := httptest.NewRequest(http.MethodPost, "/api/v1/playbacks", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		server.startPlayback(recorder, request, map[string]string{})
		assertRefusal(t, recorder, http.StatusBadRequest, "invalid-request", "update-app")
	}
}

// Off and a pick contradict each other, so the Play is refused before the film
// is looked up.
func TestAPlayCannotTurnSubtitlesOffAndPickOne(t *testing.T) {
	captureLog(t, io.Discard)
	server := readyServer(t)
	body := `{"titleId":"` + testTitleID + `","device":{"delivery":["hls"],"video":[],"audio":[]},"subtitlesOff":true,"subtitleTrackId":"t"}`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/playbacks", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	server.startPlayback(recorder, request, map[string]string{})
	assertRefusal(t, recorder, http.StatusBadRequest, "invalid-request", "update-app")
}

func TestReportPlaybackRequiresPaused(t *testing.T) {
	captureLog(t, io.Discard)
	server := readyServer(t)

	for _, body := range []string{
		`{"positionMs":1000}`,
		`{"positionMs":1000,"paused":null}`,
		`{"positionMs":1000,"paused":"false"}`,
		`{"paused":false}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/playbacks/0b6f3c1e-2d4a-4e8b-9c7d-5a1f2e3d4c5b/reports", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.reportPlayback(rec, req, map[string]string{"playbackId": "0b6f3c1e-2d4a-4e8b-9c7d-5a1f2e3d4c5b"})
		assertRefusal(t, rec, http.StatusBadRequest, "invalid-request", "update-app")
	}
}

func TestPlayableHereEmitsEmptyRenditionsWhenPlayableAndOmitsWhenNot(t *testing.T) {
	server := readyServer(t)
	versions := []collection.Version{{ID: "v1"}, {ID: "v2"}}
	ans := server.playabilityAnswerOf(versions, map[string]playback.Playable{
		"v1": {Playable: true},
		"v2": {Playable: false},
	})
	raw, err := json.Marshal(ans)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Versions []struct {
			ID           string         `json:"id"`
			PlayableHere map[string]any `json:"playableHere"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if r, ok := got.Versions[0].PlayableHere["renditions"]; !ok || r == nil {
		t.Errorf("playable=true must include renditions array, got %+v", got.Versions[0].PlayableHere)
	}
	if _, ok := got.Versions[1].PlayableHere["renditions"]; ok {
		t.Errorf("playable=false must omit renditions, got %+v", got.Versions[1].PlayableHere)
	}
}

func TestPersonalCollectionOmitsItemCountWhileSummaryKeepsIt(t *testing.T) {
	detail := JSONOf(t, collectionOf(finding.PersonalCollection{
		PersonalCollectionSummary: finding.PersonalCollectionSummary{ID: "c1", Name: "Test", ItemCount: 2},
	}))
	if _, ok := detail["itemCount"]; ok {
		t.Errorf("PersonalCollection unexpectedly emitted itemCount: %+v", detail)
	}
	summary := JSONOf(t, collectionSummaryOf(finding.PersonalCollectionSummary{ID: "c1", Name: "Test", ItemCount: 2}))
	if summary["itemCount"] != float64(2) {
		t.Errorf("PersonalCollectionSummary itemCount = %v, want 2", summary["itemCount"])
	}
}

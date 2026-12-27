package contract

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// An app reports a track whose sound never started only to a server that takes
// the reason: identity names it among startPlayback's optional fields, beside
// the picture, and the contract publishes it as a string the entry may leave out.
func TestIdentityAdvertisesTheSoundReport(t *testing.T) {
	server := readyServer(t)

	identity := httptest.NewRecorder()
	server.ServeHTTP(identity, httptest.NewRequest(http.MethodGet, "/api", nil))
	var published struct {
		Versions []struct {
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(identity.Body.Bytes(), &published); err != nil || len(published.Versions) != 1 {
		t.Fatalf("identity is %q: %v", identity.Body.String(), err)
	}
	fields := published.Versions[0].OptionalFields["startPlayback"]
	for _, want := range []string{"device.cannotPlay.picture", "device.cannotPlay.reason"} {
		if !slices.Contains(fields, want) {
			t.Errorf("identity startPlayback optionalFields = %v, want %s", fields, want)
		}
	}

	document := httptest.NewRecorder()
	server.ServeHTTP(document, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	var contract struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Type any `json:"type"` // a string, or a list for a field that may be null
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(document.Body.Bytes(), &contract); err != nil {
		t.Fatal(err)
	}
	cannotPlay := contract.Components.Schemas["CannotPlay"]
	if cannotPlay.Properties["reason"].Type != "string" || slices.Contains(cannotPlay.Required, "reason") {
		t.Errorf("CannotPlay = %+v, want reason as a string the entry may leave out", cannotPlay)
	}
}

// A report's reason is read as a string, and only a string: left out, null or a
// value this server does not know is an ordinary report, the same one a server
// from before the reason existed would read, while any other type is refused
// like any other wrong type.
func TestTheReasonOfAReportIsAStringOrNothing(t *testing.T) {
	captureLog(t, io.Discard)
	server := readyServer(t)
	statement := func(reason string) string {
		return `{"device":{"delivery":["hls"],"video":[],"audio":[],"cannotPlay":[{"versionId":"v","trackId":"t"` + reason + `}]}}`
	}
	decode := func(body string) (*httptest.ResponseRecorder, []string, bool) {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/titles/"+testTitleID+"/playability", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		device, ok := server.playabilityDevice(recorder, request)
		var reasons []string
		for _, entry := range device.CannotPlay {
			reasons = append(reasons, entry.Reason)
		}
		return recorder, reasons, ok
	}

	recorder, reasons, ok := decode(`{"device":{"delivery":["hls"],"video":[],"audio":[],"cannotPlay":[` +
		`{"versionId":"v","trackId":"t","reason":"sound-did-not-start"},` +
		`{"versionId":"v","trackId":"u"},` +
		`{"versionId":"v","trackId":"w","reason":null},` +
		`{"versionId":"v","trackId":"x","reason":"a-reason-from-a-later-server"},` +
		`{"versionId":"v","trackId":null,"reason":"sound-did-not-start"}]}}`)
	if want := []string{"sound-did-not-start", "", "", "a-reason-from-a-later-server", "sound-did-not-start"}; !ok || !slices.Equal(reasons, want) {
		t.Fatalf("reasons = %q (accepted %v, status %d, body %s), want %q", reasons, ok, recorder.Code, recorder.Body, want)
	}

	for _, wrong := range []string{`5`, `true`, `{}`, `["sound-did-not-start"]`} {
		t.Run("reason "+wrong, func(t *testing.T) {
			recorder, _, ok := decode(statement(`,"reason":` + wrong))
			if ok {
				t.Fatalf("a reason of %s was accepted; want 400 invalid-request", wrong)
			}
			assertRefusal(t, recorder, http.StatusBadRequest, "invalid-request", "update-app")
		})
	}
}

// startPlayback reads the same statement: a reason that is not a string is
// refused before the film is looked up.
func TestStartPlaybackRefusesAReasonThatIsNotAString(t *testing.T) {
	captureLog(t, io.Discard)
	server := readyServer(t)
	body := `{"titleId":"` + testTitleID + `","device":{"delivery":["hls"],"video":[],"audio":[],"cannotPlay":[{"versionId":"v","trackId":"t","reason":5}]}}`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/playbacks", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	server.startPlayback(recorder, request, map[string]string{})
	assertRefusal(t, recorder, http.StatusBadRequest, "invalid-request", "update-app")
}

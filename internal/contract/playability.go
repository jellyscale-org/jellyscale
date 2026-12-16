package contract

import (
	"encoding/json"
	"net/http"
	"strings"

	"jellyscale/internal/playback"
)

const deviceQueryLimit = playRequestLimit

// playableHereAnswer is one version's answer for the declared device. Reason
// and action are given exactly when playable is false.
type playableHereAnswer struct {
	Playable bool   `json:"playable"`
	Reason   string `json:"reason,omitempty"`
	Action   string `json:"action,omitempty"`
}

// deviceQuery reads getTitle's optional device query parameter. An absent,
// malformed, duplicated, non-object or oversized value is ignored and omits
// playableHere; it never refuses getTitle.
func deviceQuery(rawQuery string) (playback.Device, bool) {
	values, ok := onceEach(rawQuery, "device")
	if !ok {
		return playback.Device{}, false
	}
	given, sent := values["device"]
	if !sent || len(given) != 1 {
		return playback.Device{}, false
	}
	text := strings.TrimSpace(given[0])
	if text == "" || len(text) > deviceQueryLimit || text[0] != '{' {
		return playback.Device{}, false
	}
	var device playback.Device
	if err := json.Unmarshal([]byte(text), &device); err != nil {
		return playback.Device{}, false
	}
	return device, true
}

// playableAnswersOf turns the per-version playable map into the published
// answer shape, naming the published reason and action for any cannot-play.
func (server *Server) playableAnswersOf(playable map[string]bool) map[string]playableHereAnswer {
	answers := make(map[string]playableHereAnswer, len(playable))
	for versionID, canPlay := range playable {
		answer := playableHereAnswer{Playable: canPlay}
		if !canPlay {
			answer.Reason = string(playback.DeviceCannotPlay)
			answer.Action = server.reasons[answer.Reason].Action
		}
		answers[versionID] = answer
	}
	return answers
}

// deviceQueryOf reads the request's declared device, if getTitle was given one.
func deviceQueryOf(request *http.Request) (playback.Device, bool) {
	return deviceQuery(request.URL.RawQuery)
}

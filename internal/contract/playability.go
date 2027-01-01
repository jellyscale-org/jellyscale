package contract

import (
	"cmp"
	"encoding/json"
	"net/http"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/playback"
)

func init() {
	registerIn("finding.json", "getTitlePlayability", (*Server).getTitlePlayability)
}

// playableHereAnswer is one version's answer for the declared device. Reason
// and action are given exactly when playable is false.
type playableHereAnswer struct {
	Playable   bool               `json:"playable"`
	Renditions *[]renditionAnswer `json:"renditions,omitempty"`
	Reason     string             `json:"reason,omitempty"`
	Action     string             `json:"action,omitempty"`
}

// playableVersionAnswer is one ready version's answer, named by its id.
type playableVersionAnswer struct {
	ID           string             `json:"id"`
	PlayableHere playableHereAnswer `json:"playableHere"`
}

// playabilityAnswer is the playability operation's answer: only versions with
// a known answer, in getTitle's version order.
type playabilityAnswer struct {
	Versions []playableVersionAnswer `json:"versions"`
}

func (server *Server) playabilityDevice(writer http.ResponseWriter, request *http.Request) (playback.Device, bool) {
	var body struct {
		Device json.RawMessage `json:"device"`
	}
	if !server.readBody(writer, request, "getTitlePlayability", playRequestLimit, &body) {
		return playback.Device{}, false
	}
	device, ok := parseDeviceStatement(body.Device)
	if !ok {
		server.refuse(writer, "invalid-request", "")
		return playback.Device{}, false
	}
	device.LearnFromUserAgent(request.UserAgent())
	return *device, true
}

func (server *Server) getTitlePlayability(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	device, ok := server.playabilityDevice(writer, request)
	if !ok {
		return
	}
	details, err := finding.Title(request.Context(), server.deps.DB, server.findingViewer(request), params["titleId"])
	if err != nil {
		server.refuseFinding(writer, "getTitlePlayability", err)
		return
	}
	titleID, versions, playable := playableTitle(details)
	if !playable || len(versions) == 0 {
		writeJSON(writer, http.StatusOK, playabilityAnswer{Versions: []playableVersionAnswer{}})
		return
	}
	if server.deps.Playback == nil {
		server.refuse(writer, "unavailable", "")
		return
	}
	results, err := server.deps.Playback.PlayableHere(request.Context(), viewerOf(request).DeviceID, titleID, versions, device)
	if err != nil {
		server.refusePlayback(writer, "getTitlePlayability", err)
		return
	}
	writeJSON(writer, http.StatusOK, server.playabilityAnswerOf(versions, results))
}

// playabilityAnswerOf builds the published answer from Playback's per-version
// results, preserving getTitle's order and omitting versions with no answer.
func (server *Server) playabilityAnswerOf(versions []collection.Version, playable map[string]playback.Playable) playabilityAnswer {
	answer := playabilityAnswer{Versions: make([]playableVersionAnswer, 0, len(versions))}
	for _, version := range versions {
		result, known := playable[version.ID]
		if !known {
			continue
		}
		here := playableHereAnswer{Playable: result.Playable}
		if result.Playable {
			renditions := make([]renditionAnswer, len(result.Renditions))
			for index, rendition := range result.Renditions {
				renditions[index] = renditionOf(rendition)
			}
			here.Renditions = &renditions
		} else {
			here.Reason = string(cmp.Or(result.Refusal, playback.DeviceCannotPlay))
			here.Action = cmp.Or(result.Action, server.reasons[here.Reason].Action)
		}
		answer.Versions = append(answer.Versions, playableVersionAnswer{ID: version.ID, PlayableHere: here})
	}
	return answer
}

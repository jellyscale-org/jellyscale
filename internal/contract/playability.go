package contract

import (
	"cmp"
	"encoding/json"
	"errors"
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
// a known answer, in getTitle's version order, and what Play would use where
// that was asked.
type playabilityAnswer struct {
	Versions  []playableVersionAnswer `json:"versions"`
	WouldPlay *wouldPlayAnswer        `json:"wouldPlay,omitempty"`
}

// wouldPlayAnswer previews a Play's choice.
type wouldPlayAnswer struct {
	VersionID               string               `json:"versionId"`
	SelectedAudioTrackID    string               `json:"selectedAudioTrackId,omitempty"`
	SelectedSubtitleTrackID string               `json:"selectedSubtitleTrackId,omitempty"`
	KeptChoice              *playback.KeptChoice `json:"keptChoice,omitempty"`
}

// playabilityAsked reads the request: the device, and the Play to preview, or
// nil where none was asked for.
func (server *Server) playabilityAsked(writer http.ResponseWriter, request *http.Request) (playback.Device, *playback.Request, bool) {
	var body struct {
		Device    json.RawMessage `json:"device"`
		WouldPlay *playWishes     `json:"wouldPlay"`
	}
	if !server.readBody(writer, request, "getTitlePlayability", playRequestLimit, &body) {
		return playback.Device{}, nil, false
	}
	device, ok := parseDeviceStatement(body.Device)
	var preview *playback.Request
	if body.WouldPlay != nil {
		asked, sound := body.WouldPlay.asked()
		preview, ok = &asked, ok && sound
	}
	if !ok {
		server.refuse(writer, "invalid-request", "")
		return playback.Device{}, nil, false
	}
	device.LearnFromUserAgent(request.UserAgent())
	return *device, preview, true
}

func (server *Server) getTitlePlayability(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	device, preview, ok := server.playabilityAsked(writer, request)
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
	answer := server.playabilityAnswerOf(versions, results)
	if preview != nil {
		preview.TitleID, preview.Versions, preview.Device = titleID, versions, device
		answer.WouldPlay, err = server.wouldPlay(request, *preview)
		if err != nil {
			server.refusePlayback(writer, "getTitlePlayability", err)
			return
		}
	}
	writeJSON(writer, http.StatusOK, answer)
}

// wouldPlay is nil where Play would refuse these wishes whatever the load.
func (server *Server) wouldPlay(request *http.Request, asked playback.Request) (*wouldPlayAnswer, error) {
	started, err := server.deps.Playback.Preview(request.Context(), whoIs(request), asked)
	var refused playback.Refusal
	if errors.As(err, &refused) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &wouldPlayAnswer{VersionID: started.VersionID, SelectedAudioTrackID: started.SelectedAudioTrackID,
		SelectedSubtitleTrackID: started.SelectedSubtitleTrackID, KeptChoice: started.KeptChoice}, nil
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

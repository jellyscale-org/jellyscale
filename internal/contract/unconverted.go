package contract

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"jellyscale/internal/finding"
	"jellyscale/internal/playback"
)

func init() {
	registerIn("finding.json", "getUnconvertedPictures", (*Server).getUnconvertedPictures)
}

// unconvertedTitleLimit is the most titles one request asks about.
const unconvertedTitleLimit = 50

type unconvertedTitle struct {
	ID             string          `json:"id"`
	PictureFormats []pictureFormat `json:"pictureFormats"`
}

type unconvertedAnswer struct {
	Titles []unconvertedTitle `json:"titles"`
}

func (server *Server) getUnconvertedPictures(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	var body struct {
		Device                    json.RawMessage `json:"device"`
		PreferredAudioLanguage    *string         `json:"preferredAudioLanguage"`
		PreferredSubtitleLanguage *string         `json:"preferredSubtitleLanguage"`
		TitleIDs                  []string        `json:"titleIds"`
	}
	if !server.readBody(writer, request, "getUnconvertedPictures", playRequestLimit, &body) {
		return
	}
	device, ok := parseDeviceStatement(body.Device)
	if !ok || len(body.TitleIDs) == 0 || len(body.TitleIDs) > unconvertedTitleLimit {
		server.refuse(writer, "invalid-request", "")
		return
	}
	for _, id := range body.TitleIDs {
		if !uuidShape.MatchString(id) {
			server.refuse(writer, "invalid-request", "")
			return
		}
	}
	if server.deps.Playback == nil {
		server.refuse(writer, "unavailable", "")
		return
	}
	device.LearnFromUserAgent(request.UserAgent())
	viewer := viewerOf(request)
	who := playback.Who{DeviceID: viewer.DeviceID, ProfileID: viewer.ProfileID, AccountID: viewer.AccountID}
	answer := unconvertedAnswer{Titles: []unconvertedTitle{}}
	asked := map[string]bool{}
	for _, id := range body.TitleIDs {
		if asked[strings.ToLower(id)] {
			continue
		}
		asked[strings.ToLower(id)] = true
		details, err := finding.Title(request.Context(), server.deps.DB, findingViewer(request), id)
		if errors.Is(err, finding.ErrNotFound) {
			continue
		}
		if err != nil {
			server.refuseFinding(writer, "getUnconvertedPictures", err)
			return
		}
		titleID, versions, playable := playableTitle(details)
		if !playable || len(versions) == 0 {
			continue
		}
		formats, judged, err := server.deps.Playback.Unconverted(request.Context(), who, playback.Request{
			TitleID: titleID, Versions: versions, Device: *device,
			PreferredAudioLanguage:    softHint(body.PreferredAudioLanguage),
			PreferredSubtitleLanguage: softHint(body.PreferredSubtitleLanguage),
		}, viewer.Limited)
		if err != nil {
			server.refusePlayback(writer, "getUnconvertedPictures", err)
			return
		}
		if judged {
			answer.Titles = append(answer.Titles, unconvertedTitle{ID: id, PictureFormats: append([]pictureFormat{}, pictureFormatsOf(formats)...)})
		}
	}
	writeJSON(writer, http.StatusOK, answer)
}

package contract

import (
	"encoding/json"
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
	playables, err := finding.Playables(request.Context(), server.deps.DB, server.findingViewer(request), body.TitleIDs)
	if err != nil {
		server.refuseFinding(writer, "getUnconvertedPictures", err)
		return
	}
	var asked []string // the ids answered about, each once and in the order asked
	var plays []playback.Request
	for _, id := range body.TitleIDs {
		title := playables[strings.ToLower(id)]
		delete(playables, strings.ToLower(id))
		if len(title.Versions) == 0 {
			continue
		}
		asked = append(asked, id)
		plays = append(plays, playback.Request{
			TitleID: title.ID, Versions: title.Versions, Device: *device,
			PreferredAudioLanguage:    softHint(body.PreferredAudioLanguage),
			PreferredSubtitleLanguage: softHint(body.PreferredSubtitleLanguage),
		})
	}
	reaches, err := server.deps.Playback.Unconverted(request.Context(), who, plays, viewer.Limited)
	if err != nil {
		server.refusePlayback(writer, "getUnconvertedPictures", err)
		return
	}
	for at, reach := range reaches {
		if reach.Judged {
			answer.Titles = append(answer.Titles, unconvertedTitle{ID: asked[at], PictureFormats: append([]pictureFormat{}, pictureFormatsOf(reach.Formats)...)})
		}
	}
	writeJSON(writer, http.StatusOK, answer)
}

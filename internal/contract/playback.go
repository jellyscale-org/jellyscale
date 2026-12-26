package contract

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/playback"
)

// playRequestLimit leaves room for a long cannotPlay list.
const playRequestLimit = 64 << 10

// machinesBusyRetry is when asking again for a conversion is worth it.
const machinesBusyRetry = 30 * time.Second

func init() {
	registerIn("playback.json", "startPlayback", (*Server).startPlayback)
	registerIn("playback.json", "reportPlayback", (*Server).reportPlayback)
	registerIn("playback.json", "getPlaybackDelivery", (*Server).getPlaybackDelivery)
	registerIn("playback.json", "endPlayback", (*Server).endPlayback)
	registerIn("playback.json", "getPlaybackFile", (*Server).sendPlaybackFile)
	registerIn("playback.json", "headPlaybackFile", (*Server).sendPlaybackFile)
}

type playAnswer struct {
	ID                      string          `json:"id"`
	TitleID                 string          `json:"titleId"`
	VersionID               string          `json:"versionId"`
	Chosen                  *chosenOne      `json:"chosen"`
	Delivery                string          `json:"delivery"`
	Link                    string          `json:"link"`
	MimeType                string          `json:"mimeType"`
	LengthMs                int64           `json:"lengthMs"`
	FileStartMs             int64           `json:"fileStartMs"`
	StreamStartMs           *int64          `json:"streamStartMs,omitempty"`
	StartMs                 int64           `json:"startMs"`
	How                     playback.How    `json:"how"`
	Audio                   []trackAsked    `json:"audio"`
	Subtitles               []trackAsked    `json:"subtitles"`
	SelectedAudioTrackID    string          `json:"selectedAudioTrackId,omitempty"`
	SelectedSubtitleTrackID string          `json:"selectedSubtitleTrackId,omitempty"`
	Rendition               renditionAnswer `json:"rendition"`
	ReportEveryMs           int64           `json:"reportEveryMs"`
	EndsAfterSilenceMs      int64           `json:"endsAfterSilenceMs"`
}

// renditionAnswer is one delivered picture quality: an id from
// getTitlePlayability's renditions, the delivery and the exact picture sent.
type renditionAnswer struct {
	ID       string                 `json:"id"`
	Delivery string                 `json:"delivery"`
	Picture  renditionPictureAnswer `json:"picture"`
}

type renditionPictureAnswer struct {
	Sent       string `json:"sent"`
	Codec      string `json:"codec"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	HDR        string `json:"hdr"`
	Shown      string `json:"shown"`
	FilmCodec  string `json:"filmCodec,omitempty"`
	FilmWidth  int    `json:"filmWidth,omitempty"`
	FilmHeight int    `json:"filmHeight,omitempty"`

	// RangePreservation is left out when a delivery says nothing, which is read as unknown.
	RangePreservation string `json:"rangePreservation,omitempty"`
}

func renditionOf(rendition playback.Rendition) renditionAnswer {
	return renditionAnswer{ID: rendition.ID, Delivery: rendition.Delivery,
		Picture: renditionPictureAnswer{Sent: rendition.Picture.Sent, Codec: rendition.Picture.Codec,
			Width: rendition.Picture.Width, Height: rendition.Picture.Height, HDR: rendition.Picture.HDR, Shown: rendition.Picture.Shown,
			FilmCodec: rendition.Picture.FilmCodec, FilmWidth: rendition.Picture.FilmWidth, FilmHeight: rendition.Picture.FilmHeight,
			RangePreservation: rendition.Picture.RangePreservation}}
}

type chosenOne struct {
	Asked   string `json:"asked"`
	Because string `json:"because"`
}

type audioHLSRendition struct {
	HLSRenditionID string `json:"hlsRenditionId"`
	GroupID        string `json:"groupId"`
	Name           string `json:"name"`
	Codec          string `json:"codec"`
	Channels       int    `json:"channels"`
}

type trackAsked struct {
	TrackID        string              `json:"trackId"`
	Delivery       string              `json:"delivery"`
	FileOrder      *int                `json:"fileOrder"`
	Reason         *string             `json:"reason"`
	Link           string              `json:"link,omitempty"`
	HLSRenditionID string              `json:"hlsRenditionId,omitempty"`
	HLSRenditions  []audioHLSRendition `json:"hlsRenditions,omitempty"`
	GroupID        string              `json:"groupId,omitempty"`
	Name           string              `json:"name,omitempty"`
	Codec          string              `json:"codec,omitempty"`
	Channels       int                 `json:"channels,omitempty"`
	Switch         string              `json:"switch,omitempty"`
}

func (server *Server) startPlayback(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body struct {
		TitleID                   string           `json:"titleId"`
		VersionID                 string           `json:"versionId"`
		AudioTrackID              *string          `json:"audioTrackId"`
		SubtitleTrackID           *string          `json:"subtitleTrackId"`
		RenditionID               *string          `json:"renditionId"`
		PreferredAudioLanguage    *string          `json:"preferredAudioLanguage"`
		PreferredSubtitleLanguage *string          `json:"preferredSubtitleLanguage"`
		StartMs                   *int64           `json:"startMs"`
		MaxBitrate                *int64           `json:"maxBitrate"`
		Device                    *playback.Device `json:"device"`
	}
	if !server.readBody(writer, request, "startPlayback", playRequestLimit, &body) {
		return
	}
	if body.Device == nil || (body.MaxBitrate != nil && *body.MaxBitrate <= 0) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	var maxBitrate int64
	if body.MaxBitrate != nil {
		maxBitrate = *body.MaxBitrate
	}
	details, err := finding.Title(request.Context(), server.deps.DB, findingViewer(request), body.TitleID)
	if err != nil {
		server.refuseFinding(writer, "startPlayback", err)
		return
	}
	titleID, versions, playable := playableTitle(details)
	if !playable {
		server.refuse(writer, "invalid-request", "")
		return
	}
	body.Device.LearnFromUserAgent(request.UserAgent())
	viewer := viewerOf(request)
	started, err := server.deps.Playback.Start(request.Context(),
		playback.Who{DeviceID: viewer.DeviceID, ProfileID: viewer.ProfileID, AccountID: viewer.AccountID},
		playback.Request{TitleID: titleID, Versions: versions, VersionID: body.VersionID, StartMs: body.StartMs,
			AudioTrackID: body.AudioTrackID, SubtitleTrackID: body.SubtitleTrackID, RenditionID: body.RenditionID,
			PreferredAudioLanguage: softHint(body.PreferredAudioLanguage), PreferredSubtitleLanguage: softHint(body.PreferredSubtitleLanguage),
			Device: *body.Device, MaxBitrate: maxBitrate})
	if err != nil {
		server.refusePlayback(writer, "startPlayback", err)
		return
	}
	writeJSON(writer, http.StatusCreated, playAnswerOf(started, strings.ToLower(params["version"]), server.deps.Playback))
}

// playableTitle is a film's or an episode's id and versions. A show or a season
// has none.
func playableTitle(details finding.Details) (string, []collection.Version, bool) {
	switch {
	case details.Film != nil:
		return details.Film.ID, details.Film.Versions, true
	case details.Episode != nil:
		return details.Episode.ID, details.Episode.Versions, true
	}
	return "", nil, false
}

// playAnswerOf is the answer to Play. Its link is on the version the app asked in.
func playAnswerOf(started playback.Started, version string, service *playback.Service) playAnswer {
	folder := "/api/stream/" + version + "/playbacks/" + started.Secret
	link := folder + "/film" + started.Extension
	if started.Delivery == "hls" {
		link = folder + "/main.m3u8"
	}
	answer := playAnswer{
		ID: started.ID, TitleID: started.TitleID, VersionID: started.VersionID,
		Delivery: started.Delivery, Link: link,
		MimeType: started.MimeType, LengthMs: started.LengthMs, FileStartMs: started.FileStartMs, StreamStartMs: started.StreamStartMs, StartMs: started.StartMs,
		How:   playback.HowOf(started),
		Audio: tracksAsked(started.Audio, folder), Subtitles: tracksAsked(started.Subtitles, folder),
		SelectedAudioTrackID: started.SelectedAudioTrackID, SelectedSubtitleTrackID: started.SelectedSubtitleTrackID,
		Rendition:     renditionOf(started.Rendition),
		ReportEveryMs: playback.ReportEvery.Milliseconds(), EndsAfterSilenceMs: service.Silence.Milliseconds(),
	}
	if started.Chosen != nil {
		answer.Chosen = &chosenOne{Asked: started.Chosen.Asked, Because: string(started.Chosen.Because)}
	}
	return answer
}

func tracksAsked(tracks []playback.TrackSent, folder string) []trackAsked {
	asked := make([]trackAsked, len(tracks))
	for index, track := range tracks {
		asked[index] = trackAsked{
			TrackID:        track.TrackID,
			Delivery:       track.Delivery,
			FileOrder:      track.FileOrder,
			HLSRenditionID: track.HLSRenditionID,
			GroupID:        track.GroupID,
			Name:           track.Name,
			Codec:          track.Codec,
			Channels:       track.Channels,
			Switch:         track.Switch,
		}
		if len(track.HLSRenditions) > 0 {
			asked[index].HLSRenditions = make([]audioHLSRendition, len(track.HLSRenditions))
			for i, r := range track.HLSRenditions {
				asked[index].HLSRenditions[i] = audioHLSRendition{
					HLSRenditionID: r.HLSRenditionID,
					GroupID:        r.GroupID,
					Name:           r.Name,
					Codec:          r.Codec,
					Channels:       r.Channels,
				}
			}
		}
		switch track.Delivery {
		case "webvtt":
			asked[index].Link = folder + selectedSubtitlePath
		case "bitmap-cues":
			asked[index].Link = folder + "/subtitles/" + track.TrackID + bitmapManifestSuffix
		}
		if track.Reason != "" {
			asked[index].Reason = &track.Reason
		}
	}
	return asked
}

func (server *Server) reportPlayback(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body struct {
		PositionMs     *int64  `json:"positionMs"`
		Paused         bool    `json:"paused"`
		AudioTrackID   *string `json:"audioTrackId"`
		HLSRenditionID *string `json:"hlsRenditionId"`
	}
	if !server.readBody(writer, request, "reportPlayback", bodyLimit, &body) {
		return
	}
	if body.PositionMs == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	var audioTrackID, hlsRenditionID string
	if body.AudioTrackID != nil {
		audioTrackID = *body.AudioTrackID
	}
	if body.HLSRenditionID != nil {
		hlsRenditionID = *body.HLSRenditionID
	}
	notice, err := server.deps.Playback.ReportAudio(request.Context(), viewerOf(request).DeviceID, params["playbackId"], *body.PositionMs, body.Paused, audioTrackID, hlsRenditionID)
	if err != nil {
		server.refusePlayback(writer, "reportPlayback", err)
		return
	}
	if notice.EndsSoon != "" {
		writer.Header().Set("Jellyscale-Ends-Soon", string(notice.EndsSoon))
	}
	if notice.DeliveryRevision > 0 {
		writer.Header().Set("Jellyscale-Delivery-Revision", strconv.Itoa(notice.DeliveryRevision))
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (server *Server) getPlaybackDelivery(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	delivery, err := server.deps.Playback.Delivery(request.Context(), viewerOf(request).DeviceID, params["playbackId"])
	if err != nil {
		server.refusePlayback(writer, "getPlaybackDelivery", err)
		return
	}
	writeJSON(writer, http.StatusOK, delivery)
}

func (server *Server) endPlayback(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if err := server.deps.Playback.End(request.Context(), viewerOf(request).DeviceID, params["playbackId"]); err != nil {
		server.refusePlayback(writer, "endPlayback", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

// readBody reads a JSON body of at most limit bytes into into, and answers a
// request it refuses.
func (server *Server) readBody(writer http.ResponseWriter, request *http.Request, operation string, limit int64, into any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, limit))
	if isReadTimeout(err) {
		LogFailure(operation, "a request timed out")
		writer.Header().Set("Connection", "close")
		server.refuse(writer, "request-timed-out", "")
		return false
	}
	if err != nil || json.Unmarshal(raw, into) != nil {
		server.refuse(writer, "invalid-request", "")
		return false
	}
	return true
}

func (server *Server) refusePlayback(writer http.ResponseWriter, operation string, err error) {
	var refused playback.Refusal
	if errors.As(err, &refused) {
		if refused == playback.MachinesBusy {
			writer.Header().Set("Retry-After", strconv.Itoa(int(machinesBusyRetry.Seconds())))
		}
		server.refuse(writer, string(refused), "")
		return
	}
	server.refuseError(writer, operation, err)
}

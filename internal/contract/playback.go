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
	"jellyscale/internal/spec"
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
	ID                      string       `json:"id"`
	TitleID                 string       `json:"titleId"`
	VersionID               string       `json:"versionId"`
	Chosen                  *chosenOne   `json:"chosen"`
	Delivery                string       `json:"delivery"`
	Link                    string       `json:"link"`
	MimeType                string       `json:"mimeType"`
	LengthMs                int64        `json:"lengthMs"`
	FileStartMs             int64        `json:"fileStartMs"`
	StreamStartMs           *int64       `json:"streamStartMs,omitempty"`
	StartMs                 int64        `json:"startMs"`
	How                     playback.How `json:"how"`
	Audio                   []trackAsked `json:"audio"`
	Subtitles               []trackAsked `json:"subtitles"`
	SelectedAudioTrackID    string       `json:"selectedAudioTrackId,omitempty"`
	SelectedSubtitleTrackID string       `json:"selectedSubtitleTrackId,omitempty"`
	// SubtitleWishes is given when Play sent a subtitle wish and picked no track.
	SubtitleWishes *playback.SubtitleWishes `json:"subtitleWishes,omitempty"`
	// KeptChoice is given where Play considered a kept choice.
	KeptChoice         *playback.KeptChoice `json:"keptChoice,omitempty"`
	RenditionID        string               `json:"renditionId"`
	ReportEveryMs      int64                `json:"reportEveryMs"`
	EndsAfterSilenceMs int64                `json:"endsAfterSilenceMs"`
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

	RangePreservation string `json:"rangePreservation"`
	SourceProfile     string `json:"sourceProfile,omitempty"`
	EnhancementLayer  string `json:"enhancementLayer,omitempty"`
	DeliveredProfile  string `json:"deliveredProfile,omitempty"`
	Transform         string `json:"transform,omitempty"`
}

func renditionOf(rendition playback.Rendition) renditionAnswer {
	return renditionAnswer{ID: rendition.ID, Delivery: rendition.Delivery,
		Picture: renditionPictureAnswer{Sent: rendition.Picture.Sent, Codec: rendition.Picture.Codec,
			Width: rendition.Picture.Width, Height: rendition.Picture.Height, HDR: rendition.Picture.HDR, Shown: rendition.Picture.Shown,
			FilmCodec: rendition.Picture.FilmCodec, FilmWidth: rendition.Picture.FilmWidth, FilmHeight: rendition.Picture.FilmHeight,
			RangePreservation: rendition.Picture.RangePreservation,
			SourceProfile:     rendition.Picture.SourceProfile, EnhancementLayer: rendition.Picture.EnhancementLayer,
			DeliveredProfile: rendition.Picture.DeliveredProfile, Transform: rendition.Picture.Transform}}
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
	TrackID       string              `json:"trackId"`
	Delivery      string              `json:"delivery"`
	FileOrder     *int                `json:"fileOrder"`
	Reason        *string             `json:"reason"`
	Link          string              `json:"link,omitempty"`
	HLSRenditions []audioHLSRendition `json:"hlsRenditions,omitempty"`
	// The two below are given together, on a sound the player can switch to.
	AutomaticSubtitleTrackID      string `json:"automaticSubtitleTrackId,omitempty"`
	AutomaticSubtitleNeedsNewPlay *bool  `json:"automaticSubtitleNeedsNewPlay,omitempty"`
}

// parseDeviceStatement checks required DeviceStatement fields (delivery, video,
// audio, and file.containers / file.choosesAudio when file is present) before
// decoding into playback.Device.
func parseDeviceStatement(raw json.RawMessage) (*playback.Device, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, false
	}
	for _, key := range []string{"delivery", "video", "audio"} {
		if !isJSONArray(fields[key]) {
			return nil, false
		}
	}
	if fileRaw, hasFile := fields["file"]; hasFile {
		var fileFields map[string]json.RawMessage
		if err := json.Unmarshal(fileRaw, &fileFields); err != nil || fileFields == nil {
			return nil, false
		}
		if !isJSONArray(fileFields["containers"]) || !isJSONBool(fileFields["choosesAudio"]) {
			return nil, false
		}
	}
	var device playback.Device
	if err := json.Unmarshal(raw, &device); err != nil {
		return nil, false
	}
	return &device, true
}

func isJSONArray(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var arr []json.RawMessage
	return json.Unmarshal(raw, &arr) == nil && arr != nil
}

func isJSONBool(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var b *bool
	return json.Unmarshal(raw, &b) == nil && b != nil
}

// playWishes are what a Play asks for that a preview of it takes too, meaning
// the same in both.
type playWishes struct {
	VersionID                 string  `json:"versionId"`
	AudioTrackID              *string `json:"audioTrackId"`
	SubtitleTrackID           *string `json:"subtitleTrackId"`
	SubtitlesOff              bool    `json:"subtitlesOff"`
	PreferredAudioLanguage    *string `json:"preferredAudioLanguage"`
	PreferredSubtitleLanguage *string `json:"preferredSubtitleLanguage"`
	SubtitleMode              string  `json:"subtitleMode"`
	ShowSigns                 bool    `json:"showSigns"`
	MaxBitrate                *int64  `json:"maxBitrate"`
	MaxPicture                *struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"maxPicture"`
}

// asked is the request the wishes make, false where they contradict themselves
// or name a limit of nothing.
func (wishes playWishes) asked() (playback.Request, bool) {
	if (wishes.MaxBitrate != nil && *wishes.MaxBitrate <= 0) || (wishes.SubtitlesOff && wishes.SubtitleTrackID != nil) {
		return playback.Request{}, false
	}
	asked := playback.Request{VersionID: wishes.VersionID,
		AudioTrackID: wishes.AudioTrackID, SubtitleTrackID: wishes.SubtitleTrackID, SubtitlesOff: wishes.SubtitlesOff,
		PreferredAudioLanguage: softHint(wishes.PreferredAudioLanguage), PreferredSubtitleLanguage: softHint(wishes.PreferredSubtitleLanguage),
		SubtitleMode: wishes.SubtitleMode, ShowSigns: wishes.ShowSigns}
	if wishes.MaxBitrate != nil {
		asked.MaxBitrate = *wishes.MaxBitrate
	}
	if size := wishes.MaxPicture; size != nil {
		if size.Width < 1 || size.Height < 1 {
			return playback.Request{}, false
		}
		asked.MaxPicture = spec.Box{Width: size.Width, Height: size.Height}
	}
	return asked, true
}

func (server *Server) startPlayback(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body struct {
		playWishes
		TitleID     string          `json:"titleId"`
		RenditionID *string         `json:"renditionId"`
		StartMs     *int64          `json:"startMs"`
		Device      json.RawMessage `json:"device"`
	}
	if !server.readBody(writer, request, "startPlayback", playRequestLimit, &body) {
		return
	}
	device, ok := parseDeviceStatement(body.Device)
	asked, sound := body.asked()
	if !ok || !sound {
		server.refuse(writer, "invalid-request", "")
		return
	}
	details, err := finding.Title(request.Context(), server.deps.DB, server.findingViewer(request), body.TitleID)
	if err != nil {
		server.refuseFinding(writer, "startPlayback", err)
		return
	}
	titleID, versions, playable := playableTitle(details)
	if !playable {
		server.refuse(writer, "invalid-request", "")
		return
	}
	device.LearnFromUserAgent(request.UserAgent())
	asked.TitleID, asked.Versions, asked.Device = titleID, versions, *device
	asked.StartMs, asked.RenditionID, asked.App = body.StartMs, body.RenditionID, viewerOf(request).App
	started, err := server.deps.Playback.Start(request.Context(), whoIs(request), asked)
	if err != nil {
		server.refusePlayback(writer, "startPlayback", err)
		return
	}
	writeJSON(writer, http.StatusCreated, playAnswerOf(started, strings.ToLower(params["version"]), server.deps.Playback))
}

func whoIs(request *http.Request) playback.Who {
	viewer := viewerOf(request)
	return playback.Who{DeviceID: viewer.DeviceID, ProfileID: viewer.ProfileID, AccountID: viewer.AccountID}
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
		Audio: tracksAsked(started.Audio, "", folder), Subtitles: tracksAsked(started.Subtitles, started.SelectedSubtitleTrackID, folder),
		SelectedAudioTrackID: started.SelectedAudioTrackID, SelectedSubtitleTrackID: started.SelectedSubtitleTrackID,
		SubtitleWishes: started.SubtitleWishes, KeptChoice: started.KeptChoice,
		RenditionID:   started.Rendition.ID,
		ReportEveryMs: playback.ReportEvery.Milliseconds(), EndsAfterSilenceMs: service.Silence.Milliseconds(),
	}
	if started.Chosen != nil {
		answer.Chosen = &chosenOne{Asked: started.Chosen.Asked, Because: string(started.Chosen.Because)}
	}
	return answer
}

func tracksAsked(tracks []playback.TrackSent, selectedSubtitleTrackID, folder string) []trackAsked {
	asked := make([]trackAsked, len(tracks))
	for index, track := range tracks {
		asked[index] = trackAsked{
			TrackID:   track.TrackID,
			Delivery:  track.Delivery,
			FileOrder: track.FileOrder,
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
			if track.TrackID == selectedSubtitleTrackID {
				asked[index].Link = folder + selectedSubtitlePath
			} else {
				asked[index].Link = folder + "/subtitles/" + track.TrackID + textSubtitleSuffix
			}
		case "bitmap-cues":
			asked[index].Link = folder + "/subtitles/" + track.TrackID + bitmapManifestSuffix
		}
		if track.Reason != "" {
			asked[index].Reason = &track.Reason
		}
		if track.AutomaticSubtitleTrackID != "" {
			asked[index].AutomaticSubtitleTrackID = track.AutomaticSubtitleTrackID
			asked[index].AutomaticSubtitleNeedsNewPlay = &track.AutomaticSubtitleNeedsNewPlay
		}
	}
	return asked
}

func (server *Server) reportPlayback(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var body struct {
		PositionMs     *int64  `json:"positionMs"`
		Paused         *bool   `json:"paused"`
		HLSRenditionID *string `json:"hlsRenditionId"`
	}
	if !server.readBody(writer, request, "reportPlayback", bodyLimit, &body) {
		return
	}
	if body.PositionMs == nil || body.Paused == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	var hlsRenditionID string
	if body.HLSRenditionID != nil {
		hlsRenditionID = *body.HLSRenditionID
	}
	notice, err := server.deps.Playback.ReportAudio(request.Context(), viewerOf(request).DeviceID, params["playbackId"], *body.PositionMs, *body.Paused, hlsRenditionID)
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
	if err := server.deps.Playback.End(request.Context(), viewerOf(request).DeviceID, viewerOf(request).App, params["playbackId"]); err != nil {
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
	if errors.Is(err, finding.ErrNotFound) {
		server.refuse(writer, "title-not-found", "")
		return
	}
	var refused playback.Refusal
	if errors.As(err, &refused) {
		if refused == playback.MachinesBusy {
			writer.Header().Set("Retry-After", strconv.Itoa(int(machinesBusyRetry.Seconds())))
		}
		var limits playback.LimitRefusal
		errors.As(err, &limits)
		server.writeReason(writer, string(refused), limits.Action, true, limits.PlaysWithout...)
		return
	}
	server.refuseError(writer, operation, err)
}

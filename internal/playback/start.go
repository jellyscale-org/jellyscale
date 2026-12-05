package playback

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"path"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/place"
)

// Who starts a playback: People's device and profile.
type Who struct {
	DeviceID  string
	ProfileID string
}

// Request is a Play, for a title Finding has found for the viewer.
type Request struct {
	TitleID string
	// Versions are the title's, as its details list them.
	Versions  []collection.Version
	VersionID string // "" when none was named.
	StartMs   *int64
	Device    Device
}

// Started is a playback that has begun: how it plays and why.
type Started struct {
	ID        string
	TitleID   string
	VersionID string
	Chosen    *Chosen
	// Secret opens the playback's link. It is stored only as its hash.
	Secret      string
	Extension   string
	MimeType    string
	LengthMs    int64
	FileStartMs int64
	StartMs     int64
	Picture     PictureSent
	Audio       []TrackSent
	Subtitles   []TrackSent
}

// Chosen is the version that was asked for and didn't play, and why.
type Chosen struct {
	Asked   string
	Because Refusal
}

// PictureSent is the picture as it is sent, and the range it is shown in.
type PictureSent struct {
	Codec         string
	Width, Height int
	HDR, Shown    string
}

// TrackSent is how one track of the version reaches the player.
type TrackSent struct {
	TrackID   string
	Delivery  string // in-file or unavailable.
	FileOrder *int   // Its place among the file's tracks of its kind; nil for one beside the film.
	Reason    string // Why it is unavailable.
}

// Plan is what a playback's link may send: one copy, at the version of its file
// that was checked.
type Plan struct {
	Location  string `json:"location"`
	Key       string `json:"key"`
	Token     string `json:"token"`
	Size      int64  `json:"size"`
	Extension string `json:"extension"`
	MimeType  string `json:"mimeType"`
}

// candidate is one version and whether it plays now on this device.
type candidate struct {
	version collection.Version
	copy    collection.Copy
	refusal Refusal // "" when it plays as it is.
	shown   string
}

// refusalOrder is which refusal a title gives when none of its versions plays.
var refusalOrder = []Refusal{NotReady, DeviceCannotPlay, CannotPlayYet, FilmGone, FilmUnreadable}

// Start chooses the version that plays, records the playback and answers how it
// plays. A refused Play leaves nothing behind.
func (service *Service) Start(ctx context.Context, who Who, request Request) (Started, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	copies, checking, err := collection.Copies(ctx, service.Pool, request.TitleID)
	if err != nil {
		return Started{}, err
	}
	chosen, asked, err := choose(candidates(request, copies, checking), request.VersionID)
	if err != nil {
		return Started{}, err
	}
	fileStart := chosen.copy.StartMs
	from, err := service.startFrom(ctx, who, request, fileStart)
	if err != nil {
		return Started{}, err
	}
	start := max(from, fileStart)
	// A version of unknown length has no end to hold the start to.
	if length := chosen.version.LengthMs; length != nil {
		start = min(start, fileStart+*length)
	}
	started := answer(request, chosen, asked, start)
	secret, hash, err := newSecret()
	if err != nil {
		return Started{}, err
	}
	plan, err := json.Marshal(Plan{Location: chosen.copy.Location, Key: chosen.copy.Key, Token: chosen.copy.Token,
		Size: chosen.copy.Size, Extension: started.Extension, MimeType: started.MimeType})
	if err != nil {
		return Started{}, err
	}
	err = pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
		if err := service.makeRoom(ctx, tx, who.DeviceID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, length_ms)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id::text`,
			hash, who.DeviceID, who.ProfileID, request.TitleID, chosen.version.ID, plan, fileStart, start, chosen.version.LengthMs).Scan(&started.ID)
	})
	started.Secret = secret
	return started, err
}

// startFrom is where the app asks to start, else the viewer's place on the
// clock of the version that plays.
func (service *Service) startFrom(ctx context.Context, who Who, request Request, fileStart int64) (int64, error) {
	if request.StartMs != nil {
		return *request.StartMs, nil
	}
	reached, err := place.Read(ctx, service.Pool, who.ProfileID, request.TitleID)
	return fileStart + reached, err
}

// makeRoom ends the device's live playbacks but its newest perDevice-1, so the
// one about to start is at most its perDevice-th. The lock on the device keeps
// two Plays from one device from both counting the same playbacks.
func (service *Service) makeRoom(ctx context.Context, tx pgx.Tx, deviceID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('playbacks of device ' || $1::uuid::text, 0))`, deviceID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE playbacks SET ended_at = now(), ended_because = 'replaced'
		WHERE id IN (
			SELECT id FROM playbacks WHERE device_id = $1::uuid AND `+liveSQL(3)+`
			ORDER BY started_at DESC, id DESC OFFSET $2)`,
		deviceID, perDevice-1, service.silenceMs())
	return err
}

// candidates are the title's versions, as its details list them, then those
// whose only copies are being checked.
func candidates(request Request, copies []collection.Copy, checking []string) []candidate {
	var all []candidate
	for _, version := range request.Versions {
		all = append(all, assess(request.Device, version, copies))
	}
	for _, id := range checking {
		listed := slices.ContainsFunc(all, func(each candidate) bool { return each.version.ID == id })
		if !listed {
			all = append(all, candidate{version: collection.Version{ID: id}, refusal: NotReady})
		}
	}
	return all
}

func assess(device Device, version collection.Version, copies []collection.Copy) candidate {
	each := candidate{version: version}
	switch version.State {
	case "unsupported":
		each.refusal = CannotPlayYet
		return each
	case "failed":
		each.refusal = FilmUnreadable
		return each
	case "read":
	default:
		each.refusal = NotReady
		return each
	}
	// Copies come present first, so a held one first means none is there.
	at := slices.IndexFunc(copies, func(found collection.Copy) bool { return found.VersionID == version.ID })
	if at < 0 {
		each.refusal = NotReady
		return each
	}
	if copies[at].Held {
		each.refusal = FilmGone
		return each
	}
	each.copy = copies[at]
	shown, plays := device.playsAsItIs(version, each.copy)
	if !plays {
		each.refusal = DeviceCannotPlay
	}
	each.shown = shown
	return each
}

// choose is the asked version when it plays; otherwise the version that plays
// with the largest picture, the earliest listed first, and what the asked one
// was refused for; otherwise the refusal.
func choose(all []candidate, askedID string) (candidate, *Chosen, error) {
	var asked *candidate
	if askedID != "" {
		at := slices.IndexFunc(all, func(each candidate) bool { return each.version.ID != "" && strings.EqualFold(each.version.ID, askedID) })
		if at < 0 {
			return candidate{}, nil, VersionNotFound
		}
		asked = &all[at]
		if asked.refusal == "" {
			return *asked, nil, nil
		}
	}
	var best *candidate
	for index, each := range all {
		if each.refusal == "" && (best == nil || pixels(each) > pixels(*best)) {
			best = &all[index]
		}
	}
	switch {
	case best != nil && asked != nil:
		return *best, &Chosen{Asked: asked.version.ID, Because: asked.refusal}, nil
	case best != nil:
		return *best, nil, nil
	case asked != nil:
		return candidate{}, nil, asked.refusal
	}
	for _, refusal := range refusalOrder {
		if slices.ContainsFunc(all, func(each candidate) bool { return each.refusal == refusal }) {
			return candidate{}, nil, refusal
		}
	}
	return candidate{}, nil, NotReady
}

func pixels(each candidate) int {
	picture := each.copy.Reading.Picture
	return picture.Width * picture.Height
}

func lengthOf(version collection.Version) int64 {
	if version.LengthMs == nil {
		return 0
	}
	return *version.LengthMs
}

// answer is how the chosen version plays: every part sent as it is.
func answer(request Request, chosen candidate, asked *Chosen, start int64) Started {
	picture := chosen.copy.Reading.Picture
	extension, mimeType := fileType(chosen.copy)
	audio, subtitles := tracksSent(request.Device, chosen.version)
	return Started{
		TitleID: request.TitleID, VersionID: chosen.version.ID, Chosen: asked,
		Extension: extension, MimeType: mimeType,
		LengthMs: lengthOf(chosen.version), FileStartMs: chosen.copy.StartMs, StartMs: start,
		Picture: PictureSent{Codec: picture.Codec, Width: picture.Width, Height: picture.Height, HDR: picture.HDR(), Shown: chosen.shown},
		Audio:   audio, Subtitles: subtitles,
	}
}

// tracksSent lists every track of the version, each as itself: in the file for
// the player to pick, or unavailable and why.
func tracksSent(device Device, version collection.Version) (audio, subtitles []TrackSent) {
	audio, subtitles = []TrackSent{}, []TrackSent{}
	played, _ := defaultAudio(version)
	order := map[string]int{}
	for _, track := range version.Tracks {
		sent := TrackSent{TrackID: track.ID, Delivery: "in-file"}
		if !track.Beside {
			position := order[track.Kind]
			order[track.Kind]++
			sent.FileOrder = &position
		}
		sent.Reason = unavailableBecause(device, version.ID, track, played.ID)
		if sent.Reason != "" {
			sent.Delivery = "unavailable"
		}
		if track.Kind == "audio" {
			audio = append(audio, sent)
			continue
		}
		subtitles = append(subtitles, sent)
	}
	return audio, subtitles
}

// unavailableBecause is why the player can't have the track, "" when it can.
func unavailableBecause(device Device, versionID string, track collection.Track, defaultAudioID string) string {
	switch {
	case track.Beside:
		return "not-yet"
	case device.cannot(versionID, track.ID):
		return "cannot-play"
	case track.Kind == "subtitle" && !slices.Contains(device.File.Subtitles, track.Codec):
		return "player-cannot-show"
	case track.Kind != "audio" || track.ID == defaultAudioID:
		return ""
	case !device.File.ChoosesAudio:
		return "player-plays-default-audio-only"
	case !device.playsAudio(track):
		return "player-cannot-play"
	}
	return ""
}

// containerTypes are the extension and type a link is sent with, by the stored
// container, which says what the file is whatever its name.
var containerTypes = map[string]struct{ extension, mimeType string }{
	"mkv": {".mkv", "video/x-matroska"}, "webm": {".webm", "video/webm"},
	"mp4": {".mp4", "video/mp4"}, "mov": {".mov", "video/quicktime"},
	"ts": {".ts", "video/mp2t"},
}

// mimeTypes are the types of a file of any other container, by its own extension.
var mimeTypes = map[string]string{
	".mkv": "video/x-matroska", ".webm": "video/webm",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime",
	".ts": "video/mp2t", ".m2ts": "video/mp2t", ".avi": "video/x-msvideo",
}

func fileType(found collection.Copy) (extension, mimeType string) {
	if known, ok := containerTypes[found.Container]; ok {
		return known.extension, known.mimeType
	}
	extension = strings.ToLower(path.Ext(found.Key))
	return extension, cmp.Or(mimeTypes[extension], "application/octet-stream")
}

// newSecret is a link secret, 32 random bytes as unpadded base64url, and its hash.
func newSecret() (string, []byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	secret := base64.RawURLEncoding.EncodeToString(raw)
	return secret, hashOf(secret), nil
}

func hashOf(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

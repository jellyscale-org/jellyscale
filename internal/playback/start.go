package playback

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/media"
	"jellyscale/internal/people"
	"jellyscale/internal/place"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// Who starts a playback: People's device and profile, and the account both belong to.
type Who struct {
	DeviceID  string
	ProfileID string
	AccountID string
}

// Request is a Play, for a title Finding has found for the viewer.
type Request struct {
	// App is the app of the device asking, for the operator's counters.
	App     string
	TitleID string
	// Versions are the title's, as its details list them.
	Versions                      []collection.Version
	VersionID                     string // "" when none was named.
	AudioTrackID, SubtitleTrackID *string
	// RenditionID is an exact rendition id from getTitlePlayability for this
	// version and device. When set, Play delivers that rendition or refuses;
	// it never substitutes another.
	RenditionID *string
	// SubtitlesOff shows no subtitle, whatever is wished or kept.
	SubtitlesOff bool
	// PreferredAudioLanguage, PreferredSubtitleLanguage are soft hints from
	// the app, never picks: an unmet one leaves Play exactly as it was.
	PreferredAudioLanguage, PreferredSubtitleLanguage string
	// SubtitleMode is "when-needed", or "always" or "", for
	// PreferredSubtitleLanguage; ShowSigns asks for signs and foreign words.
	SubtitleMode string
	ShowSigns    bool
	StartMs      *int64
	Device       Device
	// deviceID is who.DeviceID, for the line of a refused Play.
	deviceID string
	// MaxBitrate is the viewer's cap on the media delivered, in bits per
	// second; 0 for none. A film's own picture is delivered under it only where
	// what was measured of it holds the cap (keeps); else a capped Play is
	// re-encoded to a rate ceiling the cap holds, or refused.
	MaxBitrate int64
	// MaxPicture is the largest picture this Play may deliver, zero for none.
	MaxPicture spec.Box
	// ServerPicture is the operator's largest picture for every Play, zero for
	// none; limited sets it.
	ServerPicture spec.Box
	// kept is the profile's kept choice, read as readAs; applied are its tracks
	// that this request carries as picks.
	kept    *keptChoice
	readAs  string
	applied keptPick
	// dry weighs the Play and writes nothing (Simulate, Preview).
	dry bool
	// looks are this Play's looks at its files; nil looks at nothing.
	looks *playLooks
}

// Started is a playback that has begun: how it plays and why.
type Started struct {
	ID        string
	TitleID   string
	VersionID string
	Chosen    *Chosen
	// Delivery is file, the file as it is, or hls, its picture as it is and
	// the rest converted.
	Delivery string
	// Secret opens the playback's link. It is stored only as its hash.
	Secret      string
	Extension   string
	MimeType    string
	LengthMs    int64
	FileStartMs int64
	StartMs     int64
	// StreamStartMs is, with hls, the version's time at the player's position 0.
	StreamStartMs                                 *int64
	Picture                                       PictureSent
	Sound                                         SoundSent
	Why                                           []string
	Audio                                         []TrackSent
	Subtitles                                     []TrackSent
	SelectedAudioTrackID, SelectedSubtitleTrackID string
	// KeptChoice is absent where nothing kept was considered.
	KeptChoice *KeptChoice
	// SubtitleWishes is nil when the Play sent no subtitle wish or picked a track.
	SubtitleWishes *SubtitleWishes
	// Rendition is the picture quality this playback actually delivers.
	Rendition Rendition
}

// SoundSent is how the sound reaches the player: as it is or converted, and
// with hls the codec and channels it has and those of the in-file track it
// came from, default, picked or copied.
type SoundSent struct {
	Sent         string
	Codec        string
	Channels     int
	FilmCodec    string
	FilmChannels int
}

// Chosen is the version that was asked for and didn't play, and why.
type Chosen struct {
	Asked   string
	Because Refusal
}

// PictureSent is the picture as it is sent, and the range it is shown in. A
// re-encoded picture also says the film's own codec and size beside them.
type PictureSent struct {
	Codec         string
	Width, Height int
	HDR, Shown    string
	FilmCodec     string
	FilmWidth     int
	FilmHeight    int
	// RangePreservation is what the delivery keeps of the film's own range.
	RangePreservation string
	SourceProfile     string
	EnhancementLayer  string
	DeliveredProfile  string
	Transform         string
}

// TrackSent is how one track of the version reaches the player.
type TrackSent struct {
	TrackID       string              // Public track identity.
	Delivery      string              // in-file, in-stream, separate-stream, webvtt, bitmap-cues or unavailable.
	FileOrder     *int                // Its place among the file's tracks of its kind; nil for one beside the film.
	Reason        string              // Why it is unavailable.
	HLSRenditions []AudioHLSRendition // All playable EXT-X-MEDIA entries across codec groups, primary first.
	// On a sound the player can switch to: the subtitle the Play's wishes give it.
	AutomaticSubtitleTrackID      string
	AutomaticSubtitleNeedsNewPlay bool
}

// planRevision is the shape of the plans this build writes and reads. A plan
// of a later shape is never read as this one.
const (
	avPlanRevision                = 2
	webVTTPlanRevision            = 3  // Adds a separately served WebVTT track.
	hdrPlanRevision               = 4  // Adds 10-bit HDR live-grid re-encode specs up to 1080p.
	hdrAboveHDPlanRevision        = 5  // Adds above-1080p 10-bit HDR live-grid re-encode specs.
	preparedPlanRevision          = 6  // Adds prepared 10-bit HDR re-encode specs.
	besidePlanRevision            = 7  // Adds a WebVTT track read from a subtitle file beside the film.
	derivedPlanRevision           = 8  // Adds a WebVTT track recognised from an image subtitle of the film.
	bitmapPlanRevision            = 9  // Adds image subtitles of the film served as bitmap cues.
	escalationPlanRevision        = 10 // Adds mid-playback escalation stream switching via activeStream.
	separateAudioPlanRevision     = 11 // Adds separate video and audio HLS streams and codec groups.
	textSubtitleLinksPlanRevision = 12 // Adds per-track WebVTT links for unselected text subtitles.
	planRevision                  = textSubtitleLinksPlanRevision
)

// Plan is what a playback's link may send: one copy, at the version of its file
// that was checked, as it is, or with hls the streams made from it.
type Plan struct {
	Revision  int    `json:"revision,omitempty"`
	Delivery  string `json:"delivery,omitempty"` // "" or file, else hls.
	Location  string `json:"location"`
	Key       string `json:"key"`
	Token     string `json:"token"`
	Size      int64  `json:"size"`
	Extension string `json:"extension"`
	MimeType  string `json:"mimeType"`
	// CopyID and StartMs, with hls: the copy the streams are made from, and
	// where the playback started on the version's clock.
	CopyID  string                `json:"copyId,omitempty"`
	StartMs int64                 `json:"startMs,omitempty"`
	Streams map[string]PlanStream `json:"streams,omitempty"`
	WebVTT  *int                  `json:"webVtt,omitempty"` // The selected subtitle's stream index in this copy, or the number of the file beside it.
	// Bitmap is the picture subtitles of this copy served as cues, by their track id to their stream index in it.
	Bitmap map[string]int `json:"bitmap,omitempty"`
	// BitmapOffered records whether bitmap cues were offered on this playback
	// independently of Plan.Revision (omitempty omits empty Bitmap maps).
	BitmapOffered bool `json:"bitmapOffered,omitempty"`
	// TextSubtitles maps each text subtitle track (embedded, beside, or OCR-derived)
	// served via its per-track WebVTT link to its stream index (or side-file number).
	TextSubtitles map[string]TextSubtitle `json:"textSubtitles,omitempty"`
	// TextSubtitlesOffered records whether per-track text subtitle links were
	// offered on this playback independently of Plan.Revision.
	TextSubtitlesOffered bool `json:"textSubtitlesOffered,omitempty"`
	// SubtitleTracks are the ids of every subtitle the playback lists, in order, including a
	// derived text track: a per-track ask for one not listed here is track-not-found.
	SubtitleTracks []string `json:"subtitleTracks,omitempty"`
	// Derived says the WebVTT is the text recognised from the image track WebVTT names.
	Derived bool `json:"derived,omitempty"`
	// Reencoded says the picture is an encode, not the film's own. The history
	// rule of a device that failed on a re-encode reads it.
	Reencoded bool `json:"reencoded,omitempty"`
	// BoundedFallback marks the one bounded compatible SDR fallback allowed when
	// a bare "re-encoded" failure report has no 7-day playback record remaining.
	BoundedFallback bool `json:"boundedFallback,omitempty"`
	// PlannedHow is the initial How answered by Play, kept so mid-play fallback
	// disclosure and getPlaybackDelivery report Play's exact schema without
	// reconstructing it from other fields.
	PlannedHow *How `json:"how,omitempty"`
	// ActiveStream names the current rendition stream in Streams (default "p",
	// or "v" for separate video and audio). Escalation appends a new stream
	// name (for example "p1") rather than overwriting "p", so different
	// encoders are never spliced inside one rendition.
	ActiveStream string `json:"activeStream,omitempty"`
	// Escalation captures the initial Play request's device statement and
	// explicit locks so any api or stream replica can evaluate sustainable
	// alternatives mid-playback using Play's own candidate ranking logic.
	Escalation *EscalationContext `json:"escalation,omitempty"`
	// SeparateAudio is true when Streams holds separate video (v) and audio
	// (a<n>) streams described by AudioGroups.
	SeparateAudio bool `json:"separateAudio,omitempty"`
	// AudioGroups describes the EXT-X-MEDIA groups and #EXT-X-STREAM-INF lines
	// of a separate-audio multivariant playlist.
	AudioGroups []PlanAudioGroup `json:"audioGroups,omitempty"`
	// CombinedReason explains why an HLS playback stayed combined (muxed).
	CombinedReason string `json:"combinedReason,omitempty"`
	// SelectedAudioTrackID records the initial active or default audio track so
	// getPlaybackDelivery reports it consistently across all deliveries.
	SelectedAudioTrackID string `json:"selectedAudioTrackId,omitempty"`
	// SelectedSubtitleTrackID records the active subtitle track so
	// getPlaybackDelivery reports it consistently across all deliveries and
	// after stream moves.
	SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId,omitempty"`
	// SubtitleWishes is what became of Play's subtitle wishes, so that
	// getPlaybackDelivery says it again.
	SubtitleWishes *SubtitleWishes `json:"subtitleWishes,omitempty"`
}

// EscalationContext stores the device statement and explicit viewer locks from
// initial Play so mid-playback recovery respects every lock across replicas.
type EscalationContext struct {
	Device                    Device  `json:"device"`
	VersionID                 string  `json:"versionId,omitempty"`
	RenditionID               *string `json:"renditionId,omitempty"`
	AudioTrackID              *string `json:"audioTrackId,omitempty"`
	SubtitleTrackID           *string `json:"subtitleTrackId,omitempty"`
	PreferredAudioLanguage    string  `json:"preferredAudioLanguage,omitempty"`
	PreferredSubtitleLanguage string  `json:"preferredSubtitleLanguage,omitempty"`
	SubtitleMode              string  `json:"subtitleMode,omitempty"`
	ShowSigns                 bool    `json:"showSigns,omitempty"`
	MaxBitrate                int64   `json:"maxBitrate,omitempty"`
	// KeptSound and KeptSubtitle are the profile's kept tracks, where Play used
	// them.
	KeptSound    *people.KeptTrack `json:"keptSound,omitempty"`
	KeptSubtitle *people.KeptTrack `json:"keptSubtitle,omitempty"`
	// SubtitlesOff says the request or the kept choice turned subtitles off.
	SubtitlesOff bool `json:"subtitlesOff,omitempty"`
	// MaxPicture is kept apart because the device holds it unexported.
	MaxPicture spec.Box `json:"maxPicture,omitzero"`
	// ServerPicture is the server's limit at Play: a change of the setting is
	// for new Plays, so a move never reads it again.
	ServerPicture spec.Box `json:"serverPicture,omitzero"`
}

func (plan Plan) activeStream() string {
	if plan.ActiveStream != "" {
		return plan.ActiveStream
	}
	if plan.SeparateAudio {
		return videoStream
	}
	return pictureStream
}

// isSeparateAudio reports whether the plan is currently delivering separate
// video (v) and audio (a<n>) streams. A row moved to a combined stream (p1, ...)
// is never treated as separate even if an older replica left SeparateAudio set.
func (plan Plan) isSeparateAudio() bool {
	return plan.SeparateAudio && plan.activeStream() == videoStream
}

func (plan Plan) activePlanStream() (PlanStream, bool) {
	stream, ok := plan.Streams[plan.activeStream()]
	return stream, ok
}

func escalationContextOf(request Request) *EscalationContext {
	esc := &EscalationContext{
		Device:                    request.Device,
		VersionID:                 request.VersionID,
		PreferredAudioLanguage:    request.PreferredAudioLanguage,
		PreferredSubtitleLanguage: request.PreferredSubtitleLanguage,
		SubtitleMode:              request.SubtitleMode,
		ShowSigns:                 request.ShowSigns,
		SubtitlesOff:              request.SubtitlesOff,
		MaxBitrate:                request.MaxBitrate,
		MaxPicture:                request.MaxPicture,
		ServerPicture:             request.ServerPicture,
	}
	if request.RenditionID != nil {
		v := *request.RenditionID
		esc.RenditionID = &v
	}
	// A kept track is recorded by its description, as no one version's pick, so
	// that a move can match it in another version.
	if request.applied.audio != "" {
		esc.KeptSound = request.kept.audio
	} else if request.AudioTrackID != nil {
		v := *request.AudioTrackID
		esc.AudioTrackID = &v
	}
	if request.applied.subtitle != "" {
		esc.KeptSubtitle = request.kept.subtitle
	} else if request.SubtitleTrackID != nil {
		v := *request.SubtitleTrackID
		esc.SubtitleTrackID = &v
	}
	return esc
}

// PlanStream is one stream of a converted playback, as decided at Play and
// never decided again: what Making makes, under which name and output, from
// which index.
type PlanStream struct {
	Spec          spec.Spec `json:"spec"`
	Hash          string    `json:"hash"`
	OutputVersion int       `json:"outputVersion"`
	ReadingID     string    `json:"readingId"`
	// IndexDigest names the keyframe index a copy is cut on. A re-encoded
	// stream has none: it is cut on a fixed grid over its length.
	IndexDigest string `json:"indexDigest,omitempty"`
	// LengthMs and Estimated, with a re-encoded stream: the picture's own
	// length that the grid covers, and whether the reading measured it.
	LengthMs  int64 `json:"lengthMs,omitempty"`
	Estimated bool  `json:"estimated,omitempty"`
	// Reencoded says the picture is an encode, not the film's own.
	Reencoded     bool  `json:"reencoded,omitempty"`
	StreamStartMs int64 `json:"streamStartMs"`
	// Variant is what the playlist above it says of the stream.
	Variant string `json:"variant"`
	// Fallback is what Making makes in place of the copy's segments it has
	// not stored, once a job finds the index wrong: an encode of the same
	// codec cut the same way. Nil for a codec with none.
	Fallback *PlanFallback `json:"fallback,omitempty"`
	// Admitted is the unchanged-worker capacity baseline under which this
	// stream was admitted, used when a track switch replaces this playback.
	// Nil for ready whole prepared renditions that needed no worker admission.
	Admitted *transcode.AdmittedBasis `json:"admitted,omitempty"`
	// PreparedFallback is true once a playback planned on a prepared rendition
	// pinned itself to the live equivalent (Spec.Prepared = false, own Hash)
	// because stored segments were missing and no worker held the prepared
	// viewer job; subsequent segments prepend init so decoders switch cleanly.
	PreparedFallback bool `json:"preparedFallback,omitempty"`
}

// UnmarshalJSON reads a stored stream. A prepared copy outlives an engine update: where this build still gives the
// copy the name the stream was planned on, the stream takes this build's output version, so that the pieces the copy
// lacks are asked of the workers that run now.
func (stream *PlanStream) UnmarshalJSON(raw []byte) error {
	type stored PlanStream
	if err := json.Unmarshal(raw, (*stored)(stream)); err != nil {
		return err
	}
	if stream.Spec.Prepared && stream.Spec.Hash() == stream.Hash {
		stream.OutputVersion = spec.OutputVersion
	}
	return nil
}

// PlanFallback is a stream's fallback encode, under its own name.
type PlanFallback struct {
	Spec spec.Spec `json:"spec"`
	Hash string    `json:"hash"`
	// Source is the film's own picture facts at Play time so fallback disclosure
	// computes exact range preservation and lost HDR/DV/resolution properties.
	Source *media.Picture `json:"source,omitempty"`
}

// pictureStream is the name of the one stream a converted playback has now:
// its picture with its sound.
const pictureStream = "p"

// candidate is one version and whether it plays now on this device: as it is,
// or, with a conversion, its picture as it is and the rest converted.
type candidate struct {
	version     collection.Version
	copy        collection.Copy
	refusal     Refusal // "" when it plays.
	cause       cause   // Why it is refused, for the operator, when its reason alone doesn't say.
	shown       string
	transform   string // Client-side Dolby Vision transform label for Direct Play, if any.
	conversion  *conversion
	fallbacks   []reencodeOption // Automatic re-encode fallbacks tried on MachinesTooSlow or MachinesBusy.
	hdrFallback Refusal          // Refusal that stepped an automatic HDR keep down (MachinesTooSlow or MachinesBusy).
	// demandPreparedHash carries an opted-in 1080p prepared rendition hash
	// across a machines-too-slow step-down or refusal so an evicted tombstone
	// is cleared for background preparation without inserting new rows.
	demandPreparedHash string
	joining            bool // Admission reported capacity joining on the last refusal.
	picks              trackPicks
	// picked are the kept choice's tracks this version is weighed with, and
	// reweigh weighs it again without them, should it not start.
	picked         keptPick
	reweigh        func(context.Context) (candidate, error)
	lacksKeptSound bool
	// unavailableAudio and unavailableSubtitle name the server-resolved picked
	// track(s) refused with TrackUnavailable, for the operator's log and trace.
	unavailableAudio    string
	unavailableSubtitle string
	// audioMissing and subtitleMissing record which track kind(s) failed to
	// match for TrackNotFound without storing raw client-supplied track IDs.
	audioMissing    bool
	subtitleMissing bool
	rendition       *Rendition // The explicit rendition asked for, when one was.
	webVTT          *int
	hintWebVTT      bool // the WebVTT link came from a soft hint, not an explicit pick
	hintAudio       bool // the audio track was chosen by preferredAudioLanguage
	hintSubtitle    bool // preferredSubtitleLanguage is met: shown, or not needed
	noWebVTT        bool // no worker reads a WebVTT track for a wish now
	wishes          SubtitleWishes
	// otherwise is the file this copy replaced for the preferred language, sent
	// where no worker takes the copy.
	otherwise *candidate
	// unhintedAudio is the audio quality the unhinted plan would deliver,
	// captured before a soft audio hint mutates the candidate so degradesAudio
	// never changes because of a hint.
	unhintedAudio *audioQuality
	// bitmap is the picture subtitles the app is given as cues, by id to their stream in the copy.
	bitmap map[string]int
	// textSubtitles is the text subtitles (embedded, beside, or OCR-derived) offered via per-track WebVTT links.
	textSubtitles map[string]TextSubtitle
	// drawsWebVTT says the app explicitly declared WebVTT support in device.subtitles.externalText.
	drawsWebVTT bool
	// capReason is why the film's own picture was not sent under the viewer's cap, when it was not.
	capReason string
	// inputs is what Making counted when it refused as machines-too-slow, for the failure record.
	inputs *admissionInputs
}

// refusalOrder is which refusal a title gives when none of its versions plays.
var refusalOrder = []Refusal{NotReady, MachinesBusy, CannotConvertNow, MachinesTooSlow, PictureLimitNotMet, ServerPictureLimitNotMet, DataCapNotMet, RenditionUnavailable, DeviceCannotPlay, CannotPlayYet, FilmUnreadable, TrackUnavailable, FilmGone}

// Start chooses the version that plays, records the playback and answers how it
// plays. A refused Play leaves nothing behind but its line in the operator's log
// and its traceable failure record.
func (service *Service) Start(ctx context.Context, who Who, request Request) (_ Started, err error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	ctx = explaining(ctx)
	request = request.limited(service.MaxPicture)
	request.deviceID = who.DeviceID
	var all []candidate
	defer func() {
		if !request.dry {
			service.logRefused(ctx, request, all, err)
		}
	}()
	request.looks = service.newLooks()
	// A spent budget: a dry run looks at capacity once and never waits.
	join := &joinBudget{}
	if !request.dry {
		join = service.newJoinBudget()
	}
	defer join.stop()
	var copies []collection.Copy
	var checking []string
	var chosen candidate
	var started Started
	var delivery string
	var asking Request
	var kept map[string]titleKept
	// A file found gone is recorded, and the choice is made again without it;
	// so is one a changed person's kept choice no longer belongs to.
	for reads := 1; ; reads++ {
		copies, checking, err = collection.Copies(ctx, service.Pool, request.TitleID)
		if err != nil {
			return Started{}, err
		}
		kept, err = service.keptFor(ctx, who, request.TitleID)
		if err != nil {
			return Started{}, err
		}
		asking = request.asking(who, kept[strings.ToLower(request.TitleID)])
		all, err = service.candidates(ctx, who, asking, copies, checking)
		if err == nil {
			err = dropUnsentSound(ctx, asking, all)
		}
		if err != nil {
			return Started{}, err
		}
		chosen, started, delivery, err = service.chooseAndStart(ctx, &who, asking, &all, join)
		if errors.Is(err, errPersonChanged) {
			if reads >= attemptsPerCandidate { // gone files count too
				return Started{}, WaitAgain
			}
			continue
		}
		if !errors.Is(err, errFileGone) && !service.refusedOverGoneFile(ctx, request, copies, err) {
			break
		}
	}
	if err != nil {
		return Started{}, service.restated(ctx, who, request, copies, checking, err)
	}
	started.KeptChoice = asking.report(chosen)
	if request.dry {
		// A preview names the file's default too, which Play's answer leaves unsaid.
		started.SelectedAudioTrackID = plannedSound(chosen, started)
		return started, nil
	}
	countCappedPlay(request, chosen)
	service.logStart(ctx, who, request.App, started.ID, request.TitleID, chosen, started.StartMs, delivery)
	service.enqueueNextEpisode(nextEpisodeRequestOf(who, asking.with(chosen.picked), chosen))
	return started, nil
}

// startFor is where the playback starts on the version's clock, clamped to its
// bounds.
func (service *Service) startFor(ctx context.Context, who Who, request Request, each candidate) (int64, error) {
	fileStart := each.copy.StartMs
	from, err := service.startFrom(ctx, who, request, fileStart)
	if err != nil {
		return 0, err
	}
	start := max(from, fileStart)
	// A version of unknown length has no end to hold the start to.
	if length := each.version.LengthMs; length != nil {
		start = min(start, fileStart+*length)
	}
	return start, nil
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

// makeRoom ends the device's live playbacks but its perDevice-1 most recently
// reported, so the one about to start is at most its perDevice-th. reported_at
// begins at started_at, so a playback with no report yet counts by its start.
// The device lock keeps a report from refreshing one between the count and the
// end, and two Plays on the device from counting the same playbacks.
func (service *Service) makeRoom(ctx context.Context, tx pgx.Tx, deviceID string) ([]endedPlayback, error) {
	if err := lockDevice(ctx, tx, deviceID); err != nil {
		return nil, err
	}
	var clock time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&clock); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `UPDATE playbacks SET ended_at = $4::timestamptz, ended_because = 'replaced'
		WHERE id IN (
			SELECT id FROM playbacks WHERE device_id = $1::uuid AND `+liveAtSQL(4, 3)+`
			ORDER BY reported_at DESC, id DESC OFFSET $2)
		RETURNING `+endedColumns,
		deviceID, perDevice-1, service.silenceMs(), clock)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[endedPlayback])
}

// stopReplaced writes the end of each playback a Play replaced and stops its
// work. They are the same device's, so the Play's app names theirs.
func (service *Service) stopReplaced(ctx context.Context, replaced []endedPlayback, app string) {
	for _, old := range replaced {
		logEnd(service.log(), old, app)
		service.stopWork(ctx, old.ID, old.ProfileID, old.DeviceID)
	}
}

// candidates are the title's versions, as its details list them, then those
// whose only copies are being checked. A version the device can't play as it is
// is weighed for playing with its picture as it is and the rest converted.
func (service *Service) candidates(ctx context.Context, who Who, request Request, copies []collection.Copy, checking []string) ([]candidate, error) {
	var all []candidate
	for _, version := range request.Versions {
		if request.VersionID != "" && request.hasPicks() && !strings.EqualFold(version.ID, request.VersionID) {
			continue
		}
		each, err := service.weighKept(ctx, who, request, version, copies)
		if err != nil {
			return nil, err
		}
		all = append(all, each)
	}
	markKeptSound(all)
	// A move to another stream names no title: it weighs only copies that are there.
	// A list's versions each have a file, so none of them is looked up as gone.
	if request.TitleID != "" && ctx.Value(asListedKey{}) == nil {
		gone, err := collection.Gone(ctx, service.Pool, request.TitleID)
		if err != nil {
			return nil, err
		}
		all = withGone(request, all, copies, checking, gone)
	}
	if request.hasPicks() && request.VersionID == "" {
		return all, nil
	}
	for _, id := range checking {
		listed := slices.ContainsFunc(all, func(each candidate) bool { return each.version.ID == id })
		if !listed {
			all = append(all, candidate{version: collection.Version{ID: id}, refusal: NotReady})
		}
	}
	return all, nil
}

// recordUnhintedDirectAudio records the audio quality an unhinted Direct Play
// of each would deliver (including a marked original default) before softPicks
// mutates the candidate.
func recordUnhintedDirectAudio(device Device, each *candidate) {
	unhinted := *each
	unhinted.unhintedAudio = nil
	unhinted.picks.audio = collection.Track{}
	unhinted.picks.audioIndex = 0
	unhinted.picks.skipOriginal = defaultSkipOriginal(device, each.version)
	originalDefault(Request{Device: device}, &unhinted)
	q := audioDelivered(unhinted)
	each.unhintedAudio = &q
}

// MaxBitrateFloor is the smallest cap Play holds: the smallest box's ceiling,
// with converted sound and the headroom.
var MaxBitrateFloor = spec.CapFloor(convertedAudioBitrate)

// capped weighs a version that plays, as it is or otherwise, under the viewer's
// cap: the film's own picture where what was measured of it holds the cap
// (keeps), else re-encoded to the largest box the cap holds, with its sound
// converted to AAC at a known rate, or refused data-cap-not-met with the cap's
// cause. A film this device can't play even without the cap stays
// device-cannot-play.
func (service *Service) capped(ctx context.Context, who Who, request Request, each *candidate) error {
	playsUncapped := each.refusal == ""
	width, _, ok := spec.CapBox(request.MaxBitrate, convertedAudioBitrate)
	if !ok {
		each.shown, each.webVTT = "", nil
		each.refusal, each.cause = DataCapNotMet, capTooLow
		return nil
	}
	if kept, err := service.keeps(ctx, request, each, width, playsUncapped); err != nil || kept {
		return err
	}
	if !playsUncapped {
		if fallback, shown, transform, ok := directPlayWithoutCopy(request, each.version, each.copy, each.picks); ok &&
			each.copy.Peak.Measured() && spec.CapHolds(request.MaxBitrate, each.copy.Peak.Bps) {
			each.refusal, each.cause, each.shown, each.transform, each.picks = "", cause{}, shown, transform, fallback
			played, _ := defaultAudio(each.version)
			if each.picks.subtitle.ID != "" && unavailableBecause(request.Device, each.version.ID, each.copy.Container, each.picks.subtitle, played.ID) != "" {
				each.offerWebVTT()
			}
			return nil
		}
	}
	each.shown, each.transform, each.webVTT = "", "", nil
	hinted := *each
	hinted.refusal = ""
	if request.hasHints() {
		softPicksConverted(request, &hinted)
	}
	converted, fallbacks, err := service.reencodeAutomatic(ctx, who, request.Device, each.version, each.copy, hinted.picks, request.MaxBitrate)
	if err != nil {
		return err
	}
	if converted != nil && !converted.prepared {
		fb, plain, plainFallbacks, ok, err := readyPreparedFallback(request, hinted,
			func(p trackPicks) (*conversion, []reencodeOption, error) {
				return service.reencodeAutomatic(ctx, who, request.Device, each.version, each.copy, p, request.MaxBitrate)
			},
			func(*conversion) bool { return true })
		if err != nil {
			return err
		}
		if ok {
			hinted, converted, fallbacks = fb, plain, plainFallbacks
		}
	}
	if converted == nil {
		// A capped re-encode is refused only where an uncapped one is, so
		// without the cap the film plays only as it is or with its picture copied.
		if !playsUncapped {
			copied, err := service.converts(ctx, request.Device, each.version, each.copy, each.picks)
			if err != nil || copied == nil {
				each.refusal = DeviceCannotPlay
				return err
			}
		}
		each.refusal, each.cause = DataCapNotMet, capNotReencoded
		return nil
	}
	each.picks = hinted.picks
	each.hintAudio, each.hintSubtitle = hinted.hintAudio, hinted.hintSubtitle
	if hinted.hintWebVTT && hinted.webVTT != nil {
		each.webVTT, each.hintWebVTT = hinted.webVTT, true
	}
	each.refusal, each.conversion, each.fallbacks = "", converted, fallbacks
	applyReencodeAudio(request, each)
	if each.webVTT == nil {
		each.offerWebVTT()
	}
	return nil
}

func (each *candidate) refuseTrack(kind, id string) {
	each.refusal = TrackUnavailable
	if id == "" {
		return
	}
	switch kind {
	case "audio":
		each.unavailableAudio = id
	case "subtitle":
		each.unavailableSubtitle = id
	}
}

// applyReencodeAudio checks that the device plays the converted sound a
// re-encode sends over HLS (stereo AAC under a data cap, or the converted
// explicit audio pick uncapped).
func applyReencodeAudio(request Request, each *candidate) {
	converted := each.conversion
	if request.MaxBitrate > 0 {
		// A cap converts the sound, picked or not, to stereo AAC: a device that
		// doesn't take it would get a stream it can't play.
		if converted.sound.Codec != "" && !request.Device.playsOverHLS(collection.Track{Codec: "aac", Channels: convertedAudioChannels}) {
			each.refuseTrack("audio", each.picks.audio.ID)
			each.cause = capSoundNotPlayed
		}
		return
	}
	if each.picks.audio.ID != "" && converted.made.AudioCopy == "" &&
		!request.Device.playsOverHLS(collection.Track{Codec: converted.sound.Codec, Channels: converted.sound.Channels}) {
		each.refuseTrack("audio", each.picks.audio.ID)
		each.cause = audioNotPlayedOverHLS
	}
}

func assess(request Request, version collection.Version, copies []collection.Copy) candidate {
	picks, audioFound, subtitleFound := picksFor(request, version)
	each := candidate{version: version, picks: picks}
	if !audioFound || !subtitleFound {
		each.refusal = TrackNotFound
		each.audioMissing = !audioFound
		each.subtitleMissing = !subtitleFound
		return each
	}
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
	if holding := copyHolding(copies, version.ID, picks); holding >= 0 {
		at = holding
	}
	if copies[at].Held {
		each.refusal = FilmGone
		return each
	}
	each.copy = copies[at]
	if audioOK, subtitleOK := each.picks.bindChecked(each.copy); !audioOK || !subtitleOK {
		if !audioOK {
			each.refuseTrack("audio", each.picks.audio.ID)
		}
		if !subtitleOK {
			each.refuseTrack("subtitle", each.picks.subtitle.ID)
		}
		if (!audioOK && each.picks.audio.Beside) || (!subtitleOK && each.picks.subtitle.Beside && !each.picks.subtitle.Text) {
			each.cause = besideTrackNotDelivered
		} else {
			each.cause = trackMissingOnCopy
		}
		return each
	}
	each.bitmap, each.drawsWebVTT = bitmapTracks(request.Device, version, each.copy), request.Device.drawsWebVTT()
	each.textSubtitles = textSubtitleTracks(request.Device, version, each.copy)
	if request.RenditionID != nil {
		return each
	}
	device := request.Device
	each.picks.skipOriginal = !shouldUseOriginalWithCopy(request, version, canCopyForAudio(request, version, each.copy))
	shown, transform, why := fileForRequest(request, version, each.copy, each.picks)
	if why == "sound-not-played" {
		if fallback, s, tr, ok := directPlayAudioFallback(request, version, each.copy, each.picks); ok {
			each.picks, shown, transform, why = fallback, s, tr, ""
		}
	}
	if why != "" {
		each.refusal = DeviceCannotPlay
		return each
	}
	played, _ := defaultAudio(version)
	if picks.subtitle.ID != "" && unavailableBecause(device, version.ID, each.copy.Container, picks.subtitle, played.ID) != "" {
		each.offerWebVTT()
	}
	each.shown, each.transform = shown, transform
	return each
}

// withRendition delivers the explicit rendition requested for one candidate,
// or refuses RenditionUnavailable without trying any other rendition. The
// rendition must be one getTitlePlayability publishes for this version and
// device, and the chosen delivery must be the same quality the rendition names.
func (service *Service) withRendition(ctx context.Context, who Who, request Request, each *candidate) error {
	if each.refusal != "" {
		return nil
	}
	failures, err := service.reencodeFailuresFor(ctx, who.DeviceID, request.Device, each.version.ID)
	if err != nil {
		return err
	}
	chosen := findRendition(renditionsForWithFailures(request.Device, each.version, each.copy, failures), *request.RenditionID)
	if chosen == nil {
		each.refusal = RenditionUnavailable
		return nil
	}
	each.rendition = chosen
	if request.MaxBitrate > 0 {
		return service.cappedRendition(ctx, who, request, each)
	}
	if chosen.ID == originalRenditionID {
		return service.originalRendition(ctx, request, each)
	}
	return service.reencodedRendition(ctx, who, request, each)
}

// fileForRequest is device.fileForTransform, treating an AV1 picture under a
// data cap as having no HLS copy so a Direct Play that holds the cap stays on
// the file's default rather than refusing or re-encoding solely for audio.
func fileForRequest(request Request, version collection.Version, found collection.Copy, picks trackPicks) (shown, transform, why string) {
	shown, transform, why = request.Device.fileForTransform(version, found, picks)
	if why == "sound-not-played" && request.MaxBitrate > 0 &&
		found.Reading.Picture != nil && found.Reading.Picture.Codec == "av1" &&
		picks.audio.ID == "" && !picks.skipOriginal {
		fallback := picks
		fallback.skipOriginal = true
		if s, tr, w := request.Device.fileForTransform(version, found, fallback); w == "" {
			return s, tr, ""
		}
	}
	return shown, transform, why
}

// canCopyForAudio reports whether the device can copy version's picture over
// HLS to deliver an audio track that cannot Direct Play in-file (treating an
// AV1 picture under a data cap as uncopyable, matching keeps).
func canCopyForAudio(request Request, version collection.Version, found collection.Copy) bool {
	if request.MaxBitrate > 0 && found.Reading.Picture != nil && found.Reading.Picture.Codec == "av1" {
		return false
	}
	_, copyWhy := request.Device.copyFact(version, found)
	return copyWhy == ""
}

// directPlayWithoutCopy tries Direct Play with an unhinted audio selection
// (marked original when allowed, else file default) when a soft
// preferredAudioLanguage hint cannot be delivered as-is or via HLS copy.
func directPlayWithoutCopy(request Request, version collection.Version, found collection.Copy, picks trackPicks) (trackPicks, string, string, bool) {
	if request.AudioTrackID != nil || !request.Device.File.ChoosesAudio || request.PreferredAudioLanguage == "" || picks.audio.ID != "" {
		return picks, "", "", false
	}
	unhinted := picks
	unhinted.skipOriginal = defaultSkipOriginal(request.Device, version)
	if shown, transform, why := request.Device.fileForTransform(version, found, unhinted); why == "" {
		return unhinted, shown, transform, true
	}
	return picks, "", "", false
}

// directPlayAudioFallback resolves a Direct Play sound-not-played failure when
// a soft preferredAudioLanguage hint caused it: it checks for a playable
// in-file track matching the hint (preserving language tier and surround
// channels while an HLS copy is available), and if no HLS copy can be made,
// falls back to unhinted Direct Play so a soft hint never turns a playable file
// into a refusal or picture conversion.
func directPlayAudioFallback(request Request, version collection.Version, found collection.Copy, picks trackPicks) (trackPicks, string, string, bool) {
	if request.AudioTrackID != nil || !request.Device.File.ChoosesAudio || request.PreferredAudioLanguage == "" || picks.audio.ID != "" {
		return picks, "", "", false
	}
	copyable := canCopyForAudio(request, version, found)
	if track, ok := bestAudioHintTrack(request.Device, version, request.PreferredAudioLanguage, copyable, false); ok &&
		request.Device.playsAudio(track) {
		trial := picks
		trial.audio = track
		if trial.bind(found) {
			if shown, transform, why := request.Device.fileForTransform(version, found, trial); why == "" {
				return picks, shown, transform, true
			}
		}
	}
	if !copyable {
		return directPlayWithoutCopy(request, version, found, picks)
	}
	return picks, "", "", false
}

// readyPreparedFallback checks whether leaving the soft audio hint unmet
// (or falling back to the file's default track when it matches the hint)
// yields a ready whole prepared rendition instead of starting a new encode.
// The caller's try function must keep any active data cap and rendition bounds.
func readyPreparedFallback(request Request, hinted candidate,
	try func(trackPicks) (*conversion, []reencodeOption, error),
	accept func(*conversion) bool,
) (candidate, *conversion, []reencodeOption, bool, error) {
	if !hinted.hintAudio || request.AudioTrackID != nil {
		return candidate{}, nil, nil, false, nil
	}
	check := func(skipOriginal bool) (candidate, *conversion, []reencodeOption, bool, error) {
		fallback := hinted
		fallback.refusal, fallback.cause, fallback.inputs = "", cause{}, nil
		fallback.clearHintAudio()
		fallback.picks.skipOriginal = skipOriginal
		plain, plainFallbacks, err := try(fallback.picks)
		if err != nil {
			return candidate{}, nil, nil, false, err
		}
		if plain == nil || !plain.prepared || !accept(plain) {
			return candidate{}, nil, nil, false, nil
		}
		probe := fallback
		probe.conversion, probe.fallbacks = plain, plainFallbacks
		applyReencodeAudio(request, &probe)
		if probe.refusal != "" {
			return candidate{}, nil, nil, false, nil
		}
		fallback.hintAudio = audioTrackMatchesHint(hinted.version, plain.soundID, request.PreferredAudioLanguage)
		return fallback, plain, plainFallbacks, true, nil
	}
	unhintedSkip := defaultSkipOriginal(request.Device, hinted.version)
	defMatches := false
	if !unhintedSkip {
		if def, hasDef := defaultAudio(hinted.version); hasDef && audioTrackMatchesHint(hinted.version, def.ID, request.PreferredAudioLanguage) {
			defMatches = true
		}
	}
	if defMatches && defaultBeatsOriginalForHint(hinted.version, request.PreferredAudioLanguage) {
		if fb, plain, fbs, ok, err := check(true); err != nil || ok {
			return fb, plain, fbs, ok, err
		}
		return check(unhintedSkip)
	}
	if fb, plain, fbs, ok, err := check(unhintedSkip); err != nil || ok {
		return fb, plain, fbs, ok, err
	}
	if defMatches {
		return check(true)
	}
	return candidate{}, nil, nil, false, nil
}

// fallbackToUnhintedDirectPlay switches a hinted HLS copy candidate back to
// unhinted Direct Play when the copy cannot be served (e.g. cap refusal or
// missing/busy worker) and the file itself fits any active data cap.
func fallbackToUnhintedDirectPlay(request Request, each *candidate) bool {
	if each.otherwise != nil {
		*each = *each.otherwise
		return true
	}
	if each.conversion == nil || each.conversion.reencoded || !each.hintAudio || request.AudioTrackID != nil {
		return false
	}
	if request.MaxBitrate > 0 && !(each.copy.Peak.Measured() && spec.CapHolds(request.MaxBitrate, each.copy.Peak.Bps)) {
		return false
	}
	basePicks := trackPicks{subtitle: each.picks.subtitle, subtitleStream: each.picks.subtitleStream}
	if request.SubtitleTrackID == nil {
		basePicks.subtitle, basePicks.subtitleStream = collection.Track{}, media.Track{}
	}
	fallback, shown, transform, ok := directPlayWithoutCopy(request, each.version, each.copy, basePicks)
	if !ok {
		return false
	}
	direct := *each
	direct.refusal, direct.cause, direct.inputs = "", cause{}, nil
	direct.conversion, direct.fallbacks = nil, nil
	direct.shown, direct.transform, direct.picks = shown, transform, fallback
	direct.hintAudio, direct.webVTT, direct.hintWebVTT, direct.hintSubtitle = false, nil, false, false
	played, _ := defaultAudio(direct.version)
	if direct.picks.subtitle.ID != "" && unavailableBecause(request.Device, direct.version.ID, direct.copy.Container, direct.picks.subtitle, played.ID) != "" {
		direct.offerWebVTT()
	}
	if direct.refusal != "" {
		return false
	}
	originalDefault(request, &direct)
	recordUnhintedDirectAudio(request.Device, &direct)
	softPicks(request, &direct)
	*each = direct
	return true
}

// originalRendition delivers the film's own picture, as the file or with its
// picture copied over HLS. It never falls back to a re-encode.
func (service *Service) originalRendition(ctx context.Context, request Request, each *candidate) error {
	device := request.Device
	each.picks.skipOriginal = !shouldUseOriginalWithCopy(request, each.version, canCopyForAudio(request, each.version, each.copy))
	played, _ := defaultAudio(each.version)
	shown, transform, fileWhy := fileForRequest(request, each.version, each.copy, each.picks)
	if fileWhy == "sound-not-played" {
		if fallback, s, tr, ok := directPlayAudioFallback(request, each.version, each.copy, each.picks); ok {
			each.picks, shown, transform, fileWhy = fallback, s, tr, ""
		}
	}
	plays := fileWhy == ""
	audioPlayable := each.picks.audio.ID == "" || unavailableBecause(device, each.version.ID, each.copy.Container, each.picks.audio, played.ID) == ""
	if plays && audioPlayable {
		each.shown, each.transform = shown, transform
		if each.picks.subtitle.ID != "" && unavailableBecause(device, each.version.ID, each.copy.Container, each.picks.subtitle, played.ID) != "" {
			each.offerWebVTT()
		}
		if request.MaxBitrate == 0 {
			originalDefault(request, each)
			softPicks(request, each)
		}
		return nil
	}
	hinted := *each
	if request.hasHints() {
		softPicksConverted(request, &hinted)
	}
	converted, err := service.converts(ctx, device, each.version, each.copy, hinted.picks)
	if err != nil {
		return err
	}
	if converted == nil {
		if fallback, s, tr, ok := directPlayWithoutCopy(request, each.version, each.copy, each.picks); ok {
			each.picks, each.shown, each.transform = fallback, s, tr
			if each.picks.subtitle.ID != "" && unavailableBecause(device, each.version.ID, each.copy.Container, each.picks.subtitle, played.ID) != "" {
				each.offerWebVTT()
			}
			if request.MaxBitrate == 0 {
				originalDefault(request, each)
				softPicks(request, each)
			}
			return nil
		}
		if plays {
			each.refuseTrack("audio", each.picks.audio.ID)
			each.cause = audioNotConverted
			return nil
		}
		each.refusal = RenditionUnavailable
		return nil
	}
	each.picks = hinted.picks
	each.hintAudio, each.hintSubtitle = hinted.hintAudio, hinted.hintSubtitle
	if hinted.hintWebVTT && hinted.webVTT != nil {
		each.webVTT, each.hintWebVTT = hinted.webVTT, true
	}
	each.conversion = converted
	if each.picks.audio.ID != "" && converted.made.AudioCopy == "" &&
		!device.playsOverHLS(collection.Track{Codec: converted.sound.Codec, Channels: converted.sound.Channels}) {
		if each.hintAudio && request.AudioTrackID == nil {
			// A soft audio hint must never refuse Play: retry with the default track.
			each.clearHintAudio()
			if request.MaxBitrate == 0 {
				each.picks.skipOriginal = defaultSkipOriginal(device, each.version)
			}
			fallbackConv, err := service.converts(ctx, device, each.version, each.copy, each.picks)
			if err != nil {
				return err
			}
			if fallbackConv == nil {
				each.refusal = RenditionUnavailable
				return nil
			}
			each.conversion = fallbackConv
		} else {
			each.refuseTrack("audio", each.picks.audio.ID)
			each.cause = audioNotPlayedOverHLS
		}
	}
	if each.webVTT == nil {
		each.offerWebVTT()
		if each.refusal == TrackUnavailable && each.hintWebVTT {
			each.refusal, each.cause, each.unavailableSubtitle = "", cause{}, ""
			each.clearHintSubtitle()
		}
	}
	return nil
}

// reencodedRendition delivers the exact re-encoded box, codec and shown range
// the chosen rendition names, or refuses RenditionUnavailable without trying
// the film's own picture or another rendition.
func (service *Service) reencodedRendition(ctx context.Context, who Who, request Request, each *candidate) error {
	chosen := each.rendition
	target, ok := targetForRendition(*chosen, *each.copy.Reading.Picture)
	if !ok {
		each.refusal = RenditionUnavailable
		return nil
	}
	hinted := *each
	if request.hasHints() {
		softPicksConverted(request, &hinted)
	}
	converted, err := service.reencodes(ctx, who, request.Device, each.version, each.copy, hinted.picks,
		chosen.box.Width, chosen.box.Height, 0, true, target)
	if err != nil {
		return err
	}
	if !matchesChosenRendition(converted, *chosen) {
		each.refusal = RenditionUnavailable
		return nil
	}
	if !converted.prepared {
		fb, plain, _, ok, err := readyPreparedFallback(request, hinted,
			func(p trackPicks) (*conversion, []reencodeOption, error) {
				c, err := service.reencodes(ctx, who, request.Device, each.version, each.copy, p,
					chosen.box.Width, chosen.box.Height, 0, true, target)
				return c, nil, err
			},
			func(c *conversion) bool { return matchesChosenRendition(c, *chosen) })
		if err != nil {
			return err
		}
		if ok {
			hinted, converted = fb, plain
		}
	}
	each.picks = hinted.picks
	each.hintAudio, each.hintSubtitle = hinted.hintAudio, hinted.hintSubtitle
	if hinted.hintWebVTT && hinted.webVTT != nil {
		each.webVTT, each.hintWebVTT = hinted.webVTT, true
	}
	each.conversion = converted
	if each.picks.audio.ID != "" && converted.made.AudioCopy == "" &&
		!request.Device.playsOverHLS(collection.Track{Codec: converted.sound.Codec, Channels: converted.sound.Channels}) {
		if each.hintAudio && request.AudioTrackID == nil {
			// A soft audio hint must never refuse Play: retry with the default track.
			each.picks.audio, each.picks.audioIndex, each.hintAudio = collection.Track{}, 0, false
			each.picks.skipOriginal = defaultSkipOriginal(request.Device, each.version)
			fallbackConv, err := service.reencodes(ctx, who, request.Device, each.version, each.copy, each.picks,
				chosen.box.Width, chosen.box.Height, 0, true, target)
			if err != nil {
				return err
			}
			if !matchesChosenRendition(fallbackConv, *chosen) {
				each.refusal = RenditionUnavailable
				return nil
			}
			each.conversion = fallbackConv
		} else {
			each.refuseTrack("audio", each.picks.audio.ID)
			each.cause = audioNotPlayedOverHLS
		}
	}
	if each.webVTT == nil {
		each.offerWebVTT()
		if each.refusal == TrackUnavailable && each.hintWebVTT {
			each.refusal, each.cause, each.unavailableSubtitle = "", cause{}, ""
			each.clearHintSubtitle()
		}
	}
	return nil
}

// cappedRendition delivers an explicit rendition under the viewer's data cap:
// the original where what was measured of it holds the cap, else a re-encode
// of the chosen box. A cap that does not hold the chosen rendition is refused
// data-cap-not-met, never met by another rendition.
func (service *Service) cappedRendition(ctx context.Context, who Who, request Request, each *candidate) error {
	chosen := each.rendition
	capWidth, _, ok := spec.CapBox(request.MaxBitrate, convertedAudioBitrate)
	if !ok {
		each.refusal, each.cause = DataCapNotMet, capTooLow
		return nil
	}
	if chosen.ID == originalRenditionID {
		return service.cappedOriginal(ctx, request, each, capWidth)
	}
	if !renditionFitsCap(*chosen, request.MaxBitrate) {
		each.refusal, each.cause = DataCapNotMet, capRenditionNotMet
		return nil
	}
	target, ok := targetForRendition(*chosen, *each.copy.Reading.Picture)
	if !ok {
		each.refusal = RenditionUnavailable
		return nil
	}
	hinted := *each
	if request.hasHints() {
		softPicksConverted(request, &hinted)
	}
	converted, err := service.reencodes(ctx, who, request.Device, each.version, each.copy, hinted.picks,
		chosen.box.Width, chosen.box.Height, request.MaxBitrate, true, target)
	if err != nil {
		return err
	}
	if matchesChosenRendition(converted, *chosen) && !converted.prepared {
		fb, plain, _, ok, err := readyPreparedFallback(request, hinted,
			func(p trackPicks) (*conversion, []reencodeOption, error) {
				c, err := service.reencodes(ctx, who, request.Device, each.version, each.copy, p,
					chosen.box.Width, chosen.box.Height, request.MaxBitrate, true, target)
				return c, nil, err
			},
			func(c *conversion) bool { return matchesChosenRendition(c, *chosen) })
		if err != nil {
			return err
		}
		if ok {
			hinted, converted = fb, plain
		}
	}
	if !matchesChosenRendition(converted, *chosen) {
		each.refusal = RenditionUnavailable
		return nil
	}
	each.picks = hinted.picks
	each.hintAudio, each.hintSubtitle = hinted.hintAudio, hinted.hintSubtitle
	if hinted.hintWebVTT && hinted.webVTT != nil {
		each.webVTT, each.hintWebVTT = hinted.webVTT, true
	}
	each.refusal, each.conversion = "", converted
	if converted.sound.Codec != "" && !request.Device.playsOverHLS(collection.Track{Codec: "aac", Channels: convertedAudioChannels}) {
		each.refuseTrack("audio", each.picks.audio.ID)
		each.cause = capSoundNotPlayed
	}
	if each.webVTT == nil {
		each.offerWebVTT()
	}
	return nil
}

func matchesChosenRendition(converted *conversion, chosen Rendition) bool {
	return converted != nil &&
		converted.picture.Codec == chosen.Picture.Codec &&
		converted.picture.Shown == chosen.Picture.Shown &&
		converted.picture.Width == chosen.Picture.Width &&
		converted.picture.Height == chosen.Picture.Height
}

// chooseAndStart picks the version that plays and records its playback (and,
// for a conversion, reserves its capacity in the same transaction). A candidate
// that cannot start now records its refusal and cause on its entry in *all so
// another version can be tried or the operator's log can report why. join is
// the one bounded wait shared by every version and every look of this decision.
func (service *Service) chooseAndStart(ctx context.Context, who *Who, request Request, all *[]candidate, join *joinBudget) (candidate, Started, string, error) {
	candidates := *all
	var asked *candidate
	giveUp := func(each *candidate) error {
		again, err := each.reweigh(ctx)
		if err != nil {
			return err
		}
		*each = again
		markKeptSound(candidates)
		return nil
	}
	if askedID := request.VersionID; askedID != "" {
		at := slices.IndexFunc(candidates, func(each candidate) bool { return each.version.ID != "" && strings.EqualFold(each.version.ID, askedID) })
		if at < 0 {
			return candidate{}, Started{}, "", VersionNotFound
		}
		asked = &candidates[at]
		for asked.refusal == "" {
			started, delivery, ok, err := service.commitAsked(ctx, who, request, asked, all, join)
			if err != nil || ok {
				return *asked, started, delivery, err
			}
			if asked.reweigh == nil || ctx.Err() != nil {
				break
			}
			if err := giveUp(asked); err != nil {
				return candidate{}, Started{}, "", err
			}
		}
		// A truthful joining refusal already spent this request's time. Running
		// another candidate on an expired context would answer unavailable.
		if ctx.Err() != nil && asked.refusal == MachinesBusy {
			return candidate{}, Started{}, "", MachinesBusy
		}
		// A size limit accepts a smaller picture, never another version.
		if request.hasPicks() || request.Device.bounded() {
			if asked.refusal == MachinesTooSlow {
				service.demandRefusedPrepared(ctx, request, []candidate{*asked})
			}
			return candidate{}, Started{}, "", asked.refusal
		}
	}
	var askedInfo *Chosen
	if asked != nil {
		askedInfo = &Chosen{Asked: asked.version.ID, Because: asked.refusal}
	}
	// A version that ranks first but cannot start now, for want of a machine,
	// steps down to its next automatic fallback (re-ranked against every other
	// version so another version's HDR keep still beats this version's SDR) or
	// gives way to the next version.
	for {
		order := bestPictureFirst(request.Device, candidates)
		if len(order) == 0 {
			break
		}
		each := &candidates[order[0]]
		candidateJoin := join
		if each.conversion != nil && each.conversion.reencoded && hasDirectFile(candidates, order[1:]) {
			candidateJoin = noJoinWait()
		}
		started, delivery, ok, err := service.commitCandidate(ctx, who, request, each, askedInfo, all, candidateJoin)
		if err != nil || ok {
			return *each, started, delivery, err
		}
		if ctx.Err() != nil && each.refusal == MachinesBusy {
			return candidate{}, Started{}, "", MachinesBusy
		}
		carrying := request.with(each.picked)
		if each.canStepDown(request.Device.bounded()) && len(each.fallbacks) > 0 {
			if _, err := service.advanceFallback(ctx, *who, carrying, each); err != nil {
				return candidate{}, Started{}, "", err
			}
		} else if each.canStepDownBusy() && len(each.fallbacks) > 0 {
			prev := *each
			if advanced, err := service.advanceBusySDR(ctx, *who, carrying, each); err != nil {
				return candidate{}, Started{}, "", err
			} else if advanced && each.conversion != nil && !each.conversion.prepared {
				// If a direct file (such as an untouched 1080p SDR copy)
				// already outranks the live SDR fallback, keep this candidate's
				// original MachinesBusy refusal and cause for the explanation.
				if next := bestPictureFirst(request.Device, candidates); len(next) > 0 && next[0] != order[0] && candidates[next[0]].conversion == nil {
					prev.fallbacks = nil
					*each = prev
				}
			}
		} else if each.refusal != "" && len(each.fallbacks) > 0 {
			if _, err := service.advancePreparedReady(ctx, *who, carrying, each); err != nil {
				return candidate{}, Started{}, "", err
			}
		}
		if each.refusal != "" && each.reweigh != nil {
			if err := giveUp(each); err != nil {
				return candidate{}, Started{}, "", err
			}
		}
	}
	if asked != nil {
		if asked.refusal == MachinesTooSlow {
			service.demandRefusedPrepared(ctx, request, candidates)
		}
		return candidate{}, Started{}, "", asked.refusal
	}
	for _, refusal := range refusalOrder {
		if slices.ContainsFunc(candidates, func(each candidate) bool { return each.refusal == refusal }) {
			if refusal == MachinesTooSlow {
				service.demandRefusedPrepared(ctx, request, candidates)
			}
			return candidate{}, Started{}, "", refusal
		}
	}
	if request.hasTrackPicks() {
		return candidate{}, Started{}, "", TrackNotFound
	}
	return candidate{}, Started{}, "", NotReady
}

func hasDirectFile(candidates []candidate, rest []int) bool {
	return slices.ContainsFunc(rest, func(idx int) bool {
		return candidates[idx].conversion == nil && candidates[idx].refusal == ""
	})
}

// commitAsked tries an explicitly requested version through its own automatic
// fallback chain (for example HDR to SDR on MachinesTooSlow) before giving way
// to another version: a version asked for that can start plays whatever ranks
// above it.
func (service *Service) commitAsked(ctx context.Context, who *Who, request Request, asked *candidate, all *[]candidate, join *joinBudget) (Started, string, bool, error) {
	carrying := request.with(asked.picked)
	for {
		started, delivery, ok, err := service.commitCandidate(ctx, who, request, asked, nil, all, join)
		if err != nil || ok {
			return started, delivery, ok, err
		}
		if asked.refusal == "" {
			continue // the file, in place of a copy no worker took
		}
		if len(asked.fallbacks) == 0 || (ctx.Err() != nil && asked.refusal == MachinesBusy) {
			return Started{}, "", false, nil
		}
		var advanced bool
		if asked.canStepDown(request.Device.bounded()) {
			advanced, err = service.advanceFallback(ctx, *who, carrying, asked)
		} else if asked.canStepDownBusy() {
			advanced, err = service.advanceBusySDR(ctx, *who, carrying, asked)
		} else {
			advanced, err = service.advancePreparedReady(ctx, *who, carrying, asked)
		}
		if err != nil || !advanced {
			return Started{}, "", false, err
		}
	}
}

// advancePreparedReady checks remaining automatic fallback options (in
// preference order: ready prepared HDR first, then ready prepared SDR) after a
// non-step-down automatic HDR refusal (such as no worker running, joining
// capacity, or busy cluster). It serves only an already-whole prepared
// rendition, never starts a live or on-demand job, never emits
// machines-too-slow in how.why, and leaves each's refusal untouched when no
// whole prepared rendition is ready.
func (service *Service) advancePreparedReady(ctx context.Context, who Who, request Request, each *candidate) (bool, error) {
	if each.conversion == nil || !each.conversion.made.HDRReencode() {
		return false, nil
	}
	fallbacks := each.fallbacks
	each.fallbacks = nil
	if len(fallbacks) == 0 {
		return false, nil
	}
	failures, err := service.reencodeFailuresFor(ctx, who.DeviceID, request.Device, each.version.ID)
	if err != nil {
		return false, err
	}
	for _, opt := range fallbacks {
		converted, err := service.reencodesWithFailures(ctx, request.Device, each.version, each.copy, each.picks,
			opt.boxWidth, opt.boxHeight, request.MaxBitrate, false, opt.target, failures, "")
		if err != nil {
			return false, err
		}
		probe := *each
		if converted == nil || !converted.prepared {
			fb, plain, _, ok, err := readyPreparedFallback(request, *each,
				func(p trackPicks) (*conversion, []reencodeOption, error) {
					c, err := service.reencodesWithFailures(ctx, request.Device, each.version, each.copy, p,
						opt.boxWidth, opt.boxHeight, request.MaxBitrate, false, opt.target, failures, "")
					return c, nil, err
				},
				func(*conversion) bool { return true })
			if err != nil {
				return false, err
			}
			if !ok {
				passedOver(ctx, each.version.ID, liveWay(opt.target.codec, opt.target.shown, opt.width, opt.height), "not-prepared")
				continue
			}
			probe, converted = fb, plain
		}
		probe.refusal, probe.cause, probe.inputs, probe.conversion = "", cause{}, nil, converted
		applyReencodeAudio(request, &probe)
		if probe.refusal != "" {
			noteRefused(ctx, probe)
			continue
		}
		noteRefused(ctx, *each)
		noteCapacityRefused(ctx, request.Device, *each)
		*each = probe
		return true, nil
	}
	return false, nil
}

// canStepDown reports whether automatic Play should step down to a smaller or
// lighter fallback option: no current worker (or pair) can hold this one even
// empty, with no capacity joining, or, under a size limit, machines are busy.
func (each candidate) canStepDown(bounded bool) bool {
	return each.refusal == MachinesTooSlow ||
		// Under a size limit a smaller size is what the viewer asked to accept.
		bounded && each.refusal == MachinesBusy ||
		(each.refusal == CannotConvertNow && (each.cause.code == "no_worker_has_memory" || each.cause.code == "no_worker_has_scratch"))
}

// canStepDownBusy reports whether an automatic HDR keep refused purely for
// busy room (not joining capacity or an unconfirmed start-up rehearsal) should
// check ready prepared renditions and otherwise step down to the SDR tone-map.
func (each candidate) canStepDownBusy() bool {
	return each.refusal == MachinesBusy &&
		!each.joining &&
		each.conversion != nil && each.conversion.made.HDRReencode() &&
		each.cause.code != capacityJoining.code &&
		each.cause.code != rehearsalUnconfirmed.code
}

// advanceBusySDR serves a ready prepared rendition if one exists, else tries
// the SDR tone-map option (recording MachinesBusy in how.why) and clears
// remaining fallbacks so Play never cascades to a lower resolution on overload.
// When neither applies it leaves each's MachinesBusy refusal untouched.
func (service *Service) advanceBusySDR(ctx context.Context, who Who, request Request, each *candidate) (bool, error) {
	fallbacks := each.fallbacks
	if ok, err := service.advancePreparedReady(ctx, who, request, each); err != nil || ok {
		return ok, err
	}
	for _, opt := range fallbacks {
		if opt.target != sdrTarget {
			continue
		}
		failures, err := service.reencodeFailuresFor(ctx, who.DeviceID, request.Device, each.version.ID)
		if err != nil {
			return false, err
		}
		converted, err := service.reencodesWithFailures(ctx, request.Device, each.version, each.copy, each.picks,
			opt.boxWidth, opt.boxHeight, request.MaxBitrate, false, opt.target, failures, MachinesBusy)
		if err != nil {
			return false, err
		}
		if converted == nil {
			return false, nil
		}
		probe := *each
		probe.refusal, probe.cause, probe.inputs, probe.conversion = "", cause{}, nil, converted
		probe.fallbacks, probe.hdrFallback = nil, MachinesBusy
		applyReencodeAudio(request, &probe)
		if probe.refusal != "" {
			noteRefused(ctx, probe)
			return false, nil
		}
		noteRefused(ctx, *each)
		noteCapacityRefused(ctx, request.Device, *each)
		*each = probe
		return true, nil
	}
	return false, nil
}

// advanceFallback builds the next automatic re-encode option for each after a
// refusal canStepDown allows, clearing each.refusal so ranking can re-weigh it.
func (service *Service) advanceFallback(ctx context.Context, who Who, request Request, each *candidate) (bool, error) {
	if each.conversion != nil && each.conversion.made.HDRReencode() {
		if each.refusal == MachinesTooSlow || each.refusal == MachinesBusy {
			each.hdrFallback = each.refusal
		}
	} else if each.refusal == MachinesTooSlow && each.conversion != nil && each.conversion.demandPrepared && each.conversion.preparedHash != "" {
		each.demandPreparedHash = each.conversion.preparedHash
	}
	noteRefused(ctx, *each)
	noteCapacityRefused(ctx, request.Device, *each)
	for len(each.fallbacks) > 0 {
		next := each.fallbacks[0]
		each.fallbacks = each.fallbacks[1:]
		failures, err := service.reencodeFailuresFor(ctx, who.DeviceID, request.Device, each.version.ID)
		if err != nil {
			return false, err
		}
		converted, err := service.reencodesWithFailures(ctx, request.Device, each.version, each.copy, each.picks,
			next.boxWidth, next.boxHeight, request.MaxBitrate, false, next.target, failures, each.hdrFallback)
		if err != nil {
			return false, err
		}
		if converted == nil {
			continue
		}
		if each.demandPreparedHash != "" {
			if converted.preparedHash == "" {
				converted.preparedHash = each.demandPreparedHash
			}
			for _, alt := range converted.gpuFallbacks {
				if alt.preparedHash == "" {
					alt.preparedHash = each.demandPreparedHash
				}
			}
			if converted.cpuFallback != nil && converted.cpuFallback.preparedHash == "" {
				converted.cpuFallback.preparedHash = each.demandPreparedHash
			}
		}
		probe := *each
		if !converted.prepared {
			fb, plain, _, ok, err := readyPreparedFallback(request, *each,
				func(p trackPicks) (*conversion, []reencodeOption, error) {
					c, err := service.reencodesWithFailures(ctx, request.Device, each.version, each.copy, p,
						next.boxWidth, next.boxHeight, request.MaxBitrate, false, next.target, failures, each.hdrFallback)
					return c, nil, err
				},
				func(*conversion) bool { return true })
			if err != nil {
				return false, err
			}
			if ok {
				probe, converted = fb, plain
			}
		}
		probe.refusal, probe.cause, probe.inputs, probe.conversion = "", cause{}, nil, converted
		applyReencodeAudio(request, &probe)
		if probe.refusal == "" {
			*each = probe
			return true, nil
		}
		noteRefused(ctx, probe)
	}
	return false, nil
}

// demandRefusedPrepared clears an evicted tombstone on any opted-in 1080p
// prepared rendition whose Play was refused machines-too-slow so background
// preparation remakes it on an idle pass. It inserts no row and never runs for
// dry-run Simulate calls.
func (service *Service) demandRefusedPrepared(ctx context.Context, request Request, candidates []candidate) {
	if request.dry || service.Pool == nil {
		return
	}
	for _, each := range candidates {
		if each.refusal != MachinesTooSlow {
			continue
		}
		hash := each.demandPreparedHash
		if hash == "" && each.conversion != nil && each.conversion.demandPrepared && !each.conversion.made.HDRReencode() {
			hash = each.conversion.preparedHash
		}
		if hash == "" {
			continue
		}
		if err := pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
			return transcode.DemandPreparedIn(ctx, tx, hash)
		}); err != nil {
			slog.Warn("clearing evicted prepared rendition tombstone after refusal failed", "spec", hash, "error", err)
		}
	}
}

// noteRefused notes why the conversion the candidate holds is not the one sent:
// the worker state or resource that refused it, else its refusal.
func noteRefused(ctx context.Context, each candidate) {
	if converted := each.conversion; converted != nil && converted.reencoded {
		way := liveWay(converted.picture.Codec, converted.picture.Shown, converted.picture.Width, converted.picture.Height)
		passedOver(ctx, each.version.ID, way, cmp.Or(each.cause.code, string(each.refusal)))
	}
}

// personMoved says a playback was about to be written for the person its
// request was read as, and the device acts as another by now. It never leaves
// commitCandidate.
type personMoved struct{ now string }

func (personMoved) Error() string { return "the device acts as another person" }

// attemptsPerCandidate is how many times a Play writes its playback for a person
// before it answers WaitAgain: a device that changes person faster than a Play can
// start would otherwise keep it, and the locks of its conversion, from every other Play.
const attemptsPerCandidate = 4

// commitCandidate is commitFor, started over as the person the device acts as
// whenever the playback is about to be written for another: a person removed,
// purged or selected since the request was read must neither hold the playback
// nor set where it starts. who becomes that person, so the Play's next version
// starts as them too.
func (service *Service) commitCandidate(ctx context.Context, who *Who, request Request, each *candidate, asked *Chosen, all *[]candidate, join *joinBudget) (Started, string, bool, error) {
	if service.fileGone(ctx, request, each.copy.ID) {
		return Started{}, "", false, errFileGone
	}
	return startOver(who, func(as Who) (Started, string, bool, error) {
		if request.readAs != "" && request.readAs != as.ProfileID {
			return Started{}, "", false, errPersonChanged
		}
		return service.commitFor(ctx, as, request.with(each.picked), each, asked, all, join)
	})
}

// startOver runs commit as who, and again as the person the device is on each time
// that is another, until commit has run attemptsPerCandidate times.
func startOver(who *Who, commit func(Who) (Started, string, bool, error)) (Started, string, bool, error) {
	for attempt := 1; ; attempt++ {
		started, delivery, ok, err := commit(*who)
		var moved personMoved
		if !errors.As(err, &moved) {
			return started, delivery, ok, err
		}
		if attempt == attemptsPerCandidate {
			return Started{}, "", false, WaitAgain
		}
		who.ProfileID = moved.now
	}
}

// commitFor records a chosen playback, reserving conversion capacity in
// the same transaction when each needs conversion. It returns ok=false when the
// conversion was refused for capacity or worker state, with each.refusal and
// each.cause populated so the caller can try another version or refuse Play.
func (service *Service) commitFor(ctx context.Context, who Who, request Request, each *candidate, asked *Chosen, all *[]candidate, join *joinBudget) (Started, string, bool, error) {
	start, err := service.startFor(ctx, who, request, *each)
	if err != nil {
		return Started{}, "", false, err
	}
	// A wish may yet call for WebVTT once the sound is settled, so it asks for a
	// worker too. A preview takes one to be there.
	if !isPreview(ctx) && (each.webVTT != nil || request.SubtitleTrackID == nil && request.wishesSubtitles() && each.drawsWebVTT) {
		alive, err := service.workerAlive(ctx)
		noDelivery := !alive || err != nil
		each.noWebVTT = noDelivery
		if noDelivery && each.hintWebVTT {
			// A hint never refuses: without a worker, or with its liveness
			// unreadable, fall back to the next deliverable non-WebVTT track
			// (in-file or bitmap cues), leaving the hint unmet only if none exists.
			each.fallbackHintSubtitleWithoutWebVTT(request)
		} else if noDelivery && each.webVTT != nil {
			if each.reweigh != nil {
				each.refusal, each.cause = CannotConvertNow, noWorker
				return Started{}, "", false, nil // weighed again without what is kept
			}
			if fallbackToUnhintedDirectPlay(request, each) {
				return Started{}, "", false, nil // the file, ranked again
			}
			*all = []candidate{{version: each.version, refusal: CannotConvertNow, cause: noWorker}}
			return Started{}, "", false, CannotConvertNow
		}
	}
	if each.conversion != nil {
		target := each.conversion
		if target.onDemand != nil {
			target = target.onDemand
		}
		if sep, reason := planSeparateAudio(request.Device, each.version, each.copy, target, request.MaxBitrate); sep != nil {
			target.separate = sep
			target.combinedReason = ""
		} else {
			target.separate = nil
			target.combinedReason = reason
			if target.preparedVideo {
				target.prepared = false
				target.preparedVideo = false
				target.made.Prepared = false
			}
		}
		if target != each.conversion && each.conversion.separate == nil {
			// Also populate the live fallback's separate plan in case on-demand
			// prepared cannot be held and falls back to live.
			if sep, reason := planSeparateAudio(request.Device, each.version, each.copy, each.conversion, request.MaxBitrate); sep != nil {
				each.conversion.separate = sep
				each.conversion.combinedReason = ""
			} else {
				each.conversion.separate = nil
				each.conversion.combinedReason = reason
			}
		}
		for _, alt := range each.conversion.gpuFallbacks {
			if alt.separate == nil {
				if sep, reason := planSeparateAudio(request.Device, each.version, each.copy, alt, request.MaxBitrate); sep != nil {
					alt.separate = sep
					alt.combinedReason = ""
				} else {
					alt.separate = nil
					alt.combinedReason = reason
				}
			}
		}
		if each.conversion.cpuFallback != nil && each.conversion.cpuFallback.separate == nil {
			if sep, reason := planSeparateAudio(request.Device, each.version, each.copy, each.conversion.cpuFallback, request.MaxBitrate); sep != nil {
				each.conversion.cpuFallback.separate = sep
				each.conversion.cpuFallback.combinedReason = ""
			} else {
				each.conversion.cpuFallback.separate = nil
				each.conversion.cpuFallback.combinedReason = reason
			}
		}
	}
	playbackID := uuid.NewString()
	secret, hash, err := newSecret()
	if err != nil {
		return Started{}, "", false, err
	}
	var evicted []endedPlayback
	var started Started
	// The plan and answer are built from the conversion that actually won admission: a prepared candidate may fall
	// back to the live one on a slow worker, and neither the stored plan nor how may describe the other.
	insertPlayback := func(tx pgx.Tx, final *conversion) error {
		if final != nil && final.separate != nil {
			synced := *final
			synced.why = slices.Clone(final.why)
			syncSeparateSound(&synced)
			final = &synced
		}
		chosen := *each
		chosen.conversion = final
		// The sound is settled now: the subtitle wishes are decided against it.
		chosen.settleSubtitle(request, final != nil)
		started = answer(request, chosen, asked, start)
		if request.VersionID == "" {
			started.Why = withPictureLimit(request.Device, chosen, *all, started.Why)
		}
		started.Why = namedLimits(request.MaxPicture, request.ServerPicture, started.Why)
		if request.dry {
			each.conversion = final
			return nil
		}
		started.Secret = secret
		planned := planOf(chosen, started)
		if started.Delivery == "hls" {
			planned.Escalation = escalationContextOf(request)
		}
		plan, err := json.Marshal(recordedPlan{planned, explanationOf(ctx, request, *all, &chosen, started, "")})
		if err != nil {
			return err
		}
		if err := service.checkAccountLimit(ctx, tx, who); err != nil {
			return err
		}
		evicted, err = service.makeRoom(ctx, tx, who.DeviceID)
		if err != nil {
			return err
		}
		// The device's row comes last, after the playbacks makeRoom ended, as in a report: a purge deletes a person's
		// playbacks and then moves their devices, so a Play that held the row first could deadlock with it. The row
		// stays shared to the end of the transaction, so a selection or a purge orders before or after the playback.
		// Not the account's lock: this transaction may hold the conversion's locks, and a wait for an account would
		// stall every conversion behind it. A Play that starts over, or finds the device signed out, rolls back what
		// makeRoom ended with the rest, and nothing is stopped before the commit.
		acting, err := people.DeviceProfileIn(ctx, tx, who.DeviceID)
		if errors.Is(err, pgx.ErrNoRows) {
			return people.NotSignedIn
		}
		if err != nil {
			return err
		}
		if acting != who.ProfileID {
			return personMoved{now: acting}
		}
		pinRequired, err := people.DevicePinRequiredIn(ctx, tx, who.DeviceID)
		if err != nil {
			return err
		}
		if pinRequired {
			return people.PinRequired
		}
		allowed, err := finding.PlaybackTitleAllowedIn(ctx, tx, who.ProfileID, request.TitleID, each.version.ID)
		if err != nil {
			return err
		}
		if !allowed {
			return finding.ErrNotFound
		}
		if err := people.TouchDeviceActivity(ctx, tx, who.DeviceID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms, length_ms)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id::text`,
			playbackID, hash, who.DeviceID, who.ProfileID, request.TitleID, each.version.ID, plan, each.copy.StartMs, start, start, each.version.LengthMs).Scan(&started.ID); err != nil {
			return err
		}
		// The operator's log reads the candidate afterwards: let it name the spec that was actually reserved.
		each.conversion = final
		return nil
	}
	if each.conversion == nil {
		if request.dry {
			started = answer(request, *each, asked, start)
			if request.VersionID == "" {
				started.Why = withPictureLimit(request.Device, *each, *all, started.Why)
			}
			started.Why = namedLimits(request.MaxPicture, request.ServerPicture, started.Why)
			return started, "", true, nil
		}
		err = pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error { return insertPlayback(tx, nil) })
		if err == nil {
			service.stopReplaced(ctx, evicted, request.App)
		}
		return started, "", err == nil, err
	}
	if isPreview(ctx) {
		final, err := service.idleChoice(ctx, each.conversion)
		if err != nil {
			return Started{}, "", false, err
		}
		err = insertPlayback(nil, final) // dry: answers and writes nothing
		return started, "", err == nil, err
	}
	delivery, refusal, why, inputs, joining, err := service.reserve(ctx, who, request.TitleID, each.conversion, start, playbackID, len(each.fallbacks) > 0, insertPlayback, join, request.dry)
	if err != nil {
		return Started{}, "", false, err
	}
	if refusal != "" {
		if fallbackToUnhintedDirectPlay(request, each) {
			return Started{}, "", false, nil // the file, ranked again
		}
		if each.hdrFallback == MachinesBusy {
			refusal, why, inputs = MachinesBusy, workersBusy, nil
		}
		each.refusal, each.cause, each.inputs, each.joining = refusal, why, inputs, joining
		return Started{}, "", false, nil
	}
	each.joining = false
	service.stopReplaced(ctx, evicted, request.App)
	return started, delivery, true, nil
}

func lengthOf(version collection.Version) int64 {
	if version.LengthMs == nil {
		return 0
	}
	return *version.LengthMs
}

// answer is how the chosen version plays: every part sent as it is, or its
// picture as it is and the rest converted.
func answer(request Request, chosen candidate, asked *Chosen, start int64) Started {
	selectedAudioID := chosen.picks.audio.ID
	if selectedAudioID == "" && chosen.hintAudio {
		if chosen.conversion != nil && chosen.conversion.soundID != "" {
			selectedAudioID = chosen.conversion.soundID
		} else if played, ok := defaultAudio(chosen.version); ok {
			selectedAudioID = played.ID
		}
	}
	// Unasked, a conversion's sound is named unless the app would assume it: the
	// file's default, where the file marks no other track as original.
	if selectedAudioID == "" && chosen.conversion != nil && chosen.conversion.soundID != "" {
		def, _ := defaultAudio(chosen.version)
		orig, marked := originalAudio(chosen.version)
		if chosen.conversion.soundID != def.ID || !chosen.picks.skipOriginal && marked && orig.ID != def.ID {
			selectedAudioID = chosen.conversion.soundID
		}
	}
	started := Started{
		TitleID: request.TitleID, VersionID: chosen.version.ID, Chosen: asked, Delivery: "file",
		LengthMs: lengthOf(chosen.version), FileStartMs: chosen.copy.StartMs, StartMs: start,
		Picture: pictureSent(request.Device, chosen),
		Sound:   SoundSent{Sent: "as-it-is"}, Why: []string{},
		SelectedAudioTrackID: selectedAudioID, SelectedSubtitleTrackID: chosen.picks.subtitle.ID,
	}
	if chosen.wishes != (SubtitleWishes{}) {
		started.SubtitleWishes = &chosen.wishes
	}
	if chosen.conversion == nil {
		started.Extension, started.MimeType = fileType(chosen.copy)
		started.Audio, started.Subtitles = tracksSent(request.Device, chosen.version, chosen.copy.Container, chosen.picks, chosen.webVTT != nil)
		markCues(started.Subtitles, chosen.bitmap)
		started.Subtitles = markTextSubtitles(started.Subtitles, chosen.textSubtitles, chosen.version)
		sayWhatANewPlayCouldDo(request.Device, chosen, started.Subtitles)
		markAutomaticSubtitles(request, chosen, &started)
		started.Rendition = renditionOfStarted(started)
		return started
	}
	converted := chosen.conversion
	started.Delivery, started.MimeType = "hls", "application/vnd.apple.mpegurl"
	started.StreamStartMs = &converted.streamStartMs
	started.Sound, started.Why = converted.sound, converted.why
	if converted.separate != nil {
		started.SelectedAudioTrackID = converted.soundID
		started.Audio, started.Subtitles = tracksSeparate(chosen.version, chosen.picks, converted.separate.trackEntries)
	} else {
		started.Audio, started.Subtitles = tracksInStream(chosen.version, chosen.picks, converted.soundID)
	}
	markCues(started.Subtitles, chosen.bitmap)
	started.Subtitles = markTextSubtitles(started.Subtitles, chosen.textSubtitles, chosen.version)
	sayWhatANewPlayCouldDo(request.Device, chosen, started.Subtitles)
	markAutomaticSubtitles(request, chosen, &started)
	started.Rendition = renditionOfStarted(started)
	return started
}

// sayWhatANewPlayCouldDo sets the reason of each subtitle the answer can't
// send: cannot-play where the app named it, not-yet where a new Play could show
// it, player-cannot-show where none could on this player.
func sayWhatANewPlayCouldDo(device Device, chosen candidate, subtitles []TrackSent) {
	for at, sent := range subtitles {
		if sent.Delivery != "unavailable" {
			continue
		}
		index := slices.IndexFunc(chosen.version.Tracks, func(track collection.Track) bool { return track.ID == sent.TrackID })
		track := chosen.version.Tracks[index]
		_, cues := chosen.bitmap[track.ID]
		_, held := copyTrack(chosen.copy, track)
		// A text file beside another copy of this version is read from that copy.
		elsewhere := track.Beside && !held && track.Text && device.drawsWebVTT()
		inFile := !track.Beside && slices.Contains(device.Delivery, "file") && device.showsFileSubtitle(chosen.copy.Container, track.Codec)
		switch {
		case device.cannot(chosen.version.ID, track.ID):
			subtitles[at].Reason = "cannot-play"
		case cues || inFile || elsewhere || webVTTDeliverable(device, chosen.copy, track):
			subtitles[at].Reason = "not-yet"
		default:
			subtitles[at].Reason = "player-cannot-show"
		}
	}
}

// tracksSeparate lists every track of a separate-AV converted playback.
func tracksSeparate(version collection.Version, picks trackPicks, entries map[string]TrackSent) (audio, subtitles []TrackSent) {
	audio, subtitles = []TrackSent{}, []TrackSent{}
	for _, track := range version.Tracks {
		if track.Kind == "audio" {
			if sent, ok := entries[track.ID]; ok {
				audio = append(audio, sent)
			} else {
				audio = append(audio, TrackSent{TrackID: track.ID, Delivery: "unavailable", Reason: "not-yet"})
			}
			continue
		}
		sent := TrackSent{TrackID: track.ID, Delivery: "unavailable", Reason: "not-yet"}
		if track.ID == picks.subtitle.ID {
			sent.Delivery, sent.Reason = "webvtt", ""
		}
		subtitles = append(subtitles, sent)
	}
	if picks.subtitle.Derived {
		subtitles = append(subtitles, derivedSent(picks.subtitle))
	}
	return audio, subtitles
}

// pictureSent is the picture the player receives from the chosen version: the
// film's own, as the file or copied into an HLS stream, or a re-encode of it.
func pictureSent(device Device, chosen candidate) PictureSent {
	picture := chosen.copy.Reading.Picture
	sent := PictureSent{Codec: picture.Codec, Width: picture.Width, Height: picture.Height, HDR: picture.HDR(), Shown: chosen.shown}
	transform := ""
	switch converted := chosen.conversion; {
	case converted == nil:
		transform = chosen.transform
	case converted.reencoded:
		sent = converted.picture
	default:
		sent.Shown = shownOverHLS(device, *picture)
		if converted.made.StripDolbyVision {
			// The Dolby Vision layers are gone, so the picture's own range is
			// the HDR10 base the player shows.
			sent.HDR = sent.Shown
		}
	}
	// Read from the film's own picture: sent.HDR above can already be the base
	// layer, which would make a stripped Dolby Vision film look untouched.
	reencoded := chosen.conversion != nil && chosen.conversion.reencoded
	sent.RangePreservation = rangePreservationFor(*picture, sent.Shown, reencoded, transform)
	dv := dvFieldsOf(*picture, sent.Shown, transform)
	sent.SourceProfile = dv.sourceProfile
	sent.EnhancementLayer = dv.enhancementLayer
	sent.DeliveredProfile = dv.deliveredProfile
	sent.Transform = dv.transform
	return sent
}

// shownOverHLS is the range the player shows the picture in over HLS.
func shownOverHLS(device Device, picture media.Picture) string {
	if !device.holds(picture.Width, picture.Height) {
		return ""
	}
	video := device.Video
	if device.HLS != nil && device.HLS.Video != nil {
		video = device.HLS.Video
	}
	for _, each := range video {
		if shown, ok := each.shows(picture); ok {
			return shown
		}
	}
	return ""
}

// tracksInStream lists every track of a converted version: the track whose
// sound is in the stream is the one audio entry marked in-stream, with no
// reason. Only the chosen subtitle has a link.
func tracksInStream(version collection.Version, picks trackPicks, soundID string) (audio, subtitles []TrackSent) {
	audio, subtitles = []TrackSent{}, []TrackSent{}
	for _, track := range version.Tracks {
		sent := TrackSent{TrackID: track.ID, Delivery: "unavailable", Reason: "not-yet"}
		if track.ID == soundID {
			sent.Delivery, sent.Reason = "in-stream", ""
		}
		if track.ID == picks.subtitle.ID {
			sent.Delivery, sent.Reason = "webvtt", ""
		}
		if track.Kind == "audio" {
			audio = append(audio, sent)
			continue
		}
		subtitles = append(subtitles, sent)
	}
	if picks.subtitle.Derived {
		subtitles = append(subtitles, derivedSent(picks.subtitle))
	}
	return audio, subtitles
}

// recordedPlan is a playback's plan as stored, with why it was chosen for the
// operator. It lives and is deleted with the playback.
type recordedPlan struct {
	Plan
	Explain Explanation `json:"explain"`
}

// plannedSound is the sound the playback's link sends: the one the answer
// names, else the one the conversion takes, else the version's default.
func plannedSound(chosen candidate, started Started) string {
	switch {
	case started.SelectedAudioTrackID != "":
		return started.SelectedAudioTrackID
	case chosen.conversion != nil && chosen.conversion.soundID != "":
		return chosen.conversion.soundID
	}
	def, _ := defaultAudio(chosen.version)
	return def.ID
}

// planOf is what the playback's link may send.
func planOf(chosen candidate, started Started) Plan {
	plan := Plan{Revision: avPlanRevision, Delivery: started.Delivery, Location: chosen.copy.Location, Key: chosen.copy.Key,
		Token: chosen.copy.Token, Size: chosen.copy.Size, Extension: started.Extension, MimeType: started.MimeType,
		SelectedSubtitleTrackID: started.SelectedSubtitleTrackID, SubtitleWishes: started.SubtitleWishes}
	plan.SelectedAudioTrackID = plannedSound(chosen, started)
	if chosen.webVTT != nil {
		plan.Revision, plan.CopyID, plan.WebVTT = webVTTPlanRevision, chosen.copy.ID, chosen.webVTT
		switch {
		case chosen.picks.subtitle.Derived:
			// An older build reads the number as a text track of the film's own file,
			// which the picture subtitle is not.
			plan.Revision, plan.Derived = derivedPlanRevision, true
		case chosen.picks.subtitle.Beside:
			// An older build reads the number as a track of the film's own file.
			plan.Revision = besidePlanRevision
		}
	}
	if chosen.bitmap != nil {
		plan.Revision, plan.CopyID, plan.Bitmap, plan.BitmapOffered = bitmapPlanRevision, chosen.copy.ID, cueTracks(started.Subtitles, chosen.bitmap), true
		plan.SubtitleTracks = make([]string, len(started.Subtitles))
		for at, sent := range started.Subtitles {
			plan.SubtitleTracks[at] = sent.TrackID
		}
	}
	if chosen.textSubtitles != nil {
		plan.Revision = max(plan.Revision, textSubtitleLinksPlanRevision)
		plan.CopyID = chosen.copy.ID
		plan.TextSubtitles = deliveredTextTracks(started.Subtitles, chosen.textSubtitles)
		plan.TextSubtitlesOffered = true
		if plan.SubtitleTracks == nil {
			plan.SubtitleTracks = make([]string, len(started.Subtitles))
			for at, sent := range started.Subtitles {
				plan.SubtitleTracks[at] = sent.TrackID
			}
		}
	}
	converted := chosen.conversion
	if converted == nil {
		planned := HowOf(started)
		plan.PlannedHow = &planned
		return plan
	}
	if converted.made.HDRReencode() {
		switch {
		case converted.made.Prepared:
			plan.Revision = max(plan.Revision, preparedPlanRevision)
		case converted.made.AboveHD():
			plan.Revision = max(plan.Revision, hdrAboveHDPlanRevision)
		default:
			plan.Revision = max(plan.Revision, hdrPlanRevision)
		}
	}
	plan.CopyID, plan.StartMs = chosen.copy.ID, started.StartMs
	planned := HowOf(started)
	plan.PlannedHow = &planned
	plan.Reencoded = converted.reencoded
	plan.BoundedFallback = converted.boundedFallback
	if converted.separate != nil {
		plan.Revision = max(plan.Revision, separateAudioPlanRevision)
		plan.SeparateAudio = true
		plan.AudioGroups = converted.separate.groups
		plan.Streams = make(map[string]PlanStream, len(converted.separate.streams))
		for name, ps := range converted.separate.streams {
			if name == videoStream {
				ps.Admitted = converted.separate.videoAdmitted
			} else if name == converted.separate.selectedStream {
				ps.Admitted = converted.separate.audioAdmitted
			}
			plan.Streams[name] = ps
		}
		return plan
	}
	plan.CombinedReason = converted.combinedReason
	stream := PlanStream{Spec: converted.made, Hash: converted.made.Hash(), OutputVersion: spec.OutputVersion,
		ReadingID: converted.readingID, IndexDigest: converted.digest, StreamStartMs: converted.streamStartMs, Variant: converted.variant,
		Reencoded: converted.reencoded, LengthMs: converted.lengthMs, Estimated: converted.estimated, Admitted: converted.admitted}
	if converted.fallback != nil {
		stream.Fallback = &PlanFallback{Spec: *converted.fallback, Hash: converted.fallback.Hash(), Source: chosen.copy.Reading.Picture}
	}
	plan.Streams = map[string]PlanStream{pictureStream: stream}
	return plan
}

// tracksSent lists every track of the version, each as itself: in the file for
// the player to pick, or unavailable and why. A derived pick follows them.
func tracksSent(device Device, version collection.Version, container string, picks trackPicks, webVTT bool) (audio, subtitles []TrackSent) {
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
		sent.Reason = unavailableBecause(device, version.ID, container, track, played.ID)
		if sent.Reason != "" {
			sent.Delivery = "unavailable"
		}
		if webVTT && track.ID == picks.subtitle.ID {
			sent.Delivery, sent.Reason, sent.FileOrder = "webvtt", "", nil
		}
		if track.Kind == "audio" {
			audio = append(audio, sent)
			continue
		}
		subtitles = append(subtitles, sent)
	}
	if webVTT && picks.subtitle.Derived {
		subtitles = append(subtitles, derivedSent(picks.subtitle))
	}
	return audio, subtitles
}

// derivedSent lists the derived track a Play picked. It is in no version's list
// and is sent only as WebVTT, so the picture subtitle it is read from stays
// listed as itself.
func derivedSent(derived collection.Track) TrackSent {
	return TrackSent{TrackID: derived.ID, Delivery: "webvtt"}
}

// unavailableBecause is why the player can't have the track, "" when it can.
func unavailableBecause(device Device, versionID, container string, track collection.Track, defaultAudioID string) string {
	switch {
	case track.Derived:
		// It is read from a picture subtitle, so no file holds it: it is always sent as WebVTT.
		return "player-cannot-show"
	case track.Beside:
		return "not-yet"
	case device.cannot(versionID, track.ID):
		return "cannot-play"
	case track.Kind == "subtitle" && !device.showsFileSubtitle(container, track.Codec):
		return "player-cannot-show"
	case track.Kind != "audio":
		return ""
	case !device.playsAudio(track):
		return "player-cannot-play"
	case track.ID == defaultAudioID:
		return ""
	case !device.File.ChoosesAudio:
		return "player-plays-default-audio-only"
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

// weigh is whether one version plays on the request's device, and how.
func (service *Service) weigh(ctx context.Context, who Who, request Request, version collection.Version, copies []collection.Copy) (candidate, error) {
	each := assess(request, version, copies)
	if request.RenditionID != nil {
		// The rendition asked for is found as if there were no size limit: it
		// is then refused where it doesn't fit, never shrunk.
		asked := request
		asked.Device.within = spec.Box{}
		if err := service.withRendition(ctx, who, asked, &each); err != nil {
			return candidate{}, err
		}
		server := Device{within: request.ServerPicture}
		if each.rendition != nil && !server.holds(each.rendition.Picture.Width, each.rendition.Picture.Height) {
			// Nothing changes this, whatever else stands in its way now.
			each.refusal = ServerPictureLimitNotMet
		} else if each.refusal == "" {
			if sent := pictureSent(request.Device, each); !request.Device.holds(sent.Width, sent.Height) {
				each.refusal = PictureLimitNotMet
			}
		}
		return each, nil
	}
	if each.refusal == "" && request.MaxBitrate == 0 {
		originalDefault(request, &each)
		if request.AudioTrackID == nil && request.PreferredAudioLanguage != "" {
			recordUnhintedDirectAudio(request.Device, &each)
		}
		softPicks(request, &each)
	}
	if request.MaxBitrate > 0 && (each.refusal == "" || each.refusal == DeviceCannotPlay) {
		if err := service.capped(ctx, who, request, &each); err != nil {
			return candidate{}, err
		}
		if each.refusal == "" && each.conversion == nil {
			originalDefault(request, &each)
			if request.AudioTrackID == nil && request.PreferredAudioLanguage != "" {
				recordUnhintedDirectAudio(request.Device, &each)
			}
			softPicks(request, &each)
		}
		return each, nil
	}
	if each.refusal == DeviceCannotPlay {
		hinted := each
		hinted.refusal = ""
		if request.MaxBitrate == 0 && (request.hasHints()) {
			softPicksConverted(request, &hinted)
		}
		picks := hinted.picks
		converted, err := service.converts(ctx, request.Device, version, each.copy, picks)
		if err != nil {
			return candidate{}, err
		}
		var fallbacks []reencodeOption
		if converted == nil {
			if fallback, shown, transform, ok := directPlayWithoutCopy(request, version, each.copy, each.picks); ok {
				each.refusal, each.cause, each.shown, each.transform, each.picks = "", cause{}, shown, transform, fallback
				played, _ := defaultAudio(version)
				if each.picks.subtitle.ID != "" && unavailableBecause(request.Device, version.ID, each.copy.Container, each.picks.subtitle, played.ID) != "" {
					each.offerWebVTT()
				}
				if each.refusal == "" {
					originalDefault(request, &each)
					recordUnhintedDirectAudio(request.Device, &each)
					softPicks(request, &each)
				}
				return each, nil
			}
			converted, fallbacks, err = service.reencodeAutomatic(ctx, who, request.Device, version, each.copy, picks, 0)
			if err != nil {
				return candidate{}, err
			}
			if converted != nil && converted.reencoded && !converted.prepared {
				fb, plain, plainFallbacks, ok, err := readyPreparedFallback(request, hinted,
					func(p trackPicks) (*conversion, []reencodeOption, error) {
						return service.reencodeAutomatic(ctx, who, request.Device, version, each.copy, p, 0)
					},
					func(*conversion) bool { return true })
				if err != nil {
					return candidate{}, err
				}
				if ok {
					hinted, converted, fallbacks = fb, plain, plainFallbacks
					picks = hinted.picks
				}
			}
		}
		if converted != nil {
			each.refusal, each.conversion, each.fallbacks, each.picks = "", converted, fallbacks, picks
			each.hintAudio, each.hintSubtitle = hinted.hintAudio, hinted.hintSubtitle
			if hinted.hintWebVTT && hinted.webVTT != nil {
				each.webVTT, each.hintWebVTT = hinted.webVTT, true
			}
			applyReencodeAudio(request, &each)
			if each.refusal == TrackUnavailable && request.AudioTrackID == nil && picks.audio.ID != "" {
				// A soft audio hint must never refuse Play: retry with the default track.
				each.refusal, each.cause, each.unavailableAudio = "", cause{}, ""
				each.picks.audio, each.picks.audioIndex, each.hintAudio, each.unhintedAudio = collection.Track{}, 0, false, nil
				each.picks.skipOriginal = defaultSkipOriginal(request.Device, version)
				if request.SubtitleTrackID == nil && hinted.hintWebVTT {
					each.clearHintSubtitle()
				}
				fallbackConv, err := service.converts(ctx, request.Device, version, each.copy, each.picks)
				if err != nil {
					return candidate{}, err
				}
				var fallbackOpts []reencodeOption
				if fallbackConv == nil {
					fallbackConv, fallbackOpts, err = service.reencodeAutomatic(ctx, who, request.Device, version, each.copy, each.picks, 0)
					if err != nil {
						return candidate{}, err
					}
				}
				if fallbackConv != nil {
					each.conversion, each.fallbacks = fallbackConv, fallbackOpts
					applyReencodeAudio(request, &each)
				} else {
					each.refusal, each.conversion, each.fallbacks = DeviceCannotPlay, nil, nil
				}
			} else if each.hintAudio && request.AudioTrackID == nil && request.MaxBitrate == 0 {
				// Record what the unhinted conversion actually delivers so
				// degradesAudio reflects engine audio conversions (e.g. TrueHD/DTS).
				unhintedPicks := trackPicks{subtitle: each.picks.subtitle, subtitleStream: each.picks.subtitleStream, skipOriginal: defaultSkipOriginal(request.Device, version)}
				unhintedConv, err := service.converts(ctx, request.Device, version, each.copy, unhintedPicks)
				if err != nil {
					return candidate{}, err
				}
				if unhintedConv == nil {
					unhintedConv, _, err = service.reencodeAutomatic(ctx, who, request.Device, version, each.copy, unhintedPicks, 0)
					if err != nil {
						return candidate{}, err
					}
				}
				if unhintedConv != nil {
					q := audioDelivered(candidate{version: version, copy: each.copy, conversion: unhintedConv})
					each.unhintedAudio = &q
				}
			}
			if each.webVTT == nil {
				each.offerWebVTT()
				if each.refusal == TrackUnavailable && hinted.hintWebVTT {
					each.refusal, each.cause, each.unavailableSubtitle = "", cause{}, ""
					each.clearHintSubtitle()
				}
			}
		}
	}
	return each, nil
}

package playback

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

const (
	fallbackReasonIndexWrong = "keyframe-index-wrong"
	fallbackWhyCode          = "fallback-re-encoded"
)

// How is Play's exact delivered-state schema, shared by Play answers, stored
// playback delivery state, getPlaybackDelivery, and operator explain output.
type How struct {
	As      string     `json:"as"`
	Picture HowPicture `json:"picture"`
	Sound   HowSound   `json:"sound"`
	Why     []string   `json:"why"`
}

// HowPicture describes the delivered picture in Play's how.picture schema.
type HowPicture struct {
	Sent              string `json:"sent"`
	Codec             string `json:"codec"`
	Width             int    `json:"width"`
	Height            int    `json:"height"`
	HDR               string `json:"hdr"`
	Shown             string `json:"shown"`
	RangePreservation string `json:"rangePreservation"`
	SourceProfile     string `json:"sourceProfile,omitempty"`
	EnhancementLayer  string `json:"enhancementLayer,omitempty"`
	DeliveredProfile  string `json:"deliveredProfile,omitempty"`
	Transform         string `json:"transform,omitempty"`
	FilmCodec         string `json:"filmCodec,omitempty"`
	FilmWidth         int    `json:"filmWidth,omitempty"`
	FilmHeight        int    `json:"filmHeight,omitempty"`
}

// HowSound describes the delivered sound in Play's how.sound schema.
type HowSound struct {
	Sent         string `json:"sent"`
	Codec        string `json:"codec,omitempty"`
	Channels     int    `json:"channels,omitempty"`
	FilmCodec    string `json:"filmCodec,omitempty"`
	FilmChannels int    `json:"filmChannels,omitempty"`
}

// PlaybackDelivery is the playback's current delivered state and its monotonic
// delivery revision (0 while delivery still matches Play's original plan).
type PlaybackDelivery struct {
	Revision                int     `json:"revision"`
	VersionID               string  `json:"versionId"`
	SelectedAudioTrackID    *string `json:"selectedAudioTrackId"`
	SelectedSubtitleTrackID *string `json:"selectedSubtitleTrackId"`
	How                     How     `json:"how"`
	// SubtitleWishes is given when Play sent a subtitle wish and picked no track.
	SubtitleWishes *SubtitleWishes `json:"subtitleWishes,omitempty"`
}

// ReportNotice carries optional additive notices returned on a live playback's
// reportPlayback response (204 No Content).
type ReportNotice struct {
	EndsSoon         Refusal
	DeliveryRevision int
}

// HowOf converts a Started Play result into Play's exact How schema.
func HowOf(started Started) How {
	as := "as-it-is"
	if started.Delivery == "hls" {
		as = "converted"
	}
	pictureSent := "as-it-is"
	if started.Picture.FilmCodec != "" {
		pictureSent = "re-encoded"
	}
	why := make([]string, len(started.Why))
	copy(why, started.Why)
	sound := started.Sound
	return How{
		As: as,
		Picture: HowPicture{
			Sent:              pictureSent,
			Codec:             started.Picture.Codec,
			Width:             started.Picture.Width,
			Height:            started.Picture.Height,
			HDR:               started.Picture.HDR,
			Shown:             started.Picture.Shown,
			RangePreservation: started.Picture.RangePreservation,
			SourceProfile:     started.Picture.SourceProfile,
			EnhancementLayer:  started.Picture.EnhancementLayer,
			DeliveredProfile:  started.Picture.DeliveredProfile,
			Transform:         started.Picture.Transform,
			FilmCodec:         started.Picture.FilmCodec,
			FilmWidth:         started.Picture.FilmWidth,
			FilmHeight:        started.Picture.FilmHeight,
		},
		Sound: HowSound{
			Sent:         sound.Sent,
			Codec:        sound.Codec,
			Channels:     sound.Channels,
			FilmCodec:    sound.FilmCodec,
			FilmChannels: sound.FilmChannels,
		},
		Why: why,
	}
}

type fallbackInfo struct {
	how  How
	lost []string
}

// fallbackDetails computes the truthful post-fallback How and the exact list of
// lost picture/HDR properties from the stream's fallback spec, its source
// picture facts (when recorded), and the original planned How (when recorded).
func fallbackDetails(stream PlanStream, planned *How) fallbackInfo {
	if stream.Fallback == nil {
		var base How
		if planned != nil {
			base = *planned
		}
		if base.Why == nil {
			base.Why = []string{}
		}
		return fallbackInfo{how: base}
	}
	fb := stream.Fallback.Spec
	var base How
	if planned != nil {
		base = *planned
	}
	var source media.Picture
	hasSource := false
	if stream.Fallback.Source != nil {
		source, hasSource = *stream.Fallback.Source, true
	}

	deliveredRange := deliveredRangeOf(fb, source)
	kept := unknownPreservation
	if hasSource {
		kept = rangePreservation(source, deliveredRange, true)
	}

	lost := lostProperties(source, fb, hasSource)
	droppedRes := hasSource && resolutionDropped(source, fb)

	hdr := deliveredRange
	if hasSource {
		hdr = source.HDR()
	} else if base.Picture.HDR != "" {
		hdr = base.Picture.HDR
	}

	var dv dvPictureFields
	if hasSource {
		dv = dvFieldsOf(source, deliveredRange, "")
	}
	picture := HowPicture{
		Sent:              "re-encoded",
		Codec:             cmp.Or(fb.Recode, base.Picture.Codec),
		Width:             cmp.Or(fb.Width, base.Picture.Width),
		Height:            cmp.Or(fb.Height, base.Picture.Height),
		HDR:               hdr,
		Shown:             deliveredRange,
		RangePreservation: kept,
		SourceProfile:     dv.sourceProfile,
		EnhancementLayer:  dv.enhancementLayer,
		DeliveredProfile:  dv.deliveredProfile,
		Transform:         dv.transform,
		FilmCodec:         cmp.Or(source.Codec, base.Picture.FilmCodec, base.Picture.Codec),
		FilmWidth:         cmp.Or(source.Width, base.Picture.FilmWidth, base.Picture.Width),
		FilmHeight:        cmp.Or(source.Height, base.Picture.FilmHeight, base.Picture.Height),
	}

	sound := base.Sound
	switch {
	case fb.AudioCopy != "":
		sound.Sent = "as-it-is"
		sound.Codec = fb.AudioCopy
	case fb.AudioEncode != "":
		if sound.Sent == "as-it-is" && sound.FilmCodec == "" {
			sound.FilmCodec = sound.Codec
			sound.FilmChannels = sound.Channels
		}
		sound.Sent = "converted"
		sound.Codec = fb.AudioEncode
		if fb.AudioEncodeChannels > 0 {
			sound.Channels = fb.AudioEncodeChannels
		}
	}

	addWhy := []string{fallbackWhyCode}
	if droppedRes {
		addWhy = append(addWhy, "fewer-lines")
	}
	if fb.ToneMap != "" {
		addWhy = append(addWhy, "standard-range")
	}
	why := insertBeforeSoundReasons(base.Why, addWhy)

	return fallbackInfo{
		how: How{
			As:      "converted",
			Picture: picture,
			Sound:   sound,
			Why:     why,
		},
		lost: lost,
	}
}

func deliveredRangeOf(fb spec.Spec, source media.Picture) string {
	switch {
	case fb.ToneMap != "":
		return "sdr"
	case fb.HDR == spec.PQ:
		return "hdr10"
	case fb.HDR == spec.HLG:
		return "hlg"
	case fb.HDR == "":
		return "sdr"
	default:
		return source.HDR()
	}
}

func resolutionDropped(source media.Picture, fb spec.Spec) bool {
	return (source.Width > 0 && fb.Width > 0 && fb.Width < source.Width) ||
		(source.Height > 0 && fb.Height > 0 && fb.Height < source.Height)
}

func lostProperties(source media.Picture, fb spec.Spec, hasSource bool) []string {
	if !hasSource {
		return nil
	}
	var lost []string
	if source.HDR10Plus {
		lost = append(lost, "hdr10-plus")
	}
	if source.DolbyVision != nil {
		if source.DolbyVision.Profile == 7 {
			lost = append(lost, "dolby-vision-el")
		}
		lost = append(lost, "dolby-vision-rpu")
	}
	if fb.ToneMap != "" {
		lost = append(lost, "hdr")
	}
	if resolutionDropped(source, fb) {
		lost = append(lost, "resolution")
	}
	return lost
}

func (service *Service) logFallback(stream PlanStream, playbackID string, info fallbackInfo) {
	attrs := []any{
		"version", stream.ReadingID,
		"codec", stream.Fallback.Spec.Recode,
		"playback", playbackID,
		"reason", fallbackReasonIndexWrong,
	}
	if len(info.lost) > 0 {
		attrs = append(attrs, "lost", info.lost)
	}
	if info.how.Picture.Codec != "" {
		attrs = append(attrs,
			"width", info.how.Picture.Width,
			"height", info.how.Picture.Height,
			"hdr", info.how.Picture.HDR,
			"shown", info.how.Picture.Shown,
			"range_preservation", info.how.Picture.RangePreservation,
		)
	}
	service.log().Warn("a stream sent with its picture as it is goes on as an encode of the same codec: its film's keyframe index proved wrong", attrs...)
}

func isSoundReason(code string) bool {
	switch code {
	case soundDidNotStart, "sound-not-played", streamCannotCarrySound, "fewer-channels":
		return true
	}
	return false
}

// insertBeforeSoundReasons inserts picture-fallback reasons right before the
// first sound reason so why preserves the published contract order.
func insertBeforeSoundReasons(baseWhy, add []string) []string {
	out := make([]string, 0, len(baseWhy)+len(add))
	inserted := false
	insert := func() {
		if inserted {
			return
		}
		inserted = true
		for _, code := range add {
			if !slices.Contains(baseWhy, code) && !slices.Contains(out, code) {
				out = append(out, code)
			}
		}
	}
	for _, code := range baseWhy {
		if isSoundReason(code) {
			insert()
		}
		if !slices.Contains(out, code) {
			out = append(out, code)
		}
	}
	insert()
	return out
}

// recordFallback persists the post-fallback delivered state once per playback
// by keying idempotency on fallback-re-encoded inside delivered_how rather than
// delivery_revision == 0, merging into any previously recorded delivered_how
// (such as an earlier audio change). For plans created by an older release
// lacking PlannedHow or Fallback.Source, it seeds from the stored plan and
// reads the source picture from readings.tracks. A database error is logged and
// never interrupts playback; the next segment request retries until persisted.
func (service *Service) recordFallback(ctx context.Context, link Link, stream PlanStream) {
	if service.Pool == nil || link.PlaybackID == "" || stream.Fallback == nil || link.FallbackRecorded {
		return
	}
	dbCtx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	err := pgx.BeginFunc(dbCtx, service.Pool, func(tx pgx.Tx) error {
		var planRaw, existingRaw []byte
		var existingLost []string
		var alreadyRecorded bool
		err := tx.QueryRow(dbCtx, `SELECT plan, delivered_how, fallback_lost,
				COALESCE(delivered_how->'why' ? $2, false)
			FROM playbacks WHERE id = $1::uuid FOR UPDATE`,
			link.PlaybackID, fallbackWhyCode).Scan(&planRaw, &existingRaw, &existingLost, &alreadyRecorded)
		if errors.Is(err, pgx.ErrNoRows) || alreadyRecorded {
			return nil
		}
		if err != nil {
			return err
		}
		if stream.Fallback.Source == nil && idShape.MatchString(stream.ReadingID) {
			var readingRaw []byte
			if err := tx.QueryRow(dbCtx, `SELECT tracks FROM readings WHERE id = $1::uuid`, stream.ReadingID).Scan(&readingRaw); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if len(readingRaw) > 0 {
				var reading media.Reading
				if err := json.Unmarshal(readingRaw, &reading); err != nil {
					return err
				}
				if reading.Picture != nil {
					fb := *stream.Fallback
					fb.Source = reading.Picture
					stream.Fallback = &fb
				}
			}
		}
		base := link.Plan.PlannedHow
		if len(existingRaw) > 0 {
			var existing How
			if err := json.Unmarshal(existingRaw, &existing); err != nil {
				return err
			}
			base = &existing
		} else if base == nil {
			if planned, ok := plannedHowFromRecorded(planRaw); ok {
				base = &planned
			}
		}
		info := fallbackDetails(stream, base)
		lost := slices.Clone(existingLost)
		for _, item := range info.lost {
			if !slices.Contains(lost, item) {
				lost = append(lost, item)
			}
		}
		raw, err := json.Marshal(info.how)
		if err != nil {
			return err
		}
		_, err = tx.Exec(dbCtx, `UPDATE playbacks
			SET delivery_revision = delivery_revision + 1,
				delivered_how = $2::jsonb,
				fallback_reason = $3,
				fallback_lost = $4
			WHERE id = $1::uuid`,
			link.PlaybackID, raw, fallbackReasonIndexWrong, lost)
		return err
	})
	if err != nil {
		service.log().Warn("recording fallback delivery state failed; the next segment retries it", "playback", link.PlaybackID, "error", err)
	}
}

// Delivery returns the playback's current delivered state in Play's exact How
// schema, scoped identically to Report: only the playback's own device sees a
// live playback, and any unknown, foreign, or ended playback returns Ended (or
// the specific end refusal).
func (service *Service) Delivery(ctx context.Context, deviceID, playbackID string) (PlaybackDelivery, error) {
	if !idShape.MatchString(playbackID) {
		return PlaybackDelivery{}, Ended
	}
	playbackID = strings.ToLower(playbackID)
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var live bool
	var because, versionID string
	var planRaw, deliveredRaw []byte
	var deliveredAudioTrack *string
	var revision int
	err := service.Pool.QueryRow(ctx, `SELECT `+liveSQL(3)+`, COALESCE(ended_because, ''), version_id::text, plan, delivered_how, delivery_revision, delivered_audio_track_id
		FROM playbacks WHERE id = $1::uuid AND device_id = $2::uuid`,
		playbackID, deviceID, service.silenceMs()).Scan(&live, &because, &versionID, &planRaw, &deliveredRaw, &revision, &deliveredAudioTrack)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlaybackDelivery{}, Ended
	}
	if err != nil {
		return PlaybackDelivery{}, err
	}
	if !live {
		return PlaybackDelivery{}, endedBecause(because)
	}
	var current How
	if len(deliveredRaw) > 0 {
		if err := json.Unmarshal(deliveredRaw, &current); err != nil {
			return PlaybackDelivery{}, err
		}
	} else {
		var ok bool
		current, ok = plannedHowFromRecorded(planRaw)
		if !ok {
			return PlaybackDelivery{}, WaitAgain
		}
	}
	if current.Why == nil {
		current.Why = []string{}
	}
	if current.Picture.RangePreservation == "" {
		current.Picture.RangePreservation = unknownPreservation
	}
	var selectedAudio *string
	if deliveredAudioTrack != nil && *deliveredAudioTrack != "" {
		id := *deliveredAudioTrack
		selectedAudio = &id
	} else if trackID, ok := selectedAudioTrackFromPlan(planRaw); ok {
		selectedAudio = &trackID
	} else if trackID, ok := service.soleAudioTrackFromReading(ctx, versionID); ok {
		selectedAudio = &trackID
	}
	var selectedSubtitle *string
	if trackID, ok := selectedSubtitleTrackFromPlan(planRaw); ok {
		selectedSubtitle = &trackID
	}
	var plan Plan
	if err := json.Unmarshal(planRaw, &plan); err != nil {
		return PlaybackDelivery{}, err
	}
	return PlaybackDelivery{
		Revision:                revision,
		VersionID:               versionID,
		SelectedAudioTrackID:    selectedAudio,
		SelectedSubtitleTrackID: selectedSubtitle,
		How:                     current,
		SubtitleWishes:          plan.SubtitleWishes,
	}, nil
}

// soleAudioTrackFromReading resolves a pre-upgrade playback row's active audio
// track when its version contains exactly one in-file audio track.
func (service *Service) soleAudioTrackFromReading(ctx context.Context, versionID string) (string, bool) {
	if !idShape.MatchString(versionID) {
		return "", false
	}
	var trackList string
	var readingRaw []byte
	if err := service.Pool.QueryRow(ctx, `SELECT COALESCE(track_list_id::text, ''), tracks FROM readings WHERE id = $1::uuid`, versionID).Scan(&trackList, &readingRaw); err != nil || trackList == "" || len(readingRaw) == 0 {
		return "", false
	}
	var reading media.Reading
	if json.Unmarshal(readingRaw, &reading) != nil {
		return "", false
	}
	sole := -1
	for i, track := range reading.Tracks {
		if track.Kind != "audio" || track.Beside {
			continue
		}
		if sole >= 0 {
			return "", false
		}
		sole = i
	}
	if sole < 0 {
		return "", false
	}
	return trackList + "." + strconv.Itoa(sole), true
}

// applyReportedAudio resolves a client-reported hlsRenditionId against a
// separate-audio plan's playable AudioGroups and returns the updated
// delivered_how JSON when the active audio rendition changed. Unknown values
// return changed=false without error.
func applyReportedAudio(planRaw, deliveredRaw []byte, prevTrack, prevRend, reqRend string) (trackID, rendID string, nextHow []byte, changed bool) {
	var plan Plan
	if json.Unmarshal(planRaw, &plan) != nil || !plan.isSeparateAudio() {
		return "", "", nil, false
	}
	member, found := findPlanAudioMember(plan, "", reqRend)
	if !found {
		return "", "", nil, false
	}
	// Resolve baseline when no report has persisted an explicit selection yet.
	curTrack, curRend := prevTrack, prevRend
	if curTrack == "" && curRend == "" {
		if def, ok := defaultPlanAudioMember(plan); ok {
			curTrack, curRend = def.TrackID, def.HLSRenditionID
		}
	}
	if member.TrackID == curTrack && member.HLSRenditionID == curRend {
		return member.TrackID, member.HLSRenditionID, nil, false
	}
	var how How
	if len(deliveredRaw) > 0 {
		if json.Unmarshal(deliveredRaw, &how) != nil {
			return "", "", nil, false
		}
	} else {
		var ok bool
		how, ok = plannedHowFromRecorded(planRaw)
		if !ok {
			return "", "", nil, false
		}
	}
	if ps, ok := plan.Streams[member.Stream]; ok {
		if ps.Spec.AudioCopy != "" {
			how.Sound.Sent = "as-it-is"
		} else {
			how.Sound.Sent = "converted"
		}
	}
	how.Sound.Codec = member.Codec
	how.Sound.Channels = member.Channels
	if how.Why == nil {
		how.Why = []string{}
	}
	raw, err := json.Marshal(how)
	if err != nil {
		return "", "", nil, false
	}
	return member.TrackID, member.HLSRenditionID, raw, true
}

func defaultPlanAudioMember(plan Plan) (PlanAudioMember, bool) {
	for _, g := range plan.AudioGroups {
		for _, m := range g.Members {
			if m.Default {
				return m, true
			}
		}
	}
	return PlanAudioMember{}, false
}

func selectedAudioTrackFromPlan(planRaw []byte) (string, bool) {
	var plan Plan
	if json.Unmarshal(planRaw, &plan) != nil {
		return "", false
	}
	if plan.SelectedAudioTrackID != "" {
		return plan.SelectedAudioTrackID, true
	}
	if !plan.isSeparateAudio() {
		return "", false
	}
	m, ok := defaultPlanAudioMember(plan)
	return m.TrackID, ok
}

func selectedSubtitleTrackFromPlan(planRaw []byte) (string, bool) {
	var plan Plan
	if json.Unmarshal(planRaw, &plan) != nil || plan.SelectedSubtitleTrackID == "" {
		return "", false
	}
	return plan.SelectedSubtitleTrackID, true
}

func findPlanAudioMember(plan Plan, trackID, rendID string) (PlanAudioMember, bool) {
	if rendID != "" {
		for _, g := range plan.AudioGroups {
			for _, m := range g.Members {
				if m.HLSRenditionID == rendID && (trackID == "" || m.TrackID == trackID) {
					return m, true
				}
			}
		}
	}
	if trackID != "" {
		for _, g := range plan.AudioGroups {
			for _, m := range g.Members {
				if m.TrackID == trackID {
					return m, true
				}
			}
		}
	}
	return PlanAudioMember{}, false
}

// plannedHowFromRecorded reads the initial How stored on a playback's plan, or
// reconstructs a conservative view (with rangePreservation unknown) from
// explain.delivery for rows created by an older release during a rolling upgrade.
func plannedHowFromRecorded(planRaw []byte) (How, bool) {
	var rec recordedPlan
	if err := json.Unmarshal(planRaw, &rec); err != nil {
		return How{}, false
	}
	if rec.PlannedHow != nil {
		return *rec.PlannedHow, true
	}
	if rec.Explain.Delivery == nil {
		return How{}, false
	}
	d := rec.Explain.Delivery
	as := "as-it-is"
	if rec.Delivery == "hls" {
		as = "converted"
	}
	why := slices.Clone(d.Why)
	if why == nil {
		why = []string{}
	}
	sent := d.Picture.Sent
	if sent == "dolby-vision-removed" {
		sent = "as-it-is"
	}
	return How{
		As: as,
		Picture: HowPicture{
			Sent:              sent,
			Codec:             d.Picture.Codec,
			Width:             d.Picture.Width,
			Height:            d.Picture.Height,
			HDR:               d.Picture.Shown,
			Shown:             d.Picture.Shown,
			RangePreservation: unknownPreservation,
		},
		Sound: HowSound{
			Sent:     d.Sound.Sent,
			Codec:    d.Sound.Codec,
			Channels: d.Sound.Channels,
		},
		Why: why,
	}, true
}

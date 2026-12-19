package playback

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// reencodes decides whether a version plays with its picture re-encoded to one
// this device shows, and how. It is the third step, tried when neither the file
// as it is nor its picture as it is plays. It is offered only to a device that
// takes HLS, on a film whose range can be mapped to standard range, whose
// re-encode has not failed for the film's own reason at this revision, and
// which this device has not already failed on.
//
// boxWidth×boxHeight is the box the picture fits in: 0×0 for the device's own
// largest box, a chosen rendition's box when one was picked, or the cap's box.
// maxBitrate is the viewer's cap, 0 when none is set: its sound is converted to
// a known rate, and a prepared rendition is selected only where the cap holds
// it. chosen says the viewer asked for an explicit re-encoded rendition.
func (service *Service) reencodes(ctx context.Context, who Who, device Device, version collection.Version, found collection.Copy, picks trackPicks, boxWidth, boxHeight int, maxBitrate int64, chosen bool) (*conversion, error) {
	capped := maxBitrate > 0
	picture := found.Reading.Picture
	if picture == nil || !slices.Contains(device.Delivery, "hls") {
		return nil, nil
	}
	if compatibility(picture) == 0 {
		// Dolby Vision without a picture of its own beneath it, which the
		// carried-over filters can't map: never re-encoded in the wrong colours.
		return nil, nil
	}
	if device.failedOnReencode(version.ID) {
		// The app said the re-encoded picture failed it.
		return nil, nil
	}
	if device.cannot(version.ID, "") {
		// The app named the version without saying which picture. A re-encode
		// that didn't play on would be sent again and fail again.
		progressed, err := service.reencodeHistory(ctx, who.DeviceID, version.ID)
		if err != nil || !progressed {
			return nil, err
		}
	}
	if why, err := transcode.CopyFailed(ctx, service.Pool, found.ID, found.Token); err != nil || why != "" {
		if why != "" {
			slog.Warn("a film is not re-encoded: converting it failed for the film's own reason; it is tried again when its file changes, or in a while",
				"version", version.ID, "why", why)
		}
		return nil, err
	}
	if why, err := transcode.ConversionFailed(ctx, service.Pool, found.ID, found.Token); err != nil || why != "" {
		if why != "" {
			slog.Warn("a film is not re-encoded: it kept stalling at one place; it is tried again when its file changes",
				"version", version.ID, "why", why)
		}
		return nil, err
	}
	width, height, level := device.reencodeFrame(*picture, boxWidth, boxHeight)
	if level == 0 {
		// No H.264 entry of this device takes the output, so the third step is
		// not offered; the as-it-is fact says why the picture can't be sent.
		return nil, nil
	}
	start, lengthTicks, measured, overLimit, err := collection.PictureLength(ctx, service.Pool, version.ID, picture, version.LengthMs)
	if err != nil {
		return nil, err
	}
	estimated := !measured
	if lengthTicks <= 0 {
		return nil, nil
	}
	source := spec.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		RunTimeTicks: lengthOf(version) * ticksPerMs, Streams: found.Reading.Streams()}
	// soundToSend and soundWhy take a nonzero width to mean the viewer's cap is
	// set; a chosen box alone is not a cap.
	capWidth := 0
	if capped {
		capWidth = boxWidth
	}
	choice := device.soundToSend(version, found, picks, source.DefaultAudio(), capWidth)
	sound, hasSound := choice.track, choice.track.ID != ""
	params := spec.Params{SourceID: compact(found.ID), AudioIndex: choice.index, Copy: false,
		VideoBitrate: spec.Unlimited - convertedAudioBitrate, AudioBitrate: convertedAudioBitrate}
	// A copied track's rate may be unknown or unbounded, so a cap converts it.
	if choice.copied && !capped {
		params.AudioCodecs, params.MaxAudioChannels = []string{sound.Codec}, sound.Channels
	}
	made, err := spec.NewSpec(compact(version.ID), params, source)
	if err != nil {
		return nil, err
	}
	made = made.Framed(width, height, level, picture.Codec)
	made.LengthMs = lengthTicks / ticksPerMs
	made.Estimated = estimated
	option, err := service.prepared(ctx, device, version, found, picks, &made, lengthTicks, measured, maxBitrate)
	if err != nil {
		return nil, err
	}
	if !option.whole && !option.offered && capped && !chosen {
		// The cap gives one of a few boxes, but a rendition holds a cap by its own
		// rate, which prepared checks. The rendition of a film wider than it is tall
		// is smaller than the box it fills the width of, so a ready one is looked
		// for again at the size this device is sent without a cap, where that is not
		// the box's. Only a ready one is taken: it needs no worker, where making it,
		// or the live picture that stands in for it, would cost more than the cap's
		// box does.
		if ownWidth, ownHeight, ownLevel := device.reencodeFrame(*picture, 0, 0); ownLevel != 0 && (ownWidth != width || ownHeight != height) {
			own := made
			own.VideoBitrate = spec.Unlimited - convertedAudioBitrate
			own = own.Framed(ownWidth, ownHeight, ownLevel, picture.Codec)
			again, err := service.prepared(ctx, device, version, found, picks, &own, lengthTicks, measured, maxBitrate)
			if err != nil {
				return nil, err
			}
			if again.whole {
				option, made, width, height, level = again, own, ownWidth, ownHeight, ownLevel
			}
		}
	}
	prepared := option.whole
	if prepared {
		// The whole prepared rendition carries the selected track (the explicit pick, else the default), as stereo
		// AAC: copied if already that and converted otherwise. Report that track and its actual sound rather than a
		// compatibility track soundToSend may have picked. An on-demand candidate derives its own sound below,
		// leaving the live fallback's sound untouched.
		sound, hasSound = picks.sound(version)
	}
	converted := &conversion{made: made, variant: spec.StreamInf(made, source), readingID: version.ID,
		streamStartMs: start / ticksPerMs, reencoded: true, lengthMs: made.LengthMs, estimated: estimated,
		layout: spec.EncodedLayout(lengthTicks), firstKeyframe: start, why: []string{}, soundID: sound.ID, prepared: prepared,
		picture: PictureSent{Codec: "h264", Width: width, Height: height, HDR: picture.HDR(), Shown: "sdr",
			FilmCodec: picture.Codec, FilmWidth: picture.Width, FilmHeight: picture.Height}}
	switch {
	case overLimit:
		converted.cause = "index-over-limit"
	case !measured:
		converted.cause = "no-keyframe-index"
	}
	if capped {
		converted.why = append(converted.why, "data-cap")
	}
	if chosen {
		converted.why = append(converted.why, "rendition-chosen")
	}
	switch {
	case !slices.Contains(device.Delivery, "file") || !device.playsContainer(found.Container):
		converted.why = append(converted.why, "container-not-played")
	case device.misreads(found):
		converted.why = append(converted.why, "player-misreads-file")
	}
	if fact := device.pictureFact(version, found, measured); fact != "" {
		converted.why = append(converted.why, fact)
	}
	if height < picture.Height {
		converted.why = append(converted.why, "fewer-lines")
	}
	if made.ToneMap != "" {
		converted.why = append(converted.why, "standard-range")
	}
	capBoxHeight := 0
	if capped {
		capBoxHeight = boxHeight
	}
	slog.Info("a film plays re-encoded", "version", version.ID, "width", width, "height", height,
		"level", level, "box_height", boxHeight, "cap_box_height", capBoxHeight,
		"estimated_length", estimated, "length_cause", converted.cause, "why", converted.why,
		"prepared", prepared, "on_demand", option.offered)
	pictureWhy := slices.Clone(converted.why)
	if !hasSound {
		converted.sound = SoundSent{Sent: "as-it-is"}
	} else {
		converted.sound = soundSentOf(sound, made.AudioCopy, "aac", convertedAudioChannels)
		converted.why = soundWhy(converted.why, choice.silent, sound, made.AudioCopy, converted.sound, capWidth, prepared, device, version)
	}
	if option.offered {
		// Play makes the prepared spec itself while the viewer watches. Its plan and answer report that spec and the
		// selected track's stereo AAC; the live conversion stays as the fallback a slow worker forces us to use.
		candidate := *converted
		candidate.made = option.onDemand
		candidate.variant = spec.StreamInf(option.onDemand, source)
		candidate.prepared = false
		candidate.why = slices.Clone(pictureWhy)
		candidate.sound, candidate.soundID = SoundSent{Sent: "as-it-is"}, ""
		if selectedSound, has := picks.sound(version); has {
			candidate.sound = soundSentOf(selectedSound, option.onDemand.AudioCopy, "aac", convertedAudioChannels)
			candidate.soundID = selectedSound.ID
			candidate.why = soundWhy(candidate.why, choice.silent, selectedSound, option.onDemand.AudioCopy, candidate.sound, capWidth, true, device, version)
		}
		converted.onDemand = &candidate
	}
	if len(converted.why) == 0 {
		converted.why = []string{"picture-not-kept"}
	}
	if converted.onDemand != nil && len(converted.onDemand.why) == 0 {
		converted.onDemand.why = []string{"picture-not-kept"}
	}
	return converted, nil
}

// soundWhy is the sound part of a conversion's why: first, that the app reported the sound as one that did not
// start, the cause of the rest; then a converted default whose own sound the player cannot have, and fewer channels
// than the film carried. silent is the live conversion's: the app reported the track it sends or the one it passed
// over. A prepared rendition is not said to have "unplayed" sound merely for being converted: its stereo AAC is what the
// selected device asked for.
func soundWhy(why []string, silent bool, sound collection.Track, audioCopy string, sent SoundSent, capWidth int, prepared bool, device Device, version collection.Version) []string {
	if prepared {
		// A prepared rendition carries the selected track whatever a live conversion would have sent in its place,
		// so a report on another track says nothing of it: only a report on its own track is why its sound changed.
		silent = device.silent(version.ID, sound.ID)
	}
	if silent {
		why = append(why, soundDidNotStart)
	}
	if audioCopy == "" {
		if (capWidth == 0 && !prepared) || device.cannot(version.ID, sound.ID) || !device.playsOverHLS(sound) {
			why = append(why, "sound-not-played")
		}
	}
	if sent.Channels < sound.Channels {
		why = append(why, "fewer-channels")
	}
	return why
}

// preparedOption is how a version's prepared rendition plays: a whole current one selected, an eligible but unready
// one Play makes on demand while the viewer watches, or neither.
type preparedOption struct {
	whole    bool
	onDemand spec.Spec
	offered  bool
}

// prepared puts the version's prepared rendition in place of the re-encode made, when the picture, source and
// subtitle match, the data cap, if one is set, holds the rendition's rate, and the device plays stereo AAC over HLS. The rendition is of the selected
// in-file audio track: the explicit pick when there is one, else the default. A device that would otherwise copy
// AC-3 or E-AC-3 (such as Safari or Android TV) still selects the prepared stereo-AAC rendition rather than
// falling back to a live re-encode, and how.sound reports that track's stereo AAC truthfully. Only a rendition made
// whole from the copy's current version and that track is selected; an explicit pick never selects another track's
// rendition. Selecting it keeps it 30 days more. A version that is eligible but not whole is offered as an
// on-demand job whenever its location opted in; Play then makes the rendition itself and promotes it once complete,
// leaving budget admission to the sweep and the background preparer.
func (service *Service) prepared(ctx context.Context, device Device, version collection.Version, found collection.Copy, picks trackPicks, made *spec.Spec, lengthTicks int64, measured bool, maxBitrate int64) (preparedOption, error) {
	var option preparedOption
	var rendition spec.Spec
	var ok bool
	if picks.audio.ID != "" {
		rendition, ok = transcode.PreparedSpecForAudio(version.ID, found, lengthTicks, measured, picks.audioIndex)
		if ok && rendition.AudioIndex != picks.audioIndex {
			ok = false
		}
	} else {
		rendition, ok = transcode.PreparedSpec(version.ID, found, lengthTicks, measured)
	}
	if !ok {
		return option, nil
	}
	if rendition.AudioIndex >= 0 {
		if !device.playsOverHLS(collection.Track{Codec: "aac", Channels: convertedAudioChannels}) {
			return option, nil
		}
		if selectedTrack, ok := picks.sound(version); ok && rendition.AudioCopy != "" && device.cannot(version.ID, selectedTrack.ID) {
			return option, nil
		}
	}
	// A rendition is made under its own pixels' ceiling and its sound's rate, which is all it takes of a cap.
	if maxBitrate > 0 && !spec.CapHolds(maxBitrate, rendition.VideoBitrate+rendition.SoundBitrate()) {
		return option, nil
	}
	asked := *made
	asked.Prepared = true
	asked.AudioIndex = rendition.AudioIndex
	asked.AudioCopy = rendition.AudioCopy
	asked.AudioBitrate = rendition.AudioBitrate
	asked.AudioEncode = rendition.AudioEncode
	asked.AudioEncodeChannels = rendition.AudioEncodeChannels
	if asked.Hash() != rendition.Hash() {
		return option, nil
	}
	selected, err := transcode.SelectPrepared(ctx, service.Pool, rendition.Hash())
	if err != nil {
		return option, err
	}
	if selected {
		*made = rendition
		option.whole = true
		return option, nil
	}
	if !slices.Contains(service.Prepare, found.Location) {
		return option, nil
	}
	option.onDemand, option.offered = rendition, true
	return option, nil
}

// reencodeHistory says whether this device may be sent a re-encode of the
// version: false when its most recent playback of the version was a re-encode
// that never reported a position more than 10 s past where it started, as a
// device whose decoder failed at once does. The rule holds for the seven days
// a playback's record is kept.
func (service *Service) reencodeHistory(ctx context.Context, deviceID, versionID string) (bool, error) {
	var reencoded, progressed bool
	err := service.Pool.QueryRow(ctx, `SELECT COALESCE(plan->>'reencoded', 'false') = 'true',
			COALESCE(reported_position_ms, position_ms, file_start_ms) > COALESCE((plan->>'startMs')::bigint, 0) + 10000
		FROM playbacks WHERE device_id = $1::uuid AND version_id = $2::uuid
			AND started_at > now() - interval '7 days'
		ORDER BY started_at DESC, id DESC LIMIT 1`, deviceID, versionID).Scan(&reencoded, &progressed)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !reencoded || progressed, nil
}

// reencodeFrame is the picture a re-encode makes for this device and its H.264
// level: the largest output any of its H.264 entries takes High in standard
// range at, with the device's own box and frame rate, inside capWidth×capHeight
// when they are not 0. level 0 means no entry takes one.
func (device Device) reencodeFrame(picture media.Picture, capWidth, capHeight int) (width, height, level int) {
	frameRate := spec.FrameRateOf(picture.Stream())
	for _, video := range device.videoOverHLS() {
		if video.Codec != "h264" || !slices.Contains(video.Profiles, "high") || !slices.Contains(video.Ranges, "sdr") {
			continue
		}
		if video.MaxFrameRate > 0 && frameRate > video.MaxFrameRate+frameRateSlack {
			continue
		}
		fitWidth, fitHeight := spec.Fitted(picture.Width, picture.Height, picture.SampleAspectRatio,
			tighter(video.MaxWidth, capWidth), tighter(video.MaxHeight, capHeight))
		if fitWidth < 2 || fitHeight < 2 {
			continue
		}
		foundLevel, ok := spec.LevelFor(fitWidth, fitHeight, frameRate, int64(fitWidth)*int64(fitHeight)*6)
		if !ok || (video.MaxLevel > 0 && foundLevel > video.MaxLevel) {
			continue
		}
		if width == 0 || fitWidth*fitHeight > width*height {
			width, height, level = fitWidth, fitHeight, foundLevel
		}
	}
	return width, height, level
}

// videoOverHLS is the kinds of picture the device shows over HLS: its own HLS
// list when it has one, else its video list.
func (device Device) videoOverHLS() []VideoCapability {
	if device.HLS != nil && device.HLS.Video != nil {
		return device.HLS.Video
	}
	return device.Video
}

// pictureFact is why the picture isn't sent as it is, in the refusal reasons' words, chosen
// as that way's closer fact: a device that failed on it first, then a film
// whose index can't be cut on, then the picture's own limits in the order a
// device meets them. "" when the picture plays as it is.
func (device Device) pictureFact(version collection.Version, found collection.Copy, measured bool) string {
	if device.cannot(version.ID, "") {
		return "failed-on-device"
	}
	if fact := device.pictureLimitFact(*found.Reading.Picture); fact != "" {
		return fact
	}
	if !measured {
		// The picture is one the device shows, but its index can't be cut on.
		return "picture-not-kept"
	}
	return ""
}

// pictureLimitFact is pictureFact's part that judges the picture against the
// device's entries.
func (device Device) pictureLimitFact(picture media.Picture) string {
	videos := device.videoOverHLS()
	var size, interlaced, rate, rangeProblem bool
	for _, video := range videos {
		if video.Codec != picture.Codec {
			continue
		}
		if picture.Profile != "" && !slices.Contains(video.Profiles, profileName(picture.Profile)) {
			continue
		}
		if video.MaxLevel > 0 && picture.Level > video.MaxLevel {
			continue
		}
		if video.MaxWidth > 0 && picture.Width > video.MaxWidth || video.MaxHeight > 0 && picture.Height > video.MaxHeight {
			size = true
			continue
		}
		if picture.Interlaced && !video.Interlaced {
			interlaced = true
			continue
		}
		if video.MaxFrameRate > 0 && picture.FrameRate > video.MaxFrameRate+frameRateSlack {
			rate = true
			continue
		}
		if _, ok := video.shows(picture); !ok {
			rangeProblem = true
			continue
		}
		return ""
	}
	switch {
	case size:
		return "size-not-played"
	case interlaced:
		return "interlaced-not-played"
	case rate:
		return "frame-rate-not-played"
	case rangeProblem:
		return "range-not-played"
	}
	return "picture-not-played"
}

// compatibility is a Dolby Vision picture's compatibility with a picture of
// its own beneath it: 1 HDR10, 2 SDR, 4 HLG, 6 an enhancement layer over one of
// them. 0 is profile 5 and AV1 profile 10.0, which have none, and so does a
// reading that doesn't give one.
func compatibility(picture *media.Picture) int {
	if picture.DolbyVision == nil {
		return -1
	}
	return picture.DolbyVision.Compatibility
}

// tighter is the smaller of two limits, where 0 is none.
func tighter(limit, other int) int {
	if limit == 0 || (other > 0 && other < limit) {
		return other
	}
	return limit
}

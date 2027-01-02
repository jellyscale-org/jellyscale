package playback

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// convertedAudioBitrate is what stereo AAC is encoded at, the fallback when
// no declared surround format takes the sound. Surround is encoded at the
// rate its codec is given for 5.1: 640 kbit/s for E-AC-3 and AC-3 (AC-3's
// ceiling, and the rate Netflix measured as perceptually transparent for
// 5.1 Dolby Digital Plus), 384 kbit/s for AAC.
const (
	convertedAudioBitrate  = 192_000
	convertedAudioChannels = 2
	surroundBitrate        = 640_000
	aacSurroundBitrate     = 384_000
	// ticksPerMs is the keyframe index's clock against the version's.
	ticksPerMs = 10_000
)

// convertedSound is the sound a copied picture's converted track is encoded
// to. A source with six or more channels gets the first surround format the
// device declared over HLS that takes six channels, in the order E-AC-3,
// AC-3, then AAC; 7.1 is downmixed to 5.1, the most those encoders take. A
// source with fewer channels, and one no declared format takes, gets stereo
// AAC, as converted sound always did.
func (device Device) convertedSound(sound collection.Track) (codec string, channels int, bitrate int64) {
	declared := device.Audio
	if device.HLS != nil && device.HLS.Audio != nil {
		declared = device.HLS.Audio
	}
	takes := func(want string) bool {
		return slices.ContainsFunc(declared, func(each AudioCapability) bool {
			return each.Codec == want && each.MaxChannels >= 6
		})
	}
	if sound.Channels >= 6 {
		for _, each := range []string{"eac3", "ac3"} {
			if takes(each) {
				return each, 6, surroundBitrate
			}
		}
		if takes("aac") {
			return "aac", 6, aacSurroundBitrate
		}
	}
	return "aac", convertedAudioChannels, convertedAudioBitrate
}

// codecRank is the preference set for converted sound: E-AC-3, AC-3,
// then AAC. It also breaks ties between in-file tracks of the same size.
func codecRank(codec string) int {
	switch codec {
	case "eac3":
		return 0
	case "ac3":
		return 1
	case "aac":
		return 2
	}
	return 3
}

// betterSound ranks a track above one already held: more channels first, then
// immersive audio (Dolby Atmos / DTS:X), then the codec preference. Ties keep
// the earlier track, so the choice is stable.
func betterSound(candidate, held collection.Track) bool {
	if candidate.Channels != held.Channels {
		return candidate.Channels > held.Channels
	}
	candidateImmersive := isImmersiveAudio(candidate)
	heldImmersive := isImmersiveAudio(held)
	if candidateImmersive != heldImmersive {
		return candidateImmersive
	}
	return codecRank(candidate.Codec) < codecRank(held.Codec)
}

// specialSoundTitle catches a track named as commentary or audio description
// where the file gave no disposition flag for it.
func specialSoundTitle(title string) bool {
	commentary, audioDescription := media.TitleFlags(title)
	return commentary || audioDescription
}

// copiedSound is the in-file track a no-pick conversion copies instead of
// encoding the default: it is the default's language, plays as-is on this
// device, has at least the channels conversion would deliver, is neither
// commentary nor audio description by flag or title, and the engine can copy
// it into fMP4 under the conversion's limits. It returns its stream index in
// the copy, or -1 when there is no such track, and whether the app reported as
// silent the track it was last sent: one that would have qualified and ranks
// ahead of the best left, or ties with it and comes first. That is why the
// default is converted or replaced; a report on a track that ranked behind the
// one still sent is not.
func (device Device) copiedSound(version collection.Version, found collection.Copy, sound collection.Track) (collection.Track, int, bool) {
	_, channels, _ := device.convertedSound(sound)
	if sound.Language == "" {
		return collection.Track{}, -1, false
	}
	var best, silent collection.Track
	index, bestAt, silentAt := -1, -1, -1
	for position, each := range version.Tracks {
		if each.Kind != "audio" || each.Beside || each.Commentary || each.AudioDescription ||
			specialSoundTitle(each.Title) || each.ID == sound.ID || each.Language != sound.Language ||
			each.Channels < channels || position >= len(found.Reading.Tracks) {
			continue
		}
		stream := found.Reading.Tracks[position].Stream()
		// Conversion's video and audio bitrates sum to Unlimited, so only the
		// ceiling in copyAudio can bind here.
		params := spec.Params{AudioCodecs: []string{each.Codec}, MaxAudioChannels: each.Channels, VideoBitrate: spec.Unlimited}
		if !spec.CanCopyAudio(stream, params) {
			continue
		}
		// Ranked before the skip below: a format the app dropped does not hide the track it reported.
		if device.silent(version.ID, each.ID) && (silentAt < 0 || betterSound(each, silent)) {
			silent, silentAt = each, position
		}
		if device.cannot(version.ID, each.ID) || !device.canCopyAudioOverHLS(stream, each) {
			continue
		}
		if index < 0 || betterSound(each, best) {
			best, index, bestAt = each, stream.Index, position
		}
	}
	passedOver := silentAt >= 0 && (index < 0 || betterSound(silent, best) || (!betterSound(best, silent) && silentAt < bestAt))
	return best, index, passedOver
}

// soundChoice is the sound a conversion sends: which track, whether the device
// plays it as-is so it is copied, what it would be encoded to otherwise, and
// whether it is converted or replaced because the app reported its sound silent.
type soundChoice struct {
	track          collection.Track
	index          int
	copied         bool
	encodeCodec    string
	encodeChannels int
	encodeBitrate  int64
	silent         bool
}

// copyParams are the parameters of the copy that sends the choice's sound: the
// track as it is when the device plays it, else encoded at the choice's rate.
func (choice soundChoice) copyParams(sourceID string) spec.Params {
	params := spec.Params{SourceID: sourceID, AudioIndex: choice.index, Copy: true,
		VideoBitrate: spec.Unlimited - choice.encodeBitrate, AudioBitrate: choice.encodeBitrate}
	if choice.copied {
		params.AudioCodecs, params.MaxAudioChannels = []string{choice.track.Codec}, choice.track.Channels
	}
	return params
}

// soundSentOf names the sound actually sent: a copied track as it is, or the
// codec and channels it was encoded to.
func soundSentOf(sound collection.Track, copied, encodeCodec string, encodeChannels int) SoundSent {
	sent := SoundSent{Sent: "as-it-is", Codec: sound.Codec, Channels: sound.Channels, FilmCodec: sound.Codec, FilmChannels: sound.Channels}
	if copied == "" {
		sent.Sent, sent.Codec, sent.Channels = "converted", encodeCodec, encodeChannels
	}
	return sent
}

func audioStream(found collection.Copy, track collection.Track, index int) (spec.Stream, bool) {
	if stream, ok := copyTrack(found, track); ok {
		return stream.Stream(), true
	}
	for _, each := range found.Reading.Tracks {
		if each.Index == index && each.Kind == "audio" {
			return each.Stream(), true
		}
	}
	return spec.Stream{}, false
}

// soundToSend decides a conversion's sound. An explicit pick always wins. With
// no pick, selectedAudio chooses the non-special original track when allowed
// and known (picks.skipOriginal is false), else the file's default; a default
// sound the device cannot copy over HLS is replaced by the best same-language
// in-file track the device can copy over HLS with at least the channels
// conversion would deliver. Nothing here changes a language without a pick. A
// playback whose sound will be encoded anyway, as under a data cap, keeps that
// default and does not substitute a track.
func (device Device) soundToSend(version collection.Version, found collection.Copy, picks trackPicks, defaultIndex, capWidth int) soundChoice {
	sound, index, hasSound := selectedAudio(version, found, picks, defaultIndex)
	if !hasSound {
		return soundChoice{index: defaultIndex, encodeCodec: "aac", encodeChannels: convertedAudioChannels, encodeBitrate: convertedAudioBitrate}
	}
	canCopy := func(track collection.Track, streamIndex int) bool {
		stream, ok := audioStream(found, track, streamIndex)
		return ok && device.canCopyAudioOverHLS(stream, track)
	}
	silent := device.silent(version.ID, sound.ID)
	if picks.audio.ID == "" && capWidth == 0 && (device.cannot(version.ID, sound.ID) || !canCopy(sound, index)) {
		other, at, passedOver := device.copiedSound(version, found, sound)
		silent = silent || passedOver
		if at >= 0 {
			sound, index = other, at
		}
	}
	encodeCodec, encodeChannels, encodeBitrate := device.convertedSound(sound)
	return soundChoice{track: sound, index: index,
		copied:      !device.cannot(version.ID, sound.ID) && canCopy(sound, index),
		encodeCodec: encodeCodec, encodeChannels: encodeChannels, encodeBitrate: encodeBitrate, silent: silent}
}

// conversion is how a version plays with its picture as it is and the rest
// converted: what Making makes, and what the viewer is told.
type conversion struct {
	made          spec.Spec
	variant       string
	readingID     string
	digest        string
	streamStartMs int64
	// layout and firstKeyframe cut the stream, for the segment a start is in.
	layout        spec.Layout
	firstKeyframe int64
	why           []string
	sound         SoundSent
	// soundID is the public identity of the track whose sound is sent.
	soundID string
	// fallback is the encode that goes on where the index proves wrong; nil for a codec with none.
	fallback *spec.Spec
	// reencoded says the picture is an encode, not the film's own; its layout is
	// the fixed grid over lengthMs.
	reencoded bool
	// boundedFallback marks the one bounded SDR fallback allowed on an HDR-capable
	// device after a bare "re-encoded" report has no 7-day playback record left.
	boundedFallback bool
	lengthMs        int64
	estimated       bool
	picture         PictureSent
	cause           string // Why a measured length was not available, for the operator.
	// prepared says the re-encode is a prepared rendition, made whole before Play: its segments are sent as they
	// are stored, and no job is asked for.
	prepared bool
	// preparedVideo says the conversion uses a separate video-only 1080p SDR
	// prepared rendition paired with independent audio streams (preparedHash
	// names the video-only spec hash). made retains the audio-bearing live spec
	// so combined fallback remains playable if separate admission refuses.
	preparedVideo bool
	// preparedHash is the matching prepared rendition's spec hash when one applies,
	// so committing a live fallback can clear an expiry/budget tombstone without
	// planning-time writes touching abandoned candidates.
	preparedHash string
	// demandPrepared says the copy's location opts in to preparing preparedHash
	// and no whole rendition is ready yet, even when live GPU encoding suppresses
	// an on-demand CPU prepared job.
	demandPrepared bool
	// onDemand is the prepared spec Play makes itself while the viewer watches, when the rendition is not whole yet.
	// It is the candidate the admission tries first; the fields above stay as the live fallback a slow worker forces.
	onDemand *conversion
	// gpuFallbacks holds lower-ranked verified GPU H.264 encode candidates
	// (each with a distinct Spec.Hash) tried before cpuFallback so reserve can
	// fall through to a less-busy or LP GPU worker before falling back to CPU.
	gpuFallbacks []*conversion
	// cpuFallback is the live CPU libx264 counterpart of a GPU-encoded live
	// H.264 conversion, tried if GPU admission is refused (with a distinct
	// Spec.Hash so encoders never mix inside one rendition).
	cpuFallback *conversion
	// admitted is the unchanged-worker capacity baseline returned by Making
	// when this conversion was admitted.
	admitted *transcode.AdmittedBasis
	// separate holds the separate video and audio plan when serving separate
	// streams; combinedReason explains why an HLS
	// playback stayed combined.
	separate       *separateAudioPlan
	combinedReason string
}

// copySource is what a version's picture is copied over HLS from: the film's
// source and the keyframe index the stream is cut on.
type copySource struct {
	source    spec.Source
	keyframes []int64
	end       int64
	layout    spec.Layout
	picture   media.Picture
	shown     string // The range the device shows the picture in over HLS.
}

// copyOf says whether the version's picture can be copied over HLS to the
// device, and from what; nil when it can't. A version the player failed on, a
// copy whose own file failed, and a picture the engine can't copy never can.
// The gates are the ones the plan lists (copyGate, copySourceOf); Play adds what
// only it reads: the keyframe index as it is now, and whether converting the film
// failed for the film's own reason.
func (service *Service) copyOf(ctx context.Context, device Device, version collection.Version, found collection.Copy) (*copySource, error) {
	shown, why := device.copyGate(version, found)
	if why != "" {
		return nil, nil
	}
	failed, listed := ctx.Value(asListedKey{}).(map[string]string)
	keyframes, end := found.Keyframes, found.VideoEndTicks
	var err error
	if !listed {
		if keyframes, end, err = collection.KeyframeIndex(ctx, service.Pool, version.ID); err != nil {
			return nil, err
		}
	}
	cut, why := copySourceOf(version, found, shown, keyframes, end)
	if why != "" {
		return nil, nil
	}
	failure := failed[found.ID+"\x00"+found.Token]
	if !listed {
		if failure, err = transcode.CopyFailed(ctx, service.Pool, found.ID, found.Token); err != nil {
			return nil, err
		}
	}
	if failure != "" {
		operatorLog(ctx).Warn("a film is not converted: converting it failed for the film's own reason; it is tried again when its file changes, or in a while",
			"version", version.ID, "why", failure)
		passedOver(ctx, version.ID, "copy", "failed-before")
		return nil, nil
	}
	return cut, nil
}

// converts says whether the version plays on the device with its picture as it
// is and the rest converted, and how.
func (service *Service) converts(ctx context.Context, device Device, version collection.Version, found collection.Copy, picks trackPicks) (*conversion, error) {
	cut, err := service.copyOf(ctx, device, version, found)
	if err != nil || cut == nil {
		return nil, err
	}
	return cut.conversion(device, version, found, device.soundToSend(version, found, picks, cut.source.DefaultAudio(), 0), 0)
}

// conversion is the picture copied with the sound choice sends. A nonzero
// capWidth says the viewer's cap is why the sound is converted, and not that
// the device can't play it.
func (cut *copySource) conversion(device Device, version collection.Version, found collection.Copy, choice soundChoice, capWidth int) (*conversion, error) {
	sound, hasSound := choice.track, choice.track.ID != ""
	made, err := spec.NewSpec(compact(version.ID), choice.copyParams(compact(found.ID)), cut.source)
	if err != nil {
		return nil, err
	}
	// Dropped layers are no how.why reason: rangePreservation says what range was kept.
	if stripsDolbyVision(cut.picture, cut.shown) {
		made.StripDolbyVision = true
	}
	if hasSound && made.AudioCopy == "" {
		made.AudioEncode, made.AudioEncodeChannels = choice.encodeCodec, choice.encodeChannels
	}
	converted := &conversion{made: made, variant: spec.StreamInf(made, cut.source), readingID: version.ID,
		digest: indexDigest(cut.keyframes, cut.end), streamStartMs: cut.keyframes[0] / ticksPerMs, why: []string{},
		layout: cut.layout, firstKeyframe: cut.keyframes[0], soundID: sound.ID}
	if codec := cut.source.VideoCodec(); spec.CanRecode(codec) && !cut.picture.HasNoBaseLayerDolbyVision() {
		fallback := made.Recoded(codec, cut.source.ToneMap())
		converted.fallback = &fallback
	}
	switch {
	case !slices.Contains(device.Delivery, "file") || !device.playsContainer(found.Container):
		converted.why = append(converted.why, "container-not-played")
	case device.misreads(found):
		converted.why = append(converted.why, "player-misreads-file")
	}
	if !hasSound {
		converted.sound = SoundSent{Sent: "as-it-is"}
		return converted, nil
	}
	converted.sound = soundSentOf(sound, made.AudioCopy, choice.encodeCodec, choice.encodeChannels)
	converted.why = soundWhy(converted.why, choice.silent, sound, made.AudioCopy, converted.sound, capWidth, false, device, version)
	return converted, nil
}

// indexDigest names one keyframe index and its end, so a request can tell the
// index it reads from the one its playback was planned on.
func indexDigest(keyframes []int64, end int64) string {
	sum := sha256.New()
	for _, each := range append(slices.Clone(keyframes), end) {
		_ = binary.Write(sum, binary.BigEndian, each)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func compact(id string) string {
	return strings.ReplaceAll(strings.ToLower(id), "-", "")
}

// playsOverHLS says whether the player plays the track's sound, with all its
// channels, over HLS.
func (device Device) playsOverHLS(track collection.Track) bool {
	audio := device.Audio
	if device.HLS != nil && device.HLS.Audio != nil {
		audio = device.HLS.Audio
	}
	return slices.ContainsFunc(audio, func(each AudioCapability) bool {
		return each.Codec == track.Codec && track.Channels <= each.MaxChannels
	})
}

// canCopyAudioOverHLS reports whether this device plays track over HLS and the
// engine can copy stream into fMP4 under uncapped conversion limits.
func (device Device) canCopyAudioOverHLS(stream spec.Stream, track collection.Track) bool {
	if !device.playsOverHLS(track) {
		return false
	}
	// Conversion's video and audio bitrates sum to Unlimited, so only the
	// ceiling in copyAudio can bind here.
	params := spec.Params{
		AudioCodecs:      []string{track.Codec},
		MaxAudioChannels: track.Channels,
		VideoBitrate:     spec.Unlimited,
	}
	return spec.CanCopyAudio(stream, params)
}

// reserve asks Making to admit and transactionally reserve capacity for the
// conversion alongside onAdmit, and says why not as the viewer is told it and
// as the operator's log tells it, with what Making counted when it refused as
// machines-too-slow, for the failure record. fromMs, on the version's clock, is
// where the playback starts: a live job covering that start is joined, and any
// other reserves room of its own. join is the one wait shared by this Play
// decision. onAdmit is given the candidate that won admission, so the playback's
// plan and answer describe the spec actually reserved, not the one first offered.
// A dry one only looks: nothing is locked or reserved, and onAdmit has no
// transaction.
var (
	errPreparedVideoLost     = errors.New("prepared video rendition is no longer whole")
	errPreparedAudioNotWhole = errors.New("prepared audio rendition is not whole")
)

func (service *Service) reserve(ctx context.Context, who Who, titleID string, converted *conversion, fromMs int64, playbackID string, hasFallback bool, onAdmit func(pgx.Tx, *conversion) error, join *joinBudget, dry bool) (string, Refusal, cause, *admissionInputs, bool, error) {
	if converted.prepared && converted.separate == nil && dry {
		return transcode.DeliveryMade, "", cause{}, nil, false, onAdmit(nil, converted)
	}
	if converted.prepared && converted.separate == nil {
		// Every segment is stored: nothing is made, so nothing needs room or a reservation.
		// Lock shared and refresh kept_at in the same transaction as the playback insert so
		// abandoned candidates never touch kept_at and a concurrent sweep cannot evict it mid-commit.
		kept := false
		err := pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
			var err error
			kept, err = transcode.SelectPreparedIn(ctx, tx, converted.made.Hash())
			if err != nil || !kept {
				return err
			}
			return onAdmit(tx, converted)
		})
		if err != nil {
			return "", "", cause{}, nil, false, err
		}
		if !kept {
			return "", WaitAgain, cause{}, nil, false, WaitAgain
		}
		return transcode.DeliveryMade, "", cause{}, nil, false, nil
	}
	if converted.prepared && converted.preparedVideo && converted.separate != nil {
		videoSt := converted.separate.streams[videoStream]
		audioSt := converted.separate.streams[converted.separate.selectedStream]
		if dry {
			videoWhole, err := transcode.PreparedWhole(ctx, service.Pool, videoSt.Hash)
			if err != nil {
				return "", "", cause{}, nil, false, err
			}
			if !videoWhole {
				return "", WaitAgain, cause{}, nil, false, WaitAgain
			}
			audioWhole, err := transcode.PreparedWhole(ctx, service.Pool, audioSt.Hash)
			if err != nil {
				return "", "", cause{}, nil, false, err
			}
			if audioWhole {
				return transcode.DeliveryMade, "", cause{}, nil, false, onAdmit(nil, converted)
			}
		} else {
			audioReady, err := service.checkPreparedWhole(ctx, audioSt.Hash)
			if err != nil {
				return "", "", cause{}, nil, false, err
			}
			if audioReady {
				videoKept, bothKept := false, false
				err := pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
					var err error
					videoKept, err = transcode.SelectPreparedIn(ctx, tx, videoSt.Hash)
					if err != nil || !videoKept {
						return err
					}
					bothKept, err = transcode.SelectPreparedIn(ctx, tx, audioSt.Hash)
					if err != nil {
						return err
					}
					if !bothKept {
						return errPreparedAudioNotWhole
					}
					return onAdmit(tx, converted)
				})
				if errors.Is(err, errPreparedAudioNotWhole) {
					err = nil
				}
				if err != nil {
					return "", "", cause{}, nil, false, err
				}
				if !videoKept {
					return "", WaitAgain, cause{}, nil, false, WaitAgain
				}
				if bothKept {
					return transcode.DeliveryMade, "", cause{}, nil, false, nil
				}
			}
		}
	}
	if service.Making == nil {
		slog.Error("a conversion was asked of a role that can't start one")
		return "", CannotConvertNow, noRoleConverts, nil, false, nil
	}
	live, err := service.liveTitlePlaybacks(ctx, who, titleID)
	if err != nil {
		return "", "", cause{}, nil, false, err
	}
	// Only a live playback of the same title on this device counts as replaced;
	// jobs of other titles on the device keep their room as playbacks of their own.
	start := converted.layout.At(fromMs*ticksPerMs - converted.firstKeyframe)
	ask := func(candidate *conversion) (transcode.Admission, error) {
		viewer := transcode.Viewer{
			PlaySessionID: playbackID,
			UserID:        who.ProfileID,
			DeviceID:      playbackID,
			Item:          candidate.made.Item,
		}
		if candidate.separate != nil {
			audioStream := candidate.separate.streams[candidate.separate.selectedStream]
			audioReq := transcode.Reservation{
				Spec:        audioStream.Spec,
				Start:       start,
				Segments:    candidate.layout.Count(),
				Viewer:      viewer,
				UserID:      who.ProfileID,
				Replacement: audioReplacementFor(live),
				GraceUntil:  join.grace,
			}
			if candidate.prepared && candidate.preparedVideo {
				// Video is already stored whole in prepared_renditions: reserve
				// only the audio job and keep the shared prepared lock on video
				// until commit so a concurrent sweep cannot evict it mid-commit.
				videoSt := candidate.separate.streams[videoStream]
				reqs := []transcode.Reservation{audioReq}
				if dry {
					all, err := service.Making.LookAtBatch(ctx, reqs)
					if err != nil {
						return transcode.Admission{}, err
					}
					if all[0].Reason != "" {
						return all[0], nil
					}
					return all[0], onAdmit(nil, candidate)
				}
				all, err := service.Making.ReserveBatch(ctx, reqs, func(tx pgx.Tx, admissions []transcode.Admission) error {
					kept, err := transcode.SelectPreparedIn(ctx, tx, videoSt.Hash)
					if err != nil {
						return err
					}
					if !kept {
						return errPreparedVideoLost
					}
					admitted := *candidate
					sep := *candidate.separate
					sep.videoAdmitted = nil
					sep.audioAdmitted = admissions[0].Admitted
					admitted.separate = &sep
					admitted.admitted = nil
					return onAdmit(tx, &admitted)
				})
				if err != nil {
					return transcode.Admission{}, err
				}
				return all[0], nil
			}
			reqs := []transcode.Reservation{
				{
					Spec:        candidate.separate.videoSpec,
					Start:       start,
					Segments:    candidate.layout.Count(),
					Viewer:      viewer,
					UserID:      who.ProfileID,
					Replacement: replacementFor(live, candidate.separate.videoSpec),
					GraceUntil:  join.grace,
				},
				audioReq,
			}
			if dry {
				all, err := service.Making.LookAtBatch(ctx, reqs)
				if err != nil {
					return transcode.Admission{}, err
				}
				for _, a := range all {
					if a.Reason != "" {
						return a, nil
					}
				}
				return all[0], onAdmit(nil, candidate)
			}
			all, err := service.Making.ReserveBatch(ctx, reqs, func(tx pgx.Tx, admissions []transcode.Admission) error {
				admitted := *candidate
				sep := *candidate.separate
				sep.videoAdmitted = admissions[0].Admitted
				sep.audioAdmitted = admissions[1].Admitted
				admitted.separate = &sep
				admitted.admitted = admissions[0].Admitted
				if err := onAdmit(tx, &admitted); err != nil {
					return err
				}
				if candidate != converted && candidate.preparedVideo {
					return transcode.TrackPrepared(ctx, tx, candidate.separate.videoSpec.Hash(), candidate.separate.videoSpec.Source, candidate.layout.Count())
				}
				if candidate.preparedHash != "" {
					return transcode.DemandPreparedIn(ctx, tx, candidate.preparedHash)
				}
				return nil
			})
			if err != nil {
				return transcode.Admission{}, err
			}
			for _, a := range all {
				if a.Reason != "" {
					return a, nil
				}
			}
			return all[0], nil
		}
		if dry {
			admission, err := service.Making.LookAt(ctx, candidate.made, start, who.ProfileID, playbackID)
			if err == nil && admission.Reason == "" {
				err = onAdmit(nil, candidate)
			}
			return admission, err
		}
		return service.Making.Reserve(ctx, transcode.Reservation{
			Spec:        candidate.made,
			Start:       start,
			Segments:    candidate.layout.Count(),
			Viewer:      viewer,
			UserID:      who.ProfileID,
			Replacement: replacementFor(live, candidate.made),
			GraceUntil:  join.grace,
		}, func(tx pgx.Tx, admission transcode.Admission) error {
			admitted := *candidate
			admitted.admitted = admission.Admitted
			if err := onAdmit(tx, &admitted); err != nil {
				return err
			}
			if candidate != converted && candidate.made.Prepared {
				// The rendition is now being made on demand: start or refresh its unready row in the same transaction as
				// the playback and job, before any worker can claim it, so partial work is not aged out while watched and a
				// later failure counts toward the preparer's attempts.
				return transcode.TrackPrepared(ctx, tx, candidate.made.Hash(), candidate.made.Source, candidate.layout.Count())
			}
			if candidate.preparedHash != "" {
				return transcode.DemandPreparedIn(ctx, tx, candidate.preparedHash)
			}
			return nil
		})
	}
	askWithFallback := func(c *conversion) func() (transcode.Admission, error) {
		return func() (transcode.Admission, error) {
			adm, err := ask(c)
			if err != nil || adm.Reason == "" || c.separate == nil {
				return adm, err
			}
			// Surround sound never costs a viewer the Play stereo would have had:
			// ask again with the sound in stereo, and let every rule below judge
			// that. It is put back for the next wait on a joining worker.
			if surround := c.separate; surround.stereo != nil {
				c.separate = surround.stereo
				defer func() { c.separate = surround }()
				if adm, err = ask(c); err != nil || adm.Reason == "" {
					return adm, err
				}
			}
			// On an unready on-demand prepared video rendition, let a final
			// slow-worker refusal fall back to live separate-audio first rather
			// than downgrading immediately to combined delivery.
			if c != converted && c.preparedVideo && !c.prepared &&
				((adm.Reason == spec.NoWorkerHoldsIt && !adm.Joining && !adm.UnconfirmedRehearsal) ||
					(!adm.Joining && adm.Reason == spec.NoWorkerHasTheMemory && preparedNeedsMoreMemory(c.separate.videoSpec, c.made))) {
				return adm, nil
			}
			// On a live GPU conversion with ranked GPU or CPU fallbacks, let a
			// remembered failure or final slow-worker refusal try the next
			// encoder candidate with separate streams intact rather than retrying
			// the failing GPU encoder as a combined stream.
			if (c.cpuFallback != nil || len(c.gpuFallbacks) > 0) &&
				(adm.Reason == spec.RememberedFailure ||
					(adm.Reason == spec.NoWorkerHoldsIt && !adm.Joining && !adm.UnconfirmedRehearsal)) {
				return adm, nil
			}
			// A conversion already known to be too slow is refused, not made again
			// in one stream, which makes the same picture from the same file and
			// writes to the same made location.
			if adm.SlowPair || adm.SlowStore {
				return adm, nil
			}
			// Separate delivery is a choice, never a requirement:
			// when only the separate batch is refused (for example at the audio bound
			// or on a tight worker), serve combined delivery instead.
			combined := *c
			combined.separate = nil
			combined.prepared = false
			combined.preparedVideo = false
			combined.combinedReason = "separate-admission-refused"
			combAdm, combErr := ask(&combined)
			if combErr == nil && combAdm.Reason == "" {
				return combAdm, nil
			}
			return adm, err
		}
	}
	candidate := converted
	if converted.onDemand != nil {
		candidate = converted.onDemand
	}
	admission, err := service.admission(ctx, join, askWithFallback(candidate))
	if errors.Is(err, errPreparedVideoLost) {
		return "", WaitAgain, cause{}, nil, false, WaitAgain
	}
	if err != nil {
		return "", "", cause{}, nil, false, err
	}
	candidateVideoSpec := candidate.made
	if candidate.preparedVideo && candidate.separate != nil {
		candidateVideoSpec = candidate.separate.videoSpec
	}
	if candidate != converted && leavesPrepared(admission, candidateVideoSpec, converted.made) {
		// No machine or pair can hold the prepared spec even empty: the slow-worker case (or a prepared HDR
		// encoder preset that needs more memory than the live preset). Capacity that is merely busy or joining
		// does not come here: askWithFallback has already asked for one combined live stream where the separate
		// streams were refused, and the Play is told it is busy only when that has no room either. Stream the
		// ordinary live conversion and leave the 30-day rendition to the background preparer; its segments are
		// never promoted.
		if candidateVideoSpec.HDRReencode() {
			slog.Info("no worker can hold a prepared HDR rendition; Play streams the ordinary live HDR conversion", "spec", candidateVideoSpec.Hash(), "cost", admission.Cost, "memory", admission.Memory)
		} else {
			slog.Info("no worker can hold a prepared rendition; Play streams the ordinary 1080p conversion", "spec", candidateVideoSpec.Hash(), "cost", admission.Cost)
		}
		passedOver(ctx, converted.readingID, "prepared", admissionCause(admission.Reason).code)
		candidate = converted
		admission, err = service.admission(ctx, join, askWithFallback(candidate))
		if errors.Is(err, errPreparedVideoLost) {
			return "", WaitAgain, cause{}, nil, false, WaitAgain
		}
		if err != nil {
			return "", "", cause{}, nil, false, err
		}
	}
	isTempRefusal := func(a transcode.Admission) bool {
		if a.Joining || a.UnconfirmedRehearsal {
			return true
		}
		switch a.Reason {
		case spec.NoWorkerWithFreeCores, spec.NoWorkerWithFreeMemory, spec.NoWorkerWithFreeScratch:
			return true
		}
		return false
	}
	if admission.Reason != "" && len(candidate.gpuFallbacks) > 0 {
		for _, alt := range candidate.gpuFallbacks {
			altAdm, altErr := service.admission(ctx, join, askWithFallback(alt))
			if errors.Is(altErr, errPreparedVideoLost) {
				return "", WaitAgain, cause{}, nil, false, WaitAgain
			}
			if altErr != nil {
				return "", "", cause{}, nil, false, altErr
			}
			if altAdm.Reason == "" {
				slog.Info("primary GPU H.264 encode unavailable; using alternate GPU candidate", "spec", candidate.made.Hash(), "reason", admission.Reason, "alt_spec", alt.made.Hash())
				candidate = alt
				admission = altAdm
				break
			}
			if isTempRefusal(altAdm) && !isTempRefusal(admission) {
				candidate = alt
				admission = altAdm
			}
		}
	}
	if admission.Reason != "" && candidate.cpuFallback != nil {
		cpuAdm, cpuErr := service.admission(ctx, join, askWithFallback(candidate.cpuFallback))
		if cpuErr == nil && cpuAdm.Reason == "" {
			slog.Info("GPU H.264 encode unavailable; falling back to CPU libx264", "spec", candidate.made.Hash(), "reason", admission.Reason, "cpu_spec", candidate.cpuFallback.made.Hash())
			candidate = candidate.cpuFallback
			admission = cpuAdm
		} else if cpuErr == nil && (admission.Reason == spec.RememberedFailure || (admission.Reason == spec.NoWorkerHoldsIt && !admission.Joining && !admission.UnconfirmedRehearsal)) {
			candidate = candidate.cpuFallback
			admission = cpuAdm
		}
	}
	if admission.Reason == "" {
		if admission.How != "" {
			slog.Info("a conversion was admitted", "how", admission.How, "cost", admission.Cost, "capacities", admission.Capacities)
		}
		return admission.Delivery, "", cause{}, nil, false, nil
	}
	if canStepDownAdmission(admission) && hasFallback {
		if candidate.made.HDRReencode() {
			slog.Info("no worker can hold a 10-bit HDR re-encode; trying fallback", "spec", candidate.made.Hash(), "reason", admission.Reason, "cost", admission.Cost, "memory", admission.Memory, "scratch", admission.Scratch)
		} else {
			slog.Info("no worker can hold this re-encode; trying fallback", "spec", candidate.made.Hash(), "reason", admission.Reason, "cost", admission.Cost, "memory", admission.Memory, "scratch", admission.Scratch)
		}
	} else {
		logAdmission(admission, service.Making.SegmentsURI)
	}
	refusal := admissionRefusal(admission)
	return "", refusal, admissionWhy(admission), inputsOf(refusal, admission, candidate.made), admission.Joining, nil
}

// canStepDownAdmission says whether an admission refusal means no current
// worker (or pair) can hold the job even empty, with no capacity joining or
// unconfirmed start-up rehearsal pending.
func canStepDownAdmission(admission transcode.Admission) bool {
	if admission.Joining || admission.UnconfirmedRehearsal {
		return false
	}
	switch admission.Reason {
	case spec.NoWorkerHoldsIt, spec.NoWorkerHasTheMemory, spec.NoWorkerHasTheScratch:
		return true
	}
	return false
}

// fallsBackToLive says whether a refused prepared on-demand job should stream the ordinary 1080p conversion instead.
// Only a final, non-waitable "no machine or pair can hold it" qualifies: a slow worker. Busy, joining, unconfirmed
// start-up rehearsal and spec-local refusals stay truthful, and the published reason always comes from the attempt that wins.
func fallsBackToLive(admission transcode.Admission, hasOnDemand bool) bool {
	return hasOnDemand && admission.Reason == spec.NoWorkerHoldsIt && !admission.Joining && !admission.UnconfirmedRehearsal
}

// leavesPrepared says a refused prepared on-demand job gives way to the live
// conversion.
func leavesPrepared(admission transcode.Admission, prepared, live spec.Spec) bool {
	return fallsBackToLive(admission, true) ||
		(!admission.Joining && admission.Reason == spec.NoWorkerHasTheMemory && preparedNeedsMoreMemory(prepared, live))
}

// idleChoice is the conversion reserve would take on an idle server of this
// kind: the prepared rendition Play makes itself, unless no machine holds it.
func (service *Service) idleChoice(ctx context.Context, live *conversion) (*conversion, error) {
	if live == nil || live.onDemand == nil || service.Making == nil {
		return live, nil
	}
	admission, err := service.Making.LookIdle(ctx, live.onDemand.made)
	if err != nil || leavesPrepared(admission, live.onDemand.made, live.made) {
		return live, err
	}
	return live.onDemand, nil
}

// preparedNeedsMoreMemory reports whether the prepared spec requires a higher
// memory class than the live spec of the same picture, so an on-demand
// prepared HDR job whose memory class exceeds every worker can still fall back
// to the lighter live HDR conversion while keeping equal-memory refusals strict.
func preparedNeedsMoreMemory(preparedSpec, liveSpec spec.Spec) bool {
	preparedMem, _, pErr := preparedSpec.Price()
	liveMem, _, lErr := liveSpec.Price()
	return pErr == nil && lErr == nil && preparedMem > liveMem
}

// joiningTemporary says whether capacity known to be joining turns this
// refusal into a temporary waitable refusal (machines-busy / capacity_joining).
func joiningTemporary(admission transcode.Admission) bool {
	if !admission.Joining {
		return false
	}
	switch admission.Reason {
	case spec.NoWorkerRunning, spec.NoWorkerOfThisOutputVersion, spec.NoWorkerHoldsIt,
		spec.NoWorkerHasTheMemory, spec.NoWorkerHasTheScratch:
		return true
	}
	return false
}

// rehearsalTemporary says whether an unconfirmed slow start-up rehearsal
// turns this refusal into a temporary refusal (machines-busy /
// rehearsal_unconfirmed).
func rehearsalTemporary(admission transcode.Admission) bool {
	return admission.UnconfirmedRehearsal && admission.Reason == spec.NoWorkerHoldsIt
}

// admissionWhy is why the operator's log says Making refused. A refusal the
// joining capacity or an unconfirmed start-up rehearsal makes temporary names
// that, not a permanent lack of workers, speed or budget.
func admissionWhy(admission transcode.Admission) cause {
	if joiningTemporary(admission) {
		return capacityJoining
	}
	if rehearsalTemporary(admission) {
		return rehearsalUnconfirmed
	}
	return admissionCause(admission.Reason)
}

// admissionRefusal is the reason Play gives for Making's answer. A refusal with
// capacity known to be joining or held back solely by an unconfirmed start-up
// rehearsal is machines-busy with Retry-After, not cannot-convert-now or
// machines-too-slow.
func admissionRefusal(admission transcode.Admission) Refusal {
	if joiningTemporary(admission) || rehearsalTemporary(admission) {
		return MachinesBusy
	}
	switch admission.Reason {
	case spec.NoWorkerWithFreeCores, spec.NoWorkerWithFreeMemory, spec.NoWorkerWithFreeScratch, spec.WorkersAtCopyBound:
		return MachinesBusy
	case spec.NoWorkerHoldsIt:
		return MachinesTooSlow
	}
	return CannotConvertNow
}

// logAdmission writes what Making found of a refused conversion.
func logAdmission(admission transcode.Admission, segmentsURI string) {
	if joiningTemporary(admission) {
		slog.Info("a conversion was refused: its capacity is still joining", "reason", admission.Reason, "cost", admission.Cost)
		return
	}
	if rehearsalTemporary(admission) {
		slog.Info("a conversion was refused: a worker's slow start-up rehearsal is not yet confirmed", "reason", admission.Reason, "cost", admission.Cost, "machines", admission.Machines, "why", admission.Text)
		return
	}
	switch admission.Reason {
	case spec.NoWorkerWithFreeCores, spec.NoWorkerWithFreeMemory, spec.NoWorkerWithFreeScratch, spec.WorkersAtCopyBound:
		slog.Info("a conversion was refused: every worker is busy", "reason", admission.Reason, "cost", admission.Cost,
			"memory", admission.Memory, "scratch", admission.Scratch)
		return
	case spec.NoWorkerHoldsIt:
		// No worker could hold it alone, and no pair together for a shareable
		// re-encode, even with nothing else on them: waiting for room would not
		// help.
		slog.Warn("a conversion was refused: no machine is fast enough to make it as fast as it is watched",
			"reason", admission.Reason, "cost", admission.Cost, "machines", admission.Machines, "memory", admission.Memory, "scratch", admission.Scratch, "why", admission.Text)
		return
	case spec.StoreCannotKeepUp:
		slog.Warn("a conversion was refused: the made location could not keep up with its last playback",
			"reason", admission.Reason, "made_location", segmentsURI, "why", admission.Text)
		return
	case spec.RememberedFailure:
		// Neither the film's own failure nor a worker's fault: Making remembers neither here.
		slog.Warn("a conversion was refused for a while: its last attempt failed, and neither the film nor a worker was found at fault",
			"reason", admission.Reason, "why", admission.Text)
		return
	}
	slog.Warn("a conversion was refused: no worker can make it", "reason", admission.Reason, "why", admission.Text)
}

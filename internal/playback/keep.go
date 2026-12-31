package playback

import (
	"context"
	"log/slog"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// Why a capped film's own picture was not sent, for the operator's log and the
// count of capped Plays.
const (
	capUnmeasured = "unmeasured" // the film's peak was never measured
	capCounting   = "counting"   // a Matroska film's Cues bound its peak over the cap, and its packets are being counted
	capOverCap    = "over_cap"   // the film's measured peak is over the cap
	capNoCopy     = "no_copy"    // no file this device plays and no copy of the picture can be held
)

// startsPromptly says a file's init data, which a client holds before its first
// picture (the MP4 moov, or the Matroska header and Cues), takes no longer to
// arrive at the viewer's cap than one segment does. A file whose init takes
// longer is not sent under the cap while its picture can be copied over HLS,
// whose init is a few hundred bytes, with what the file gives the viewer.
func startsPromptly(peak media.Peak, maxBitrate int64) bool {
	return peak.InitBytes*8 <= min(maxBitrate, spec.Unlimited)*spec.SegmentSeconds
}

// capAsk is what a viewer's cap asks of a picture sent as it is.
type capAsk struct {
	maxBitrate int64
	// capWidth is the width of the box the cap gives. A sound converted under a
	// cap has the cap for its reason, as a re-encode does, and no other.
	capWidth int
	peak     media.Peak
	// playsFile says the device plays the file as it is, so a copy of its
	// picture is the cap's doing.
	playsFile bool
}

// cappable says a copy of the picture can be held under a cap. The encode that
// goes on where the copy's index is found wrong is held to a ceiling by its
// encoder, which an AV1 encode has none of, so such a copy is not kept.
func (cut *copySource) cappable() bool {
	return cut != nil && cut.source.VideoCodec() != "av1"
}

// unrated says the copy sends a track as it is whose file gives no rate. That
// track is among the tracks the film's peak measured, so the peak holds it.
func unrated(made spec.Spec) bool {
	return made.AudioCopy != "" && made.AudioBitrate <= 0
}

// soundRate is what the sound a copy sends takes at its heaviest. A track of no
// known rate takes no more than the film's peak, which is less than the guess
// the copy rule makes of it.
func soundRate(peak media.Peak, made spec.Spec) int64 {
	if unrated(made) {
		return min(made.SoundBitrate(), peak.Bps)
	}
	return made.SoundBitrate()
}

// copyRate is what a copy takes at its heaviest: its picture's peak and the
// sound it sends. A track the copy sends as it is was in the film's own peak, so
// that peak bounds the copy, and is its rate where the picture has no peak alone
// (a Matroska file's Cue bound) or the track has no rate to add.
func copyRate(peak media.Peak, made spec.Spec) int64 {
	switch {
	case made.AudioCopy == "":
		return peak.VideoBps + made.SoundBitrate()
	case !peak.Exact || unrated(made):
		return peak.Bps
	default:
		return min(peak.Bps, peak.VideoBps+made.SoundBitrate())
	}
}

// encoded is the choice's track converted, whatever the device would play as it is.
func (choice soundChoice) encoded(codec string, channels int, bitrate int64) soundChoice {
	choice.copied, choice.encodeCodec, choice.encodeChannels, choice.encodeBitrate = false, codec, channels, bitrate
	return choice
}

// soundSteps are the sounds a copy can send, from the one it would send without
// a cap (natural) down to AAC surround and stereo AAC of the sound that stays
// where a sound is encoded anyway (own, the default or the pick), each only where
// the device plays it over HLS. A film without sound has the one.
func soundSteps(device Device, natural, own soundChoice) []soundChoice {
	steps := []soundChoice{natural}
	if own.track.ID == "" {
		return steps
	}
	if own.track.Channels >= 6 && device.playsOverHLS(collection.Track{Codec: "aac", Channels: 6}) {
		steps = append(steps, own.encoded("aac", 6, aacSurroundBitrate))
	}
	if device.playsOverHLS(collection.Track{Codec: "aac", Channels: convertedAudioChannels}) {
		steps = append(steps, own.encoded("aac", convertedAudioChannels, convertedAudioBitrate))
	}
	return steps
}

// under is the copy of the film's picture sent under the viewer's cap: with the
// sound it would have without a cap if that holds, else with the sound stepped
// down, the picture never touched. It is nil where no sound holds it.
func (cut *copySource) under(device Device, version collection.Version, found collection.Copy, picks trackPicks, ask capAsk) (*conversion, error) {
	if !cut.cappable() {
		return nil, nil
	}
	natural := device.soundToSend(version, found, picks, cut.source.DefaultAudio(), 0)
	// The cap encodes the film's own sound, not a track sent in its place: that
	// track was a copy of what the device plays, which the cap no longer asks for.
	// The app's report that a sound did not start is still why it is not sent.
	own := device.soundToSend(version, found, picks, cut.source.DefaultAudio(), ask.capWidth)
	own.silent = natural.silent
	for step, choice := range soundSteps(device, natural, own) {
		// A sound the cap converts is the cap's doing, not the device's.
		capWidth := 0
		if step > 0 {
			capWidth = ask.capWidth
		}
		converted, err := cut.conversion(device, version, found, choice, capWidth)
		if err != nil {
			return nil, err
		}
		ceiling, boxed := spec.CapCeiling(ask.maxBitrate, soundRate(ask.peak, converted.made))
		if !boxed || !spec.CapHolds(ask.maxBitrate, copyRate(ask.peak, converted.made)) {
			continue
		}
		if converted.fallback != nil {
			converted.fallback.VideoBitrate = min(converted.fallback.VideoBitrate, ceiling)
		}
		if ask.playsFile || step > 0 {
			converted.why = append([]string{"data-cap"}, converted.why...)
		}
		return converted, nil
	}
	return nil, nil
}

// keeps sends the film's own picture under the viewer's cap where what was
// measured of it holds the cap: the file as it is while its start is prompt or
// its copy over HLS would carry less of what the viewer picked than the file,
// else its picture copied over HLS, with the sound stepped down as far as the
// cap needs. It says whether it did. A film it leaves is re-encoded or refused
// as before, with the reason on its candidate. playsFile is whether the device
// plays the file as it is, capWidth the width of the cap's box.
func (service *Service) keeps(ctx context.Context, request Request, each *candidate, capWidth int, playsFile bool) (bool, error) {
	peak := each.copy.Peak
	if !peak.Measured() {
		each.capReason = capUnmeasured
		notSent(request, each)
		return false, nil
	}
	// A file sends every track as it is, so its whole peak is what holds the cap.
	fileFits := playsFile && spec.CapHolds(request.MaxBitrate, peak.Bps)
	if fileFits && startsPromptly(peak, request.MaxBitrate) {
		return true, nil
	}
	cut, err := service.copyOf(ctx, request.Device, each.version, each.copy)
	if err != nil {
		return false, err
	}
	hinted := *each
	hinted.refusal = ""
	if request.PreferredAudioLanguage != "" || request.PreferredSubtitleLanguage != "" {
		softPicksConverted(request, &hinted)
	}
	copied, err := cut.under(request.Device, each.version, each.copy, hinted.picks, capAsk{request.MaxBitrate, capWidth, peak, playsFile})
	if err != nil {
		return false, err
	}
	var unhintedAudio *audioQuality
	if hinted.hintAudio && request.AudioTrackID == nil {
		// Record what the unhinted copy actually delivers under the cap (including
		// any audio step-down or engine conversion), and fall back to it (or to a
		// better-matching default track that fits the cap) if the hinted track
		// cannot fit or play over HLS.
		unhintedSkip := defaultSkipOriginal(request.Device, hinted.version)
		fallback := hinted
		fallback.clearHintAudio()
		fallback.picks.skipOriginal = unhintedSkip
		plain, err := cut.under(request.Device, each.version, each.copy, fallback.picks, capAsk{request.MaxBitrate, capWidth, peak, playsFile})
		if err != nil {
			return false, err
		}
		if copied == nil || !copied.soundPlays(request.Device) {
			defTried := false
			if !unhintedSkip && defaultBeatsOriginalForHint(hinted.version, request.PreferredAudioLanguage) {
				defFallback := hinted
				defFallback.clearHintAudio()
				defFallback.picks.skipOriginal = true
				defConv, err := cut.under(request.Device, each.version, each.copy, defFallback.picks, capAsk{request.MaxBitrate, capWidth, peak, playsFile})
				if err != nil {
					return false, err
				}
				if defConv != nil && defConv.soundPlays(request.Device) {
					defFallback.hintAudio = audioTrackMatchesHint(each.version, defConv.soundID, request.PreferredAudioLanguage)
					hinted, copied = defFallback, defConv
					defTried = true
				}
			}
			if !defTried && plain != nil && (copied == nil || plain.soundPlays(request.Device)) {
				hinted, copied = fallback, plain
			}
		}
		if plain != nil && copied != plain {
			q := audioDelivered(candidate{version: each.version, copy: each.copy, conversion: plain})
			unhintedAudio = &q
		}
	}
	switch {
	case copied != nil && (!fileFits || hinted.copyCarries(request.Device, copied)):
		if playsFile {
			why := "data-cap-over-cap"
			if fileFits {
				why = "data-cap-slow-start"
			}
			passedOver(ctx, each.version.ID, "file", why)
		}
		*each = hinted
		each.unhintedAudio = unhintedAudio
		each.refusal, each.conversion = "", copied
		each.shown, each.transform, each.webVTT = "", "", nil
		if hinted.hintWebVTT && hinted.webVTT != nil {
			each.webVTT, each.hintWebVTT = hinted.webVTT, true
		}
		if each.picks.audio.ID != "" && request.AudioTrackID != nil && !copied.soundPlays(request.Device) {
			each.refuseTrack("audio", each.picks.audio.ID)
			each.cause = audioNotPlayedOverHLS
		}
		if each.webVTT == nil {
			each.offerWebVTT()
		}
		return true, nil
	case fileFits:
		// A heavy start is no reason to re-encode a picture that holds the cap, nor to
		// refuse the viewer what the file gives and its copy can't.
		return true, nil
	}
	each.capReason = capOverCap
	switch {
	case !playsFile && !cut.cappable():
		each.capReason = capNoCopy
	case !peak.Exact:
		// A bound over the cap may be far over the packets' own peak: count them,
		// in the background, for the next Play, and re-encode this one.
		each.capReason = capCounting
		if request.dry {
			break
		}
		if err := collection.QueueScan(ctx, service.Pool, each.copy.VersionID); err != nil {
			slog.Warn("a film's packets were not queued to be counted for its peak", "version", each.version.ID, "error", err)
		}
	}
	notSent(request, each)
	return false, nil
}

// soundPlays says the device plays the sound the conversion sends over HLS: a
// track sent as it is was declared so, a sound encoded may not have been.
func (converted *conversion) soundPlays(device Device) bool {
	return converted.made.AudioCopy != "" || converted.sound.Codec == "" ||
		device.playsOverHLS(collection.Track{Codec: converted.sound.Codec, Channels: converted.sound.Channels})
}

// copyCarries says a copy of the picture gives the viewer what the file would of
// what they picked: a subtitle cues or WebVTT can carry (images WebVTT can't, nor
// unreadable text, which a player may show from the file), and a sound the device
// declared over HLS (a converted one may be stereo AAC it did not).
func (each *candidate) copyCarries(device Device, copied *conversion) bool {
	return each.carriesSubtitle() && copied.soundPlays(device)
}

// notSent tells the operator why a capped film's own picture was not sent, which
// the viewer sees only as a re-encode or a refusal.
func notSent(request Request, each *candidate) {
	peak := each.copy.Peak
	slog.Info("a capped film's own picture is not sent", "version", each.version.ID, "why", each.capReason,
		"peak_bps", peak.Bps, "exact", peak.Exact, "init_bytes", peak.InitBytes, "max_bitrate", request.MaxBitrate)
}

// cappedOriginal delivers the original rendition under the viewer's cap where
// keeps does, else refuses data-cap-not-met with the reason the cap does not
// hold it.
func (service *Service) cappedOriginal(ctx context.Context, request Request, each *candidate, capWidth int) error {
	if err := service.originalRendition(ctx, request, each); err != nil || each.refusal != "" {
		return err
	}
	if kept, err := service.keeps(ctx, request, each, capWidth, each.conversion == nil); err != nil || kept {
		if err == nil && kept && each.refusal == "" && each.conversion == nil {
			originalDefault(request, each)
			softPicks(request, each)
		}
		return err
	}
	if fallbackToUnhintedDirectPlay(request, each) {
		return nil
	}
	each.shown, each.transform, each.webVTT, each.conversion = "", "", nil, nil
	each.refusal, each.cause = DataCapNotMet, capRenditionNotMet
	switch each.capReason {
	case capUnmeasured:
		each.cause = capOriginalUnmeasured
	case capCounting:
		each.cause = capOriginalCounting
	}
	return nil
}

// cappedResult is what a started Play under a cap delivered: the film's own
// file or picture, a prepared rendition, or a re-encode with the reason the
// film's own picture was not sent.
func cappedResult(chosen candidate) string {
	switch {
	case chosen.conversion == nil:
		return "file"
	case !chosen.conversion.reencoded:
		return "copy"
	case chosen.conversion.prepared:
		return "prepared"
	}
	return chosen.capReason
}

// countCappedPlay counts a started Play under a cap that left its delivery to
// the server: one that chose a rendition did not.
func countCappedPlay(request Request, chosen candidate) {
	if request.MaxBitrate > 0 && request.RenditionID == nil {
		playCapped.WithLabelValues(cappedResult(chosen)).Inc()
	}
}

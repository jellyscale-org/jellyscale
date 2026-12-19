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
// whose init is a few hundred bytes.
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
// a cap down to AAC surround and stereo AAC, each only where the device plays
// it over HLS. A film without sound has the one.
func soundSteps(device Device, natural soundChoice) []soundChoice {
	steps := []soundChoice{natural}
	if natural.track.ID == "" {
		return steps
	}
	if natural.track.Channels >= 6 && device.playsOverHLS(collection.Track{Codec: "aac", Channels: 6}) {
		steps = append(steps, natural.encoded("aac", 6, aacSurroundBitrate))
	}
	if device.playsOverHLS(collection.Track{Codec: "aac", Channels: convertedAudioChannels}) {
		steps = append(steps, natural.encoded("aac", convertedAudioChannels, convertedAudioBitrate))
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
	for step, choice := range soundSteps(device, natural) {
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
// measured of it holds the cap: the file as it is while its start is prompt,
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
	copied, err := cut.under(request.Device, each.version, each.copy, each.picks, capAsk{request.MaxBitrate, capWidth, peak, playsFile})
	if err != nil {
		return false, err
	}
	switch {
	case copied != nil:
		each.refusal, each.conversion = "", copied
		each.shown, each.webVTT = "", nil
		if each.picks.audio.ID != "" && copied.made.AudioCopy == "" &&
			!request.Device.playsOverHLS(collection.Track{Codec: copied.sound.Codec, Channels: copied.sound.Channels}) {
			each.refusal = TrackUnavailable
		}
		each.offerWebVTT()
		return true, nil
	case fileFits:
		// A heavy start is no reason to re-encode a picture that holds the cap.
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
		if err := collection.QueueScan(ctx, service.Pool, each.copy.VersionID); err != nil {
			slog.Warn("a film's packets were not queued to be counted for its peak", "version", each.version.ID, "error", err)
		}
	}
	notSent(request, each)
	return false, nil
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
		return err
	}
	each.shown, each.webVTT, each.conversion = "", nil, nil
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

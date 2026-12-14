package playback

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"log/slog"
	"slices"
	"strings"

	"jellyscale/internal/collection"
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
// to: the first format the device declared over HLS that takes the sound's
// channels, in the order E-AC-3, AC-3, then AAC with six or more channels
// when the source and the declaration both have them. A codec is taken only
// when the device declared it with at least the channels it will be encoded
// with, which is the source's count capped at six: fewer keeps its count
// (no upmix), 7.1 is downmixed to 5.1. Nothing declared takes it, and the
// sound is stereo AAC, as it was.
func (device Device) convertedSound(sound collection.Track) (codec string, channels int, bitrate int64) {
	declared := device.Audio
	if device.HLS != nil && device.HLS.Audio != nil {
		declared = device.HLS.Audio
	}
	takes := func(want string, count int) bool {
		return slices.ContainsFunc(declared, func(each AudioCapability) bool {
			return strings.EqualFold(each.Codec, want) && each.MaxChannels >= count
		})
	}
	if sound.Channels < 1 {
		return "aac", convertedAudioChannels, convertedAudioBitrate
	}
	count := min(sound.Channels, 6)
	for _, each := range []string{"eac3", "ac3"} {
		if takes(each, count) {
			return each, count, convertedBitrate(count)
		}
	}
	if sound.Channels >= 6 && takes("aac", 6) {
		return "aac", 6, aacSurroundBitrate
	}
	return "aac", convertedAudioChannels, convertedAudioBitrate
}

// convertedBitrate is the rate for a declared E-AC-3 or AC-3 encoding: the
// 5.1 rate with six channels, stereo's with two, and between for fewer than
// six channels in between, all standard rates for both codecs.
func convertedBitrate(channels int) int64 {
	switch {
	case channels >= 6:
		return surroundBitrate
	case channels <= 2:
		return convertedAudioBitrate
	default:
		return aacSurroundBitrate
	}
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
	// fallback is the encode that goes on where the index proves wrong; nil for a codec with none.
	fallback *spec.Spec
	// reencoded says the picture is an encode, not the film's own; its layout is
	// the fixed grid over lengthMs.
	reencoded bool
	lengthMs  int64
	estimated bool
	picture   PictureSent
	cause     string // Why a measured length was not available, for the operator.
}

// converts says whether the version plays on the device with its picture as it
// is and the rest converted, and how. A version the player failed on, a copy
// whose own file failed, and a picture the engine can't copy never do.
func (service *Service) converts(ctx context.Context, device Device, version collection.Version, found collection.Copy, picks trackPicks) (*conversion, error) {
	picture := found.Reading.Picture
	if !slices.Contains(device.Delivery, "hls") || device.cannot(version.ID, "") || picture == nil {
		return nil, nil
	}
	shown := shownOverHLS(device, *picture)
	if shown == "" {
		return nil, nil
	}
	keyframes, end, err := collection.KeyframeIndex(ctx, service.Pool, version.ID)
	if err != nil || len(keyframes) == 0 {
		return nil, err
	}
	source := spec.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		RunTimeTicks: lengthOf(version) * ticksPerMs, Streams: found.Reading.Streams(), Keyframes: keyframes, VideoEnd: end}
	layout, cut := spec.CopyLayout(keyframes, end-keyframes[0])
	if !cut || !source.CanCopy() {
		return nil, nil
	}
	failure, err := transcode.CopyFailed(ctx, service.Pool, found.ID, found.Token)
	if err != nil {
		return nil, err
	}
	if failure != "" {
		slog.Warn("a film is not converted: converting it failed for the film's own reason; it is tried again when its file changes, or in a while",
			"version", version.ID, "why", failure)
		return nil, nil
	}
	sound, hasSound := picks.sound(version)
	encodeCodec, encodeChannels, encodeBitrate := "aac", convertedAudioChannels, int64(convertedAudioBitrate)
	if hasSound {
		encodeCodec, encodeChannels, encodeBitrate = device.convertedSound(sound)
	}
	params := spec.Params{SourceID: compact(found.ID), AudioIndex: source.DefaultAudio(), Copy: true,
		VideoBitrate: spec.Unlimited - encodeBitrate, AudioBitrate: encodeBitrate}
	if picks.audio.ID != "" {
		params.AudioIndex = picks.audioIndex
	}
	if hasSound && !device.cannot(version.ID, sound.ID) && device.playsOverHLS(sound) {
		params.AudioCodecs, params.MaxAudioChannels = []string{sound.Codec}, sound.Channels
	}
	made, err := spec.NewSpec(compact(version.ID), params, source)
	if err != nil {
		return nil, err
	}
	if stripsDolbyVision(*picture, shown) {
		made.StripDolbyVision = true
	}
	if hasSound && made.AudioCopy == "" {
		made.AudioEncode, made.AudioEncodeChannels = encodeCodec, encodeChannels
	}
	converted := &conversion{made: made, variant: spec.StreamInf(made, source), readingID: version.ID,
		digest: indexDigest(keyframes, end), streamStartMs: keyframes[0] / ticksPerMs, why: []string{},
		layout: layout, firstKeyframe: keyframes[0]}
	if made.StripDolbyVision {
		// The film's own range is not played as it is; the HDR10 base is.
		converted.why = append(converted.why, "range-not-played")
	}
	if codec := source.VideoCodec(); spec.CanRecode(codec) {
		fallback := made.Recoded(codec, source.ToneMap())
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
	converted.sound = SoundSent{Sent: "as-it-is", Codec: sound.Codec, Channels: sound.Channels, FilmCodec: sound.Codec, FilmChannels: sound.Channels}
	if made.AudioCopy == "" {
		converted.sound.Sent, converted.sound.Codec, converted.sound.Channels = "converted", encodeCodec, encodeChannels
		converted.why = append(converted.why, "sound-not-played")
	}
	if converted.sound.Channels < sound.Channels {
		converted.why = append(converted.why, "fewer-channels")
	}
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

// admit asks Making whether the conversion can start now, and says why not as
// the viewer is told it and as the operator's log tells it. The operator's log
// also says what Making found.
// fromMs, on the version's clock, is where the playback would start: a job
// already running there is joined, and any other needs room.
func (service *Service) admit(ctx context.Context, who Who, converted *conversion, fromMs int64) (Refusal, cause, error) {
	if service.Making == nil {
		slog.Error("a conversion was asked of a role that can't start one")
		return CannotConvertNow, noRoleConverts, nil
	}
	// No job of the device's other playbacks counts as about to free its room: each is a playback of its own.
	start := converted.layout.At(fromMs*ticksPerMs - converted.firstKeyframe)
	admission, err := service.Making.AdmitAt(ctx, converted.made, start, who.ProfileID, "")
	if err != nil {
		return "", cause{}, err
	}
	if admission.Reason == "" {
		if admission.How != "" {
			slog.Info("a conversion was admitted", "how", admission.How, "cost", admission.Cost, "capacities", admission.Capacities)
		}
		return "", cause{}, nil
	}
	why := admissionCause(admission.Reason)
	switch admission.Reason {
	case spec.NoWorkerWithFreeCores, spec.NoWorkerWithFreeMemory, spec.NoWorkerWithFreeScratch, spec.WorkersAtCopyBound:
		slog.Info("a conversion was refused: every worker is busy", "reason", admission.Reason, "cost", admission.Cost,
			"memory", admission.Memory, "scratch", admission.Scratch)
		return MachinesBusy, why, nil
	case spec.NoWorkerHoldsIt:
		// No worker could hold it alone, and no pair together for a shareable
		// re-encode, even with nothing else on them: waiting for room would not
		// help.
		slog.Warn("a conversion was refused: no machine is fast enough to make it as fast as it is watched",
			"reason", admission.Reason, "cost", admission.Cost, "machines", admission.Machines, "memory", admission.Memory, "scratch", admission.Scratch, "why", admission.Text)
		return MachinesTooSlow, why, nil
	case spec.StoreCannotKeepUp:
		slog.Warn("a conversion was refused: the made location could not keep up with its last playback",
			"reason", admission.Reason, "made_location", service.Making.SegmentsURI, "why", admission.Text)
		return CannotConvertNow, why, nil
	case spec.RememberedFailure:
		// Neither the film's own failure nor a worker's fault: Making remembers neither here.
		slog.Warn("a conversion was refused for a while: its last attempt failed, and neither the film nor a worker was found at fault",
			"reason", admission.Reason, "why", admission.Text)
		return CannotConvertNow, why, nil
	}
	slog.Warn("a conversion was refused: no worker can make it", "reason", admission.Reason, "why", admission.Text)
	return CannotConvertNow, why, nil
}

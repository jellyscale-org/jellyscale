package playback

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// reencodeTarget names the delivered picture kind a re-encode targets: 10-bit
// HEVC/AV1 HDR when the device declares one for an HDR film, or H.264 SDR.
type reencodeTarget struct {
	codec    string // "h264", "hevc", or "av1"
	shown    string // "sdr", "hdr10", or "hlg"
	transfer string // "" for SDR, spec.PQ or spec.HLG for HDR
}

// reencodeOption is one automatic re-encode choice with its cap box and fitted
// output size, ordered best-first for a device and film.
type reencodeOption struct {
	target    reencodeTarget
	boxWidth  int
	boxHeight int
	width     int
	height    int
}

var sdrTarget = reencodeTarget{codec: "h264", shown: "sdr"}

func (t reencodeTarget) hdr() bool { return t.shown != "sdr" && t.transfer != "" }

// hdrReencodeTarget returns the delivered HDR range ("hdr10" or "hlg") and
// transfer function for a film eligible for a 10-bit HDR live-grid re-encode.
// SDR, 10-bit BT.709 SDR, Dolby Vision with no base layer (profile 5 or
// compatibility 0), and Dolby Vision with an SDR base layer return false.
func hdrReencodeTarget(picture media.Picture) (shown, transfer string, ok bool) {
	if picture.HasNoBaseLayerDolbyVision() {
		return "", "", false
	}
	switch (spec.Source{Streams: []spec.Stream{picture.Stream()}}).ToneMap() {
	case spec.PQ:
		return "hdr10", spec.PQ, true
	case spec.HLG:
		return "hlg", spec.HLG, true
	}
	return "", "", false
}

// targetForRendition builds the reencodeTarget matching a chosen re-encoded
// rendition, returning false when the film does not support that HDR range.
func targetForRendition(chosen Rendition, picture media.Picture) (reencodeTarget, bool) {
	if chosen.Picture.Codec == "h264" && chosen.Picture.Shown == "sdr" {
		return sdrTarget, true
	}
	shown, transfer, ok := hdrReencodeTarget(picture)
	if !ok || chosen.Picture.Shown != shown || (chosen.Picture.Codec != "hevc" && chosen.Picture.Codec != "av1") {
		return reencodeTarget{}, false
	}
	return reencodeTarget{codec: chosen.Picture.Codec, shown: shown, transfer: transfer}, true
}

func reencodeProfileFor(codec string) string {
	switch codec {
	case "hevc":
		return "main-10"
	case "av1":
		return "main"
	default:
		return "high"
	}
}

func reencodeLevelFor(codec string, width, height int, frameRate float64) (int, bool) {
	bitrate := int64(width) * int64(height) * spec.BitsPerPixel(codec)
	switch codec {
	case "hevc":
		return spec.HEVCLevelFor(width, height, frameRate, bitrate)
	case "av1":
		return spec.AV1LevelFor(width, height, frameRate, bitrate)
	default:
		return spec.LevelFor(width, height, frameRate, bitrate)
	}
}

func reencodeKind(codec, shown string) string {
	if codec == "" || codec == "h264" || shown == "sdr" {
		return "h264:sdr"
	}
	return codec + ":" + shown
}

func reencodeKindFromSpec(videoCodec, hdr string) string {
	if videoCodec == "" {
		return "h264:sdr"
	}
	switch hdr {
	case spec.PQ:
		return videoCodec + ":hdr10"
	case spec.HLG:
		return videoCodec + ":hlg"
	}
	return "h264:sdr"
}

// reencodeFailures records which re-encode picture kinds are withheld for one
// device and version.
type reencodeFailures struct {
	failed      map[string]bool
	withholdHDR bool
}

// withholds reports whether a re-encode of (codec, shown) is withheld. When
// >7 days have passed and no playback record exists for a bare "re-encoded"
// report, HDR keeps are withheld while permitting one bounded compatible SDR
// fallback on HDR-capable devices; on SDR-only devices or SDR films (no HDR
// keeps), SDR is withheld as before.
func (f reencodeFailures) withholds(codec, shown string, hasHDR bool) bool {
	if f.failed[reencodeKind(codec, shown)] {
		return true
	}
	if f.withholdHDR {
		return shown != "sdr" || !hasHDR
	}
	return false
}

func defaultReencodeFailures(device Device, versionID string) reencodeFailures {
	if device.failedOnReencode(versionID) {
		return reencodeFailures{withholdHDR: true}
	}
	return reencodeFailures{}
}

// hdrStepBoxes are the sustainable HDR step-down boxes below 4K, tried in
// automatic Play when no worker can hold the larger HDR size even empty.
var hdrStepBoxes = []spec.Box{{Width: 2560, Height: 1440}, {Width: 1920, Height: 1080}}

// sdrStepBoxes is the sustainable software step-down box below 1080p for a 4K
// HDR source when no worker can hold the 1080p SDR tone map even empty.
// Downscale runs before zscale/tonemap/x264, saving ~32% CPU on pinned FFmpeg
// 9.1 (2.16 -> 1.46 cores on a synthetic clip; priced conservatively at 2.8 vs
// 3.6 on a hard film). Never used as a machines-busy overload rung.
var sdrStepBoxes = []spec.Box{{Width: 1280, Height: 720}}

// automaticReencodeOptions orders the automatic re-encode choices for picture
// on device under maxBitrate (0 for uncapped) and failures: 10-bit HDR keeps
// from largest sustainable box down (4K -> 1440p -> 1080p, preferring AV1
// before HEVC on equal pixel area), then H.264 SDR. Under a data cap, HDR uses
// its 4 bits/pixel/sec ceiling and SDR uses 6 bits/pixel/sec.
func automaticReencodeOptions(device Device, picture media.Picture, maxBitrate int64, failures reencodeFailures) []reencodeOption {
	if picture.HasNoBaseLayerDolbyVision() {
		return nil
	}
	hasHDR := device.hasHDRReencode(picture)
	var options []reencodeOption
	if shown, transfer, ok := hdrReencodeTarget(picture); ok {
		for _, codec := range spec.HDRCodecs() {
			if failures.withholds(codec, shown, hasHDR) {
				continue
			}
			capW, capH := 0, 0
			if maxBitrate > 0 {
				var fitsCap bool
				capW, capH, fitsCap = spec.CapBoxFor(codec, maxBitrate, convertedAudioBitrate)
				if !fitsCap {
					continue
				}
			}
			target := reencodeTarget{codec: codec, shown: shown, transfer: transfer}
			seen := map[[2]int]bool{}
			add := func(limW, limH int) (int, int, bool) {
				width, height, _, fits := device.reencodeFrameFor(picture, limW, limH, codec, shown)
				if !fits {
					return 0, 0, false
				}
				if maxBitrate > 0 && !spec.CapHolds(maxBitrate, int64(width)*int64(height)*spec.BitsPerPixel(codec)+convertedAudioBitrate) {
					return 0, 0, false
				}
				key := [2]int{width, height}
				if seen[key] {
					return width, height, true
				}
				seen[key] = true
				options = append(options, reencodeOption{
					target:    target,
					boxWidth:  limW,
					boxHeight: limH,
					width:     width,
					height:    height,
				})
				return width, height, true
			}
			topW, topH, ok := add(capW, capH)
			if !ok {
				continue
			}
			steps := hdrStepBoxes
			switch {
			case device.bounded():
				steps = spec.BoxesFor(codec)
			case topW <= spec.MaxWidth && topH <= spec.MaxHeight:
				steps = nil
			}
			for _, step := range steps {
				add(tighter(capW, step.Width), tighter(capH, step.Height))
			}
		}
		slices.SortStableFunc(options, func(left, right reencodeOption) int {
			return cmp.Compare(right.width*right.height, left.width*left.height)
		})
	}
	if !failures.withholds("h264", "sdr", hasHDR) {
		capW, capH := 0, 0
		fitsCap := true
		if maxBitrate > 0 {
			capW, capH, fitsCap = spec.CapBox(maxBitrate, convertedAudioBitrate)
		}
		if fitsCap {
			if width, height, _, fits := device.reencodeFrameFor(picture, capW, capH, "h264", "sdr"); fits {
				options = append(options, reencodeOption{
					target:    sdrTarget,
					boxWidth:  capW,
					boxHeight: capH,
					width:     width,
					height:    height,
				})
				steps := sdrStepBoxes
				_, _, isHDR := hdrReencodeTarget(picture)
				switch {
				case device.bounded():
					steps = spec.BoxesFor("h264")
				case !isHDR || picture.Height <= 1088 || width <= 1280 && height <= 720:
					steps = nil
				}
				seen := map[[2]int]bool{{width, height}: true}
				for _, step := range steps {
					limW, limH := tighter(capW, step.Width), tighter(capH, step.Height)
					sw, sh, _, ok := device.reencodeFrameFor(picture, limW, limH, "h264", "sdr")
					if ok && !seen[[2]int{sw, sh}] &&
						(maxBitrate == 0 || spec.CapHolds(maxBitrate, int64(sw)*int64(sh)*spec.BitsPerPixel("h264")+convertedAudioBitrate)) {
						options = append(options, reencodeOption{
							target:    sdrTarget,
							boxWidth:  limW,
							boxHeight: limH,
							width:     sw,
							height:    sh,
						})
						seen[[2]int{sw, sh}] = true
					}
				}
			}
		}
	}
	if device.bounded() {
		// Largest first; HDR, listed before SDR, stays ahead at one size.
		slices.SortStableFunc(options, func(left, right reencodeOption) int {
			return cmp.Compare(right.width*right.height, left.width*left.height)
		})
	}
	return options
}

// reencodeAutomatic picks the highest-ranked automatic re-encode for version
// and returns the remaining fallback options to try only if admission refuses
// with MachinesTooSlow (NoWorkerHoldsIt && !Joining). A ready copy of a 4K film
// goes before any live conversion, including one to HDR.
func (service *Service) reencodeAutomatic(ctx context.Context, who Who, device Device, version collection.Version, found collection.Copy, picks trackPicks, maxBitrate int64) (*conversion, []reencodeOption, error) {
	// A title of a list is first judged with no re-encode weighed.
	if _, listed := ctx.Value(asListedKey{}).(map[string]string); listed {
		return nil, nil, nil
	}
	// The gate the plan lists, asked before the failures are read from the database.
	if device.reencodeFact(version, found) != "" {
		return nil, nil, nil
	}
	failures, err := service.reencodeFailuresFor(ctx, who.DeviceID, device, version.ID)
	if err != nil {
		return nil, nil, err
	}
	options := automaticReencodeOptions(device, *found.Reading.Picture, maxBitrate, failures)
	if len(options) == 0 {
		return nil, nil, nil
	}
	converted, err := service.reencodesWithFailures(ctx, device, version, found, picks,
		options[0].boxWidth, options[0].boxHeight, maxBitrate, false, options[0].target, failures, "")
	if err != nil || converted == nil {
		return nil, nil, err
	}
	// With no ready rendition for the top option, another is reused rather than
	// converting live: an equal-pixel-area HDR codec peer's (e.g. ready 4K HEVC
	// when AV1 ties at 4K); under a size limit, where the top option is often
	// smaller than a ready copy that fits too, any option a copy is prepared at;
	// and any of a 4K film's, which the server is not expected to convert while
	// someone waits.
	topHDR, topArea := options[0].target.hdr(), options[0].width*options[0].height
	uhd := found.Reading.Picture.UltraHD()
	for i := 1; i < len(options) && !converted.prepared; i++ {
		peer := topHDR && options[i].target.hdr() && options[i].width*options[i].height == topArea
		if !peer && !uhd && !(device.bounded() && atPreparedSize(*found.Reading.Picture, options[i])) {
			continue
		}
		alt, err := service.reencodesWithFailures(ctx, device, version, found, picks,
			options[i].boxWidth, options[i].boxHeight, maxBitrate, false, options[i].target, failures, "")
		if err != nil {
			return nil, nil, err
		}
		if alt != nil && alt.prepared {
			why := "ready-copy"
			if peer {
				why = "prepared-peer-ready"
			}
			for _, ahead := range options[:i] {
				passedOver(ctx, version.ID, liveWay(ahead.target.codec, ahead.target.shown, ahead.width, ahead.height), why)
			}
			return alt, slices.Concat(options[:i], options[i+1:]), nil
		}
	}
	return converted, options[1:], nil
}

// reencodes decides whether a version plays with its picture re-encoded to one
// this device shows, and how. It is the third step, tried when neither the file
// as it is nor its picture as it is plays. It is offered only to a device that
// takes HLS, on a film whose range can be mapped or kept, whose re-encode has
// not failed for the film's own reason at this revision, and which this device
// has not already failed on for target's picture kind.
//
// boxWidth×boxHeight is the box the picture fits in: 0×0 for the device's own
// largest box, a chosen rendition's box when one was picked, or the cap's box.
// maxBitrate is the viewer's cap, 0 when none is set: its sound is converted to
// a known rate, and a prepared rendition is selected only where the cap holds
// it. chosen says the viewer asked for an explicit re-encoded rendition.
func (service *Service) reencodes(ctx context.Context, who Who, device Device, version collection.Version, found collection.Copy, picks trackPicks, boxWidth, boxHeight int, maxBitrate int64, chosen bool, target reencodeTarget) (*conversion, error) {
	picture := found.Reading.Picture
	if picture == nil || !slices.Contains(device.Delivery, "hls") || picture.HasNoBaseLayerDolbyVision() {
		return nil, nil
	}
	failures, err := service.reencodeFailuresFor(ctx, who.DeviceID, device, version.ID)
	if err != nil {
		return nil, err
	}
	return service.reencodesWithFailures(ctx, device, version, found, picks, boxWidth, boxHeight, maxBitrate, chosen, target, failures, "")
}

func (service *Service) reencodesWithFailures(ctx context.Context, device Device, version collection.Version, found collection.Copy, picks trackPicks, boxWidth, boxHeight int, maxBitrate int64, chosen bool, target reencodeTarget, failures reencodeFailures, hdrFallback Refusal) (*conversion, error) {
	capped := maxBitrate > 0
	picture := found.Reading.Picture
	if picture == nil || !slices.Contains(device.Delivery, "hls") {
		return nil, nil
	}
	if picture.HasNoBaseLayerDolbyVision() {
		// Dolby Vision without a picture of its own beneath it, which the
		// carried-over filters can't map: never re-encoded in the wrong colours.
		return nil, nil
	}
	if failures.withholds(target.codec, target.shown, device.hasHDRReencode(*picture)) {
		return nil, nil
	}
	if why, err := transcode.CopyFailed(ctx, service.Pool, found.ID, found.Token); err != nil || why != "" {
		if why != "" {
			slog.Warn("a film is not re-encoded: converting it failed for the film's own reason; it is tried again when its file changes, or in a while",
				"version", version.ID, "why", why)
			passedOver(ctx, version.ID, "live", "failed-before")
		}
		return nil, err
	}
	if why, err := transcode.ConversionFailed(ctx, service.Pool, found.ID, found.Token); err != nil || why != "" {
		if why != "" {
			slog.Warn("a film is not re-encoded: it kept stalling at one place; it is tried again when its file changes",
				"version", version.ID, "why", why)
			passedOver(ctx, version.ID, "live", "stalled-before")
		}
		return nil, err
	}
	width, height, level, ok := device.reencodeFrameFor(*picture, boxWidth, boxHeight, target.codec, target.shown)
	if !ok {
		// No entry of this device takes the output, so the third step is not
		// offered; the as-it-is fact says why the picture can't be sent.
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
	if target.hdr() {
		made = made.FramedHDR(width, height, level, picture.Codec, target.codec, target.transfer)
	} else {
		made = made.Framed(width, height, level, picture.Codec)
	}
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
		if ownWidth, ownHeight, ownLevel, ok := device.reencodeFrameFor(*picture, 0, 0, target.codec, target.shown); ok && (ownWidth != width || ownHeight != height) {
			own := made
			own.VideoBitrate = spec.Unlimited - convertedAudioBitrate
			if target.hdr() {
				own = own.FramedHDR(ownWidth, ownHeight, ownLevel, picture.Codec, target.codec, target.transfer)
			} else {
				own = own.Framed(ownWidth, ownHeight, ownLevel, picture.Codec)
			}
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
	// Save the CPU libx264 spec before optionally switching live H.264 encode
	// to a qualified GPU worker so admission can fall back cleanly without ever
	// mixing encoders inside one rendition.
	cpuMade := made
	var gpuChoices []transcode.GPUEncodeChoice
	var gpuChoice transcode.GPUEncodeChoice
	if !prepared && !target.hdr() && made.Subtitle == nil && !picture.Interlaced && made.ToneMap != spec.HLG && service.Making != nil {
		gpuChoices, err = service.Making.SelectGPUEncodeCandidates(ctx, transcode.GPUEncodeRequest{
			Version:     spec.OutputVersion,
			ToneMap:     made.ToneMap != "",
			Capped:      capped,
			Decode:      made.GPUDecode,
			SourceCodec: made.SourceCodec,
			Height:      max(made.SourceHeight, made.Height),
			FrameRate:   spec.FrameRateOf(picture.Stream()),
		})
		if err != nil {
			return nil, err
		}
		if len(gpuChoices) > 0 {
			gpuChoice = gpuChoices[0]
			made.Encoder = gpuChoice.Encoder
			made.EncodeEntrypoint = gpuChoice.Entrypoint
			made.EncodeRC = gpuChoice.RCMode
			made.GPUVPPScale = gpuChoice.VPPScale
			made.GPUToneMap = gpuChoice.VPPToneMap
		}
	}
	preparedVideo := option.separateVideo
	if prepared && !preparedVideo {
		// The whole legacy combined prepared rendition carries the selected track
		// (the explicit pick, else the original track when known, else the default),
		// as stereo AAC: copied if already that and converted otherwise. Report that
		// track and its actual sound rather than a compatibility track soundToSend
		// may have picked. A separate video-only prepared rendition preserves the
		// device's chosen audio track and codec; an on-demand candidate derives its
		// own sound below, leaving the live fallback's sound untouched.
		sound, _, hasSound = selectedAudio(version, found, picks, source.DefaultAudio())
	}
	demandPrepared := option.offered
	onDemand := offerOnDemandPrepared(option.offered, gpuChoice.Encoder)
	converted := &conversion{made: made, variant: spec.StreamInf(made, source), readingID: version.ID,
		streamStartMs: start / ticksPerMs, reencoded: true,
		boundedFallback: !target.hdr() && failures.withholdHDR && device.hasHDRReencode(*picture),
		lengthMs:        made.LengthMs, estimated: estimated,
		layout: spec.EncodedLayout(lengthTicks), firstKeyframe: start, why: []string{}, soundID: sound.ID,
		prepared: prepared, preparedVideo: preparedVideo && prepared, preparedHash: option.preparedHash,
		demandPrepared: demandPrepared,
		picture: PictureSent{Codec: target.codec, Width: width, Height: height, HDR: picture.HDR(), Shown: target.shown,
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
	if device.shrinks(*picture, maxBitrate, target, width, height) ||
		device.keepsOwnOut(version, found, measured, maxBitrate) {
		converted.why = append(converted.why, pictureLimit)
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
		if hdrFallback != "" {
			converted.why = append(converted.why, string(hdrFallback))
		}
	}
	capBoxHeight := 0
	if capped {
		capBoxHeight = boxHeight
	}
	slog.Info("a film plays re-encoded", "version", version.ID, "width", width, "height", height,
		"level", level, "box_height", boxHeight, "cap_box_height", capBoxHeight,
		"estimated_length", estimated, "length_cause", converted.cause, "why", converted.why,
		"prepared", prepared, "on_demand", onDemand)
	pictureWhy := slices.Clone(converted.why)
	if !hasSound {
		converted.sound = SoundSent{Sent: "as-it-is"}
	} else {
		soundPrepared := prepared && !preparedVideo
		converted.sound = soundSentOf(sound, made.AudioCopy, "aac", convertedAudioChannels)
		converted.why = soundWhy(converted.why, choice.silent, sound, made.AudioCopy, converted.sound, capWidth, soundPrepared, device, version)
	}
	if onDemand {
		// Play makes the prepared spec itself while the viewer watches when no
		// qualified GPU encoder can serve the live H.264 stream (so an active
		// viewer is never promoted onto a slower CPU prepared encode while a
		// GPU can run live). For a separate-audio client on 1080p SDR,
		// candidate.made keeps its audio fields (Prepared = false) while
		// preparedVideo = true lets planSeparateAudio derive the Prepared
		// video-only spec and keep combined fallback playable if separate
		// admission refuses. For legacy combined prepared specs, plan and
		// answer report the combined spec and stereo AAC.
		candidate := *converted
		candidate.prepared = false
		candidate.preparedVideo = option.separateVideo
		candidate.onDemand = nil
		if option.separateVideo {
			candidate.made = option.onDemand
			candidate.made.Prepared = false
			candidate.variant = spec.StreamInf(candidate.made, source)
		} else {
			candidate.made = option.onDemand
			candidate.variant = spec.StreamInf(option.onDemand, source)
			candidate.why = slices.Clone(pictureWhy)
			candidate.sound, candidate.soundID = SoundSent{Sent: "as-it-is"}, ""
			if selectedSound, _, has := selectedAudio(version, found, picks, source.DefaultAudio()); has {
				candidate.sound = soundSentOf(selectedSound, option.onDemand.AudioCopy, "aac", convertedAudioChannels)
				candidate.soundID = selectedSound.ID
				candidate.why = soundWhy(candidate.why, choice.silent, selectedSound, option.onDemand.AudioCopy, candidate.sound, capWidth, true, device, version)
			}
		}
		converted.onDemand = &candidate
	}
	if len(converted.why) == 0 {
		converted.why = []string{"picture-not-kept"}
	}
	if converted.onDemand != nil && len(converted.onDemand.why) == 0 {
		converted.onDemand.why = []string{"picture-not-kept"}
	}
	if gpuChoice.Encoder != "" {
		cpuFallback := *converted
		cpuFallback.made = cpuMade
		cpuFallback.variant = spec.StreamInf(cpuMade, source)
		cpuFallback.onDemand = nil
		cpuFallback.gpuFallbacks = nil
		cpuFallback.cpuFallback = nil
		converted.cpuFallback = &cpuFallback
		for _, alt := range gpuChoices[1:] {
			altMade := cpuMade
			altMade.Encoder = alt.Encoder
			altMade.EncodeEntrypoint = alt.Entrypoint
			altMade.EncodeRC = alt.RCMode
			altMade.GPUVPPScale = alt.VPPScale
			altMade.GPUToneMap = alt.VPPToneMap
			altConv := *converted
			altConv.made = altMade
			altConv.variant = spec.StreamInf(altMade, source)
			altConv.onDemand = nil
			altConv.gpuFallbacks = nil
			altConv.cpuFallback = &cpuFallback
			converted.gpuFallbacks = append(converted.gpuFallbacks, &altConv)
		}
	}
	return converted, nil
}

// streamCannotCarrySound says the sound was converted because the HLS/fMP4
// stream format cannot carry it as it is, even though the device declared
// support for that format.
const streamCannotCarrySound = "stream-cannot-carry-sound"

// cannotCarryInStream reports whether the HLS/fMP4 engine has no playlist
// codec string for codec regardless of profile (such as TrueHD, DTS, ALAC, or
// PCM). AAC depends on profile and is excluded so omitting AAC from
// device.hls.audio still counts as undeclared.
func cannotCarryInStream(codec string) bool {
	return codec != "" && codec != "aac" && spec.AudioCodecString(spec.Stream{Codec: codec}) == ""
}

// soundWhy is the sound part of a conversion's why: first, that the app reported the sound as one that did not
// start, the cause of the rest; then why the sound was converted (sound-not-played when the device does not declare
// it or reported it in cannotPlay, or stream-cannot-carry-sound when the device declared it and HLS/fMP4 cannot carry
// it as it is); and fewer channels than the film carried. silent is the live conversion's: the app reported the track
// it sends or the one it passed over. A prepared rendition is not said to have unplayed or stream-blocked sound
// merely for being converted: its stereo AAC is what the selected device asked for.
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
		supported := device.playsOverHLS(sound) || (device.playsAudio(sound) && cannotCarryInStream(sound.Codec))
		switch {
		case device.cannot(version.ID, sound.ID) || !supported:
			why = append(why, "sound-not-played")
		case capWidth == 0 && !prepared:
			why = append(why, streamCannotCarrySound)
		}
	}
	if sent.Channels < sound.Channels {
		why = append(why, "fewer-channels")
	}
	return why
}

// offerOnDemandPrepared reports whether Play should offer an unready CPU
// prepared rendition on demand ahead of the live conversion. When a qualified
// GPU worker can encode the live H.264 stream, Play serves the live GPU path
// instead and leaves CPU preparation to idle background passes.
func offerOnDemandPrepared(offered bool, gpuEncoder string) bool {
	return offered && gpuEncoder == ""
}

// preparedOption is how a version's prepared rendition plays: a whole current one selected, an eligible but unready
// one Play makes on demand while the viewer watches, or neither.
type preparedOption struct {
	whole         bool
	separateVideo bool // whole or on-demand video-only 1080p SDR rendition paired with separate audio
	onDemand      spec.Spec
	offered       bool
	preparedHash  string
}

// separatePreparedEligible reports whether device's planned sound for version
// can pair with a prepared separate video-only 1080p SDR rendition.
func separatePreparedEligible(device Device, version collection.Version, found collection.Copy, picks trackPicks, maxBitrate int64) (soundBitrate int64, ok bool) {
	if maxBitrate > 0 {
		if !device.playsOverHLS(collection.Track{Codec: "aac", Channels: convertedAudioChannels}) {
			return 0, false
		}
		return convertedAudioBitrate, true
	}
	choice := device.soundToSend(version, found, picks, (spec.Source{Streams: found.Reading.Streams()}).DefaultAudio(), 0)
	if choice.track.ID == "" {
		return 0, true
	}
	codec := choice.encodeCodec
	if choice.copied {
		codec = choice.track.Codec
	}
	if !isSupportedSeparateAudioCodec(codec) {
		return 0, false
	}
	if !choice.copied && !device.playsOverHLS(collection.Track{Codec: codec, Channels: choice.encodeChannels}) {
		return 0, false
	}
	return choice.encodeBitrate, true
}

func (service *Service) checkPreparedWhole(ctx context.Context, hash string) (bool, error) {
	if isDryRun(ctx) || service.Making == nil || service.Making.Segments == nil {
		return transcode.PreparedWhole(ctx, service.Pool, hash)
	}
	return service.Making.CheckPrepared(ctx, hash)
}

// prepared puts the version's prepared rendition in place of the re-encode made, when the picture, source and
// subtitle match, and the data cap, if one is set, holds the rendition's rate. For separate-audio clients on 1080p SDR,
// it prefers the shared separate video-only rendition (reusing it across audio tracks and codecs without forcing stereo
// AAC), falling back to an existing whole combined rendition so legacy combined files keep playing and expire naturally.
// For combined-only clients (and 4k-hdr), it checks the combined prepared rendition directly.
// preparedVideoMatches reports whether made matches the CPU-encoded separate
// video-only prepared rendition spec.
func preparedVideoMatches(made, videoRend spec.Spec) bool {
	asked := made
	asked.Prepared = true
	// Prepared renditions remain CPU-encoded so live GPU encoder selection
	// always reuses the single prepared copy instead of duplicating across
	// encoder families.
	asked.Encoder, asked.EncodeEntrypoint, asked.EncodeRC = "", "", ""
	asked.GPUVPPScale, asked.GPUToneMap = false, false
	asked.AudioIndex = -1
	asked.AudioBitrate = 0
	asked.AudioCopy = ""
	asked.AudioEncode = ""
	asked.AudioEncodeChannels = 0
	return asked.Hash() == videoRend.Hash()
}

// preparedCombinedMatches reports whether made matches the CPU-encoded combined
// prepared rendition spec once rendition's audio fields are applied.
func preparedCombinedMatches(made, rendition spec.Spec) bool {
	asked := made
	asked.Prepared = true
	// Prepared renditions remain CPU-encoded so live GPU encoder selection
	// always reuses the single prepared copy instead of duplicating across
	// encoder families.
	asked.Encoder, asked.EncodeEntrypoint, asked.EncodeRC = "", "", ""
	asked.GPUVPPScale, asked.GPUToneMap = false, false
	asked.AudioIndex = rendition.AudioIndex
	asked.AudioCopy = rendition.AudioCopy
	asked.AudioBitrate = rendition.AudioBitrate
	asked.AudioEncode = rendition.AudioEncode
	asked.AudioEncodeChannels = rendition.AudioEncodeChannels
	return asked.Hash() == rendition.Hash()
}

func (service *Service) prepared(ctx context.Context, device Device, version collection.Version, found collection.Copy, picks trackPicks, made *spec.Spec, lengthTicks int64, measured bool, maxBitrate int64) (preparedOption, error) {
	var option preparedOption
	isHDR := made.HDRReencode()
	selectedTrack, selectedIndex, hasSelected := selectedAudio(version, found, picks, -1)
	silent := (spec.Source{Streams: found.Reading.Streams()}).DefaultAudio() < 0

	// Prefer the shared separate video-only 1080p SDR rendition for clients
	// that support separate audio so one video serves every audio track, and
	// for silent films (no audio tracks) so both separate-audio and
	// combined-only clients reuse the single prepared rendition directly.
	var sepVideo spec.Spec
	sepEligible := false
	if !isHDR && silent && !hasSelected && selectedIndex < 0 {
		if videoRend, ok := transcode.PreparedVideoSpec(version.ID, found, lengthTicks, measured); ok {
			capOK := maxBitrate == 0 || spec.CapHolds(maxBitrate, videoRend.VideoBitrate)
			if capOK && preparedVideoMatches(*made, videoRend) {
				sepVideo = videoRend
				sepEligible = true
				option.preparedHash = videoRend.Hash()
				whole, err := service.checkPreparedWhole(ctx, videoRend.Hash())
				if err != nil {
					return option, err
				}
				if whole {
					*made = videoRend
					option.whole = true
					option.separateVideo = false
					return option, nil
				}
			}
		}
	} else if device.SeparateAudio() && !isHDR && hasSelected {
		if videoRend, ok := transcode.PreparedVideoSpec(version.ID, found, lengthTicks, measured); ok {
			if soundBitrate, soundOK := separatePreparedEligible(device, version, found, picks, maxBitrate); soundOK {
				capOK := maxBitrate == 0 || spec.CapHolds(maxBitrate, videoRend.VideoBitrate+soundBitrate)
				if capOK && preparedVideoMatches(*made, videoRend) {
					sepVideo = videoRend
					sepEligible = true
					option.preparedHash = videoRend.Hash()
					whole, err := service.checkPreparedWhole(ctx, videoRend.Hash())
					if err != nil {
						return option, err
					}
					if whole {
						option.whole = true
						option.separateVideo = true
						return option, nil
					}
				}
			}
		}
	}

	var rendition spec.Spec
	var ok bool
	switch {
	case isHDR && selectedIndex >= 0:
		rendition, ok = transcode.PreparedHDRSpecForAudio(version.ID, found, lengthTicks, measured, selectedIndex, made.VideoCodec)
		if ok && rendition.AudioIndex != selectedIndex {
			ok = false
		}
	case isHDR:
		rendition, ok = transcode.PreparedHDRSpec(version.ID, found, lengthTicks, measured, made.VideoCodec)
	case selectedIndex >= 0:
		rendition, ok = transcode.PreparedSpecForAudio(version.ID, found, lengthTicks, measured, selectedIndex)
		if ok && rendition.AudioIndex != selectedIndex {
			ok = false
		}
	default:
		rendition, ok = transcode.PreparedSpec(version.ID, found, lengthTicks, measured)
	}
	if ok {
		if rendition.AudioIndex >= 0 {
			if !device.playsOverHLS(collection.Track{Codec: "aac", Channels: convertedAudioChannels}) {
				ok = false
			} else if hasSelected && rendition.AudioCopy != "" && device.cannot(version.ID, selectedTrack.ID) {
				ok = false
			}
		}
		if ok && maxBitrate > 0 && !spec.CapHolds(maxBitrate, rendition.VideoBitrate+rendition.SoundBitrate()) {
			ok = false
		}
	}
	if ok && !preparedCombinedMatches(*made, rendition) {
		ok = false
	}
	if ok {
		if !sepEligible {
			option.preparedHash = rendition.Hash()
		}
		whole, err := service.checkPreparedWhole(ctx, rendition.Hash())
		if err != nil {
			return option, err
		}
		if whole {
			*made = rendition
			option.whole = true
			option.preparedHash = rendition.Hash()
			return option, nil
		}
	}
	optedIn := service.Prepare
	if isHDR {
		optedIn = service.PrepareHDR
	}
	if !slices.Contains(optedIn, found.Location) {
		return option, nil
	}
	// When no whole rendition exists yet, separate-audio clients on 1080p SDR
	// create the shared separate video-only rendition on demand instead of a
	// combined video+audio file.
	if sepEligible && hasSelected {
		option.onDemand = *made
		option.separateVideo = true
		option.offered = true
		option.preparedHash = sepVideo.Hash()
		return option, nil
	}
	if sepEligible && silent && !hasSelected && selectedIndex < 0 {
		option.onDemand = sepVideo
		option.separateVideo = false
		option.offered = true
		option.preparedHash = sepVideo.Hash()
		return option, nil
	}
	if !ok {
		return option, nil
	}
	option.onDemand, option.offered = rendition, true
	return option, nil
}

// reencodeFailuresFor attributes bare "re-encoded" reports and version-level
// cannotPlay history rules per picture kind from this device's 7-day playbacks
// of versionID. It queries Postgres only when the device statement reports a
// version-level failure for versionID.
func (service *Service) reencodeFailuresFor(ctx context.Context, deviceID string, device Device, versionID string) (failures reencodeFailures, _ error) {
	defer func() { failuresSeen(ctx, versionID, failures) }()
	failedReencode := device.failedOnReencode(versionID)
	versionCannot := device.cannot(versionID, "")
	if !failedReencode && !versionCannot {
		return reencodeFailures{}, nil
	}
	if service.Pool == nil || deviceID == "" {
		return defaultReencodeFailures(device, versionID), nil
	}
	activeStream := `COALESCE(NULLIF(plan->>'activeStream', ''), CASE WHEN COALESCE(plan->>'separateAudio', 'false') = 'true' THEN 'v' ELSE 'p' END)`
	rows, err := service.Pool.Query(ctx, `SELECT COALESCE(plan->>'reencoded', 'false') = 'true',
			COALESCE(plan->'streams'->`+activeStream+`->'spec'->>'VideoCodec', ''),
			COALESCE(plan->'streams'->`+activeStream+`->'spec'->>'HDR', ''),
			COALESCE(reported_position_ms, position_ms, file_start_ms) > COALESCE((plan->>'startMs')::bigint, 0) + 10000,
			COALESCE(plan->>'boundedFallback', 'false') = 'true'
		FROM playbacks
		WHERE device_id = $1::uuid AND version_id = $2::uuid
			AND started_at > now() - interval '7 days'
		ORDER BY started_at DESC, id DESC`, deviceID, versionID)
	if err != nil {
		return reencodeFailures{}, err
	}
	defer rows.Close()

	latestProgressed := map[string]bool{}
	anyReencodeRow := false
	anyUnprogressed := false
	latestBoundedFallback := false
	for rows.Next() {
		var reencoded, progressed, boundedFallback bool
		var videoCodec, hdr string
		if err := rows.Scan(&reencoded, &videoCodec, &hdr, &progressed, &boundedFallback); err != nil {
			return reencodeFailures{}, err
		}
		if !reencoded {
			// Under a bare version-level cannotPlay (no picture="re-encoded"),
			// a newer non-re-encode playback supersedes older unprogressed
			// re-encode rows, matching main's latest-playback rule.
			if !failedReencode {
				break
			}
			continue
		}
		if !anyReencodeRow {
			latestBoundedFallback = boundedFallback
		}
		anyReencodeRow = true
		kind := reencodeKindFromSpec(videoCodec, hdr)
		if _, seen := latestProgressed[kind]; !seen {
			latestProgressed[kind] = progressed
			if !progressed {
				anyUnprogressed = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return reencodeFailures{}, err
	}
	if failedReencode && !anyReencodeRow {
		return reencodeFailures{withholdHDR: true}, nil
	}
	if failedReencode && latestBoundedFallback {
		// Once the one bounded SDR fallback was tried under an expired bare
		// "re-encoded" report, withhold both HDR and SDR so failing the
		// fallback never re-offers HDR or retries SDR. Reading only the newest
		// re-encode row keeps the marker from sticking after a later normal
		// playback succeeds.
		failures.withholdHDR = true
		failures.failed = map[string]bool{reencodeKind("h264", "sdr"): true}
	}
	for kind, progressed := range latestProgressed {
		// A kind whose latest playback never progressed past 10 s is withheld.
		// When the app explicitly sent picture="re-encoded" and every recorded
		// kind progressed past 10 s, attribute the report to every sent kind so
		// failed kinds never alternate.
		if !progressed || (failedReencode && !anyUnprogressed) {
			if failures.failed == nil {
				failures.failed = map[string]bool{}
			}
			failures.failed[kind] = true
		}
	}
	return failures, nil
}

// reencodeFrameFor is the largest output any of the device's HLS entries for
// (codec, shown) takes inside capWidth×capHeight (0 means no extra cap). ok is
// false when no entry takes one (using ok avoids conflating AV1 level 2.0's
// seq_level_idx 0 with "none").
func (device Device) reencodeFrameFor(picture media.Picture, capWidth, capHeight int, codec, shown string) (width, height, level int, ok bool) {
	profile := reencodeProfileFor(codec)
	frameRate := spec.FrameRateOf(picture.Stream())
	for _, video := range device.videoOverHLS() {
		if video.Codec != codec || !slices.Contains(video.Profiles, profile) || !slices.Contains(video.Ranges, shown) {
			continue
		}
		if video.MaxFrameRate > 0 && frameRate > video.MaxFrameRate+frameRateSlack {
			continue
		}
		limW, limH := tighter(video.MaxWidth, capWidth), tighter(video.MaxHeight, capHeight)
		limW, limH = tighter(limW, device.within.Width), tighter(limH, device.within.Height)
		fitWidth, fitHeight, foundLevel, fits := fitReencodeLevel(picture, codec, frameRate, limW, limH, video.MaxLevel)
		// A fit is never under 2×2, which a smaller box can't hold.
		if !fits || !device.holds(fitWidth, fitHeight) {
			continue
		}
		if !ok || fitWidth*fitHeight > width*height {
			width, height, level, ok = fitWidth, fitHeight, foundLevel, true
		}
	}
	return width, height, level, ok
}

// fitReencodeLevel fits picture into maxWidth×maxHeight at a level at most
// maxLevel (0 for none). When the largest box does not fit, whether maxLevel
// rejects it or no engine level holds it at this frame rate, it steps down
// through smaller engine boxes for codec so automatic selection matches the
// sizes the menu lists.
func fitReencodeLevel(picture media.Picture, codec string, frameRate float64, maxWidth, maxHeight, maxLevel int) (width, height, level int, ok bool) {
	try := func(limW, limH int) (int, int, int, bool) {
		w, h := spec.FittedFor(codec, picture.Width, picture.Height, picture.SampleAspectRatio, limW, limH)
		if w < 2 || h < 2 {
			return 0, 0, 0, false
		}
		lvl, fits := reencodeLevelFor(codec, w, h, frameRate)
		if !fits || (maxLevel > 0 && lvl > maxLevel) {
			return 0, 0, 0, false
		}
		return w, h, lvl, true
	}
	if w, h, lvl, fits := try(maxWidth, maxHeight); fits {
		return w, h, lvl, true
	}
	for _, box := range spec.BoxesFor(codec) {
		if (maxWidth > 0 && box.Width > maxWidth) || (maxHeight > 0 && box.Height > maxHeight) {
			continue
		}
		if w, h, lvl, fits := try(box.Width, box.Height); fits {
			return w, h, lvl, true
		}
	}
	return 0, 0, 0, false
}

// hasHDRReencode reports whether this device declares any 10-bit HDR re-encode
// entry (HEVC Main 10 or AV1 Main) that fits picture in at least one box.
func (device Device) hasHDRReencode(picture media.Picture) bool {
	shown, _, ok := hdrReencodeTarget(picture)
	if !ok {
		return false
	}
	for _, codec := range spec.HDRCodecs() {
		if device.fitsAnyReencodeBox(picture, codec, shown) {
			return true
		}
	}
	return false
}

func (device Device) fitsAnyReencodeBox(picture media.Picture, codec, shown string) bool {
	for _, box := range device.reencodeBoxesFor(codec, shown) {
		if _, _, _, fits := device.reencodeFrameInBoxFor(picture, box, codec, shown); fits {
			return true
		}
	}
	return false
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

// tighter is the smaller of two limits, where 0 is none.
func tighter(limit, other int) int {
	if limit == 0 || (other > 0 && other < limit) {
		return other
	}
	return limit
}

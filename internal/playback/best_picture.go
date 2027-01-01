package playback

import (
	"cmp"
	"slices"
	"strings"

	"jellyscale/internal/collection"
	"jellyscale/internal/spec"
)

// materialGainPixels is the minimum pixel-area multiple (2x linear = 4x area)
// required for a same-range re-encode to outrank an untouched picture.
const materialGainPixels = 4

// Audio fidelity tiers for comparing what the viewer's device actually
// reproduces from an untouched copy versus a re-encode.
const (
	audioLossy = iota
	audioLossless
	audioImmersive
)

type audioQuality struct {
	present  bool // True when a real audio track is delivered.
	silent   bool // True when a conversion carries no audio track at all.
	channels int
	tier     int
}

// delivered is the picture (and reproducible audio) a candidate would send the
// player, as Play weighs the title's versions against each other.
type delivered struct {
	kept            bool         // The film's own picture, as the file or copied into an HLS stream.
	hdr             bool         // The player is shown HDR, including a 10-bit HDR re-encode.
	pixels          int          // Width times height of the picture the player receives, not of the film.
	asStored        bool         // The file is sent as it is, with no conversion.
	upscaled        bool         // True if a re-encode exceeds its source picture's displayed area.
	readyCopy       bool         // A rendition already made, in HDR or of a 4K film: nothing converts it while the viewer waits.
	sourceCodec     string       // Source video codec name, lowercased when known.
	sourceBitRate   int64        // Source video bitrate in bps when known (0 = unknown).
	audio           audioQuality // Audio quality the viewer's device actually reproduces.
	audioHintMet    bool         // True when preferredAudioLanguage matched on this candidate.
	subtitleHintMet bool         // True when preferredSubtitleLanguage matched on this candidate.
	width, height   int          // Of the picture the player receives.
	bounded         bool         // A size limit is set.
	ready           bool         // A prepared copy, which needs no live work.
}

func deliveredBy(device Device, each candidate) delivered {
	sent := pictureSent(device, each)
	film := each.copy.Reading.Picture
	reencoded := each.conversion != nil && each.conversion.reencoded
	var sourceCodec string
	var sourceBitRate int64
	var upscaled bool
	if film != nil {
		sourceCodec = strings.ToLower(film.Codec)
		sourceBitRate = film.BitRate
		if reencoded && float64(sent.Width*sent.Height) > displayedArea(*film)+1e-6 {
			upscaled = true
		}
	}
	return delivered{
		kept:            !reencoded,
		hdr:             sent.Shown != "sdr",
		pixels:          sent.Width * sent.Height,
		asStored:        each.conversion == nil,
		upscaled:        upscaled,
		readyCopy:       reencoded && each.conversion.prepared && (sent.Shown != "sdr" || film != nil && film.UltraHD()),
		sourceCodec:     sourceCodec,
		sourceBitRate:   sourceBitRate,
		audio:           audioDelivered(each),
		audioHintMet:    each.picked.audio != "" || each.hintAudio && !each.lacksKeptSound,
		subtitleHintMet: each.picked.subtitle != "" || each.hintSubtitle,
		width:           sent.Width,
		height:          sent.Height,
		bounded:         device.bounded(),
		ready:           each.conversion != nil && each.conversion.prepared,
	}
}

func audioDelivered(each candidate) audioQuality {
	if each.unhintedAudio != nil {
		return *each.unhintedAudio
	}
	if each.conversion == nil {
		track, ok := each.picks.sound(each.version)
		if !ok || track.ID == "" {
			return audioQuality{}
		}
		return audioQuality{present: true, channels: track.Channels, tier: audioTierOf(track)}
	}
	sent := each.conversion.sound
	if each.conversion.soundID == "" && sent.Channels == 0 {
		return audioQuality{silent: true}
	}
	if sent.Sent == "converted" {
		return audioQuality{present: true, channels: sent.Channels, tier: audioLossy}
	}
	if idx := slices.IndexFunc(each.version.Tracks, func(t collection.Track) bool { return t.ID == each.conversion.soundID }); idx >= 0 {
		track := each.version.Tracks[idx]
		return audioQuality{present: true, channels: track.Channels, tier: audioTierOf(track)}
	}
	return audioQuality{present: true, channels: sent.Channels, tier: audioLossy}
}

func isImmersiveAudio(track collection.Track) bool {
	if track.Kind != "audio" {
		return false
	}
	profile := strings.ToLower(track.Profile)
	return strings.Contains(profile, "dolby atmos") || strings.Contains(profile, "dts:x")
}

func isLosslessAudio(track collection.Track) bool {
	if track.Kind != "audio" {
		return false
	}
	codec := strings.ToLower(track.Codec)
	if codec == "truehd" || codec == "flac" || codec == "alac" || strings.HasPrefix(codec, "pcm_") {
		return true
	}
	return codec == "dts" && strings.Contains(strings.ToLower(track.Profile), "dts-hd ma")
}

func audioTierOf(track collection.Track) int {
	switch {
	case isImmersiveAudio(track):
		return audioImmersive
	case isLosslessAudio(track):
		return audioLossless
	default:
		return audioLossy
	}
}

func efficientCodec(codec string) bool {
	return codec == "hevc" || codec == "av1"
}

// hdrEfficiencyFactor grants a 2x bitrate efficiency allowance only when an
// HEVC or AV1 HDR source is compared against an untouched copy using a less
// efficient codec.
func hdrEfficiencyFactor(reenc, kept delivered) int64 {
	if efficientCodec(reenc.sourceCodec) && !efficientCodec(kept.sourceCodec) {
		return 2
	}
	return 1
}

// degradesAudio reports whether choosing reenc over kept materially degrades
// the audio the viewer's device actually reproduces: dropping audio altogether
// (silent re-encode vs copy with sound), losing surround channels (>2ch -> fewer
// channels), or stepping down from immersive/lossless audio.
func degradesAudio(reenc, kept delivered) bool {
	if !kept.audio.present {
		return false
	}
	if reenc.audio.silent {
		return true
	}
	if !reenc.audio.present {
		return false
	}
	if kept.audio.channels > 2 && reenc.audio.channels < kept.audio.channels {
		return true
	}
	return kept.audio.tier > reenc.audio.tier
}

// sameKindCriteria weigh two pictures of the same kind (both untouched or both
// re-encoded), in order: the first on which they differ decides.
var sameKindCriteria = []struct {
	name    string
	compare func(left, right delivered) int
}{
	{"ready-copy", func(left, right delivered) int { return firstTrue(left.readyCopy, right.readyCopy) }},
	{"hdr-before-sdr", func(left, right delivered) int { return firstTrue(left.hdr, right.hdr) }},
	{"larger-picture", func(left, right delivered) int { return cmp.Compare(right.pixels, left.pixels) }},
	{"file-as-it-is", func(left, right delivered) int { return firstTrue(left.asStored, right.asStored) }},
}

// reencodeBeatsKept reports whether a re-encoded picture delivers materially
// higher fidelity than an untouched picture without degrading reproducible
// audio, and the fixed reason code for the outcome (always non-empty).
//
// An upscaled re-encode never beats an untouched picture. When both source
// video bitrates are known, a weaker source makes the gain uncertain (allowing
// a 2x efficiency factor only when an HEVC/AV1 HDR source beats a less
// efficient codec). Otherwise a 10-bit HDR re-encode beats an untouched SDR
// picture at equal or higher resolution, and a same-range re-encode beats an
// untouched picture at 4x or more pixel area. If the upgrade would materially
// degrade audio the device actually reproduces, the untouched copy is kept.
func reencodeBeatsKept(reenc, kept delivered) (bool, string) {
	if kept.bounded {
		return false, "picture-limit"
	}
	if reenc.upscaled {
		return false, "marginal-fidelity"
	}
	if reenc.hdr && !kept.hdr {
		if reenc.sourceBitRate > 0 && kept.sourceBitRate > 0 &&
			reenc.sourceBitRate*hdrEfficiencyFactor(reenc, kept) < kept.sourceBitRate {
			return false, "uncertain-fidelity"
		}
		if reenc.pixels < kept.pixels {
			return false, "marginal-fidelity"
		}
		if degradesAudio(reenc, kept) {
			return false, "preserves-audio"
		}
		if (kept.audioHintMet && !reenc.audioHintMet) || (kept.subtitleHintMet && !reenc.subtitleHintMet) {
			return false, "preserves-language"
		}
		return true, "higher-fidelity-reencode"
	}
	if !reenc.hdr && kept.hdr {
		return false, "hdr-before-sdr"
	}
	if reenc.pixels >= kept.pixels*materialGainPixels {
		if reenc.sourceBitRate > 0 && kept.sourceBitRate > 0 && reenc.sourceBitRate < kept.sourceBitRate {
			return false, "uncertain-fidelity"
		}
		if degradesAudio(reenc, kept) {
			return false, "preserves-audio"
		}
		if (kept.audioHintMet && !reenc.audioHintMet) || (kept.subtitleHintMet && !reenc.subtitleHintMet) {
			return false, "preserves-language"
		}
		return true, "higher-fidelity-reencode"
	}
	if reenc.pixels > kept.pixels {
		return false, "marginal-fidelity"
	}
	return false, "kept-picture"
}

// compare is negative when left delivers the better picture: same-kind pairs
// compare HDR before SDR, larger picture, then file as it is; mixed pairs use
// reencodeBeatsKept so a materially higher-fidelity re-encode can beat an
// untouched copy while marginal or uncertain gains keep the untouched copy.
func (left delivered) compare(right delivered) int {
	if left.kept != right.kept {
		if left.kept {
			if beats, _ := reencodeBeatsKept(right, left); beats {
				return 1
			}
			return -1
		}
		if beats, _ := reencodeBeatsKept(left, right); beats {
			return -1
		}
		return 1
	}
	for _, each := range sameKindCriteria {
		if order := each.compare(left, right); order != 0 {
			return order
		}
	}
	return 0
}

// decidedBy names the criterion that puts left ahead of right, "" when they
// tie or right is ahead.
func (left delivered) decidedBy(right delivered) string {
	if left.kept != right.kept {
		if left.kept {
			if beats, reason := reencodeBeatsKept(right, left); !beats {
				return reason
			}
			return ""
		}
		if beats, reason := reencodeBeatsKept(left, right); beats {
			return reason
		}
		return ""
	}
	for _, each := range sameKindCriteria {
		if order := each.compare(left, right); order != 0 {
			if order < 0 {
				return each.name
			}
			return ""
		}
	}
	return ""
}

func firstTrue(left, right bool) int {
	switch {
	case left == right:
		return 0
	case left:
		return -1
	}
	return 1
}

// compareBounded orders conversions under a size limit: a ready copy before
// live work, HDR copies first, then the larger picture, then HDR at one size.
func (left delivered) compareBounded(right delivered) int {
	hdr, size := firstTrue(left.hdr, right.hdr), cmp.Compare(right.pixels, left.pixels)
	if order := firstTrue(left.ready, right.ready); order != 0 {
		return order
	}
	if left.ready {
		return cmp.Or(hdr, size)
	}
	return cmp.Or(size, hdr)
}

// replacesBelowHD says the conversion at index goes ahead of the kept pictures:
// under a limit of HD or more, every one of them is below HD and this one is
// larger, without losing the saved sound language the best of them has.
func replacesBelowHD(within spec.Box, deliveries []delivered, kept []int, index int) bool {
	if within.Width < 1280 || within.Height < 720 {
		return false
	}
	for _, each := range kept {
		if deliveries[each].width >= 1280 || deliveries[each].height >= 720 {
			return false
		}
	}
	best, larger := deliveries[kept[0]], deliveries[index]
	return larger.pixels > best.pixels && (larger.audioHintMet || !best.audioHintMet)
}

// bestPictureFirst lists the candidates that can play, best delivered fidelity
// first. Sorting untouched and re-encoded candidates separately and weighing
// every re-encode against the best untouched copy avoids both non-transitive
// cycles and a rejected top re-encode masking a qualifying one below it.
// Versions that tie keep the order the title lists them in. Where the best one
// lacks the preferred audio language, those that have it and send their own
// picture go first.
func bestPictureFirst(device Device, candidates []candidate) []int {
	var kept, reencoded []int
	deliveries := make([]delivered, len(candidates))
	for index, each := range candidates {
		if each.refusal != "" {
			continue
		}
		deliveries[index] = deliveredBy(device, each)
		if deliveries[index].kept {
			kept = append(kept, index)
		} else {
			reencoded = append(reencoded, index)
		}
	}
	bySameKind := func(left, right int) int { return deliveries[left].compare(deliveries[right]) }
	slices.SortStableFunc(kept, bySameKind)
	if device.bounded() {
		// Every kept picture goes first: reencodeBeatsKept says none is beaten.
		slices.SortStableFunc(reencoded, func(left, right int) int { return deliveries[left].compareBounded(deliveries[right]) })
	} else {
		slices.SortStableFunc(reencoded, bySameKind)
	}
	if len(kept) == 0 {
		return reencoded
	}
	if len(reencoded) == 0 {
		return keptWithSoundFirst(deliveries, kept)
	}
	var beating, others []int
	bestKept := deliveries[kept[0]]
	for _, index := range reencoded {
		beats, _ := reencodeBeatsKept(deliveries[index], bestKept)
		if beats || replacesBelowHD(device.within, deliveries, kept, index) {
			beating = append(beating, index)
		} else {
			others = append(others, index)
		}
	}
	return keptWithSoundFirst(deliveries, slices.Concat(beating, kept, others))
}

// keptWithSoundFirst moves the kept pictures with the preferred audio language
// ahead of an order whose first lacks it. It never moves a re-encode forward.
func keptWithSoundFirst(deliveries []delivered, order []int) []int {
	if deliveries[order[0]].audioHintMet {
		return order
	}
	met := func(index int) bool { return deliveries[index].kept && deliveries[index].audioHintMet }
	slices.SortStableFunc(order, func(left, right int) int { return firstTrue(met(left), met(right)) })
	return order
}

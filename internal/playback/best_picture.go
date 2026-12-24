package playback

import (
	"cmp"
	"slices"
)

// materialGainPixels is the minimum pixel-area multiple (2x linear = 4x area)
// required for a same-range re-encode to outrank an untouched picture.
const materialGainPixels = 4

// delivered is the picture a candidate would send the player, as Play weighs the
// title's versions against each other.
type delivered struct {
	kept          bool  // The film's own picture, as the file or copied into an HLS stream.
	hdr           bool  // The player is shown HDR, including a 10-bit HDR re-encode.
	pixels        int   // Width times height of the picture the player receives, not of the film.
	asStored      bool  // The file is sent as it is, with no conversion.
	upscaled      bool  // True if a re-encode exceeds its source picture's displayed area.
	sourceBitRate int64 // Source video bitrate in bps when known (0 = unknown).
}

func deliveredBy(device Device, each candidate) delivered {
	sent := pictureSent(device, each)
	film := each.copy.Reading.Picture
	reencoded := each.conversion != nil && each.conversion.reencoded
	var sourceBitRate int64
	var upscaled bool
	if film != nil {
		sourceBitRate = film.BitRate
		if reencoded && float64(sent.Width*sent.Height) > displayedArea(*film)+1e-6 {
			upscaled = true
		}
	}
	return delivered{
		kept:          !reencoded,
		hdr:           sent.Shown != "sdr",
		pixels:        sent.Width * sent.Height,
		asStored:      each.conversion == nil,
		upscaled:      upscaled,
		sourceBitRate: sourceBitRate,
	}
}

// sameKindCriteria weigh two pictures of the same kind (both untouched or both
// re-encoded), in order: the first on which they differ decides.
var sameKindCriteria = []struct {
	name    string
	compare func(left, right delivered) int
}{
	{"hdr-before-sdr", func(left, right delivered) int { return firstTrue(left.hdr, right.hdr) }},
	{"larger-picture", func(left, right delivered) int { return cmp.Compare(right.pixels, left.pixels) }},
	{"file-as-it-is", func(left, right delivered) int { return firstTrue(left.asStored, right.asStored) }},
}

// reencodeBeatsKept reports whether a re-encoded picture delivers materially
// higher fidelity than an untouched picture, and the fixed reason code for the
// outcome (always non-empty).
//
// An upscaled re-encode never beats an untouched picture. When both source
// video bitrates are known, a weaker source makes the gain uncertain (allowing
// HEVC/AV1 HDR roughly 2x efficiency over SDR). Otherwise a 10-bit HDR
// re-encode beats an untouched SDR picture at equal or higher resolution, and
// a same-range re-encode beats an untouched picture at 4x or more pixel area.
func reencodeBeatsKept(reenc, kept delivered) (bool, string) {
	if reenc.upscaled {
		return false, "marginal-fidelity"
	}
	if reenc.hdr && !kept.hdr {
		if reenc.sourceBitRate > 0 && kept.sourceBitRate > 0 && reenc.sourceBitRate*2 < kept.sourceBitRate {
			return false, "uncertain-fidelity"
		}
		if reenc.pixels >= kept.pixels {
			return true, "higher-fidelity-reencode"
		}
		return false, "marginal-fidelity"
	}
	if !reenc.hdr && kept.hdr {
		return false, "hdr-before-sdr"
	}
	if reenc.pixels >= kept.pixels*materialGainPixels {
		if reenc.sourceBitRate > 0 && kept.sourceBitRate > 0 && reenc.sourceBitRate < kept.sourceBitRate {
			return false, "uncertain-fidelity"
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

// bestPictureFirst lists the candidates that can play, best delivered fidelity
// first. Sorting untouched and re-encoded candidates separately and merging
// avoids non-transitive cycles across mixed dynamic-range and resolution pairs.
// Versions that tie keep the order the title lists them in.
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
	slices.SortStableFunc(reencoded, bySameKind)
	order := make([]int, 0, len(kept)+len(reencoded))
	for len(kept) > 0 && len(reencoded) > 0 {
		if beats, _ := reencodeBeatsKept(deliveries[reencoded[0]], deliveries[kept[0]]); beats {
			order = append(order, reencoded[0])
			reencoded = reencoded[1:]
		} else {
			order = append(order, kept[0])
			kept = kept[1:]
		}
	}
	order = append(order, kept...)
	return append(order, reencoded...)
}

package playback

import (
	"cmp"
	"slices"
)

// delivered is the picture a candidate would send the player, as Play weighs the
// title's versions against each other.
type delivered struct {
	kept     bool // The film's own picture, as the file or copied into an HLS stream.
	hdr      bool // The player is shown HDR, including a 10-bit HDR re-encode.
	pixels   int  // Width times height of the picture the player receives, not of the film.
	asStored bool // The file is sent as it is, with no conversion.
}

func deliveredBy(device Device, each candidate) delivered {
	sent := pictureSent(device, each)
	return delivered{
		kept:     each.conversion == nil || !each.conversion.reencoded,
		hdr:      sent.Shown != "sdr",
		pixels:   sent.Width * sent.Height,
		asStored: each.conversion == nil,
	}
}

// compare is negative when left delivers the better original picture: kept
// before re-encoded, then HDR before SDR, then the larger picture, then the file
// as it is before a conversion. Bitrate and bit depth are not weighed.
func (left delivered) compare(right delivered) int {
	return cmp.Or(
		firstTrue(left.kept, right.kept),
		firstTrue(left.hdr, right.hdr),
		cmp.Compare(right.pixels, left.pixels),
		firstTrue(left.asStored, right.asStored),
	)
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

// bestPictureFirst lists the candidates that can play, the one that delivers the
// best original picture first. Versions that tie keep the order the title lists
// them in.
func bestPictureFirst(device Device, candidates []candidate) []int {
	var order []int
	deliveries := make([]delivered, len(candidates))
	for index, each := range candidates {
		if each.refusal == "" {
			order = append(order, index)
			deliveries[index] = deliveredBy(device, each)
		}
	}
	slices.SortStableFunc(order, func(left, right int) int { return deliveries[left].compare(deliveries[right]) })
	return order
}

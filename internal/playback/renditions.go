package playback

import (
	"cmp"
	"fmt"
	"slices"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

const originalRenditionID = "original"

// Rendition is one delivered picture quality: the film's own picture, or a
// re-encode of it. ID names it in the published contract; Picture is exactly
// what the player receives.
type Rendition struct {
	ID       string
	Delivery string // file or hls.
	Picture  RenditionPicture
	box      spec.Box // The engine box of a re-encode; zero for the film's own picture.
}

// RenditionPicture is a rendition's delivered picture, with the same fields as
// the Play answer's how.picture.
type RenditionPicture struct {
	Sent          string // as-it-is or re-encoded.
	Codec         string
	Width, Height int
	HDR, Shown    string
	FilmCodec     string
	FilmWidth     int
	FilmHeight    int
	// RangePreservation is what the delivery keeps of the film's own range.
	RangePreservation string
	SourceProfile     string
	EnhancementLayer  string
	DeliveredProfile  string
	Transform         string
}

func reencodedRenditionID(codec, shown string, width, height int) string {
	if codec == "h264" && shown == "sdr" {
		return fmt.Sprintf("re-encoded-%dx%d", width, height)
	}
	return fmt.Sprintf("re-encoded-%s-%s-%dx%d", codec, shown, width, height)
}

// renditionsForWithFailures lists the actionable renditions for a version's
// present copy on the declared device, best first. It asks the gates the plan
// lists (gates.go), so what it offers and what Play may take are the same ways
// of reaching the device.
func renditionsForWithFailures(device Device, version collection.Version, found collection.Copy, failures reencodeFailures) []Rendition {
	picture := found.Reading.Picture
	if picture == nil {
		return nil
	}
	var renditions []Rendition
	shownFile, transformFile, fileWhy := device.fileFactTransform(version, found, collection.Track{})
	playsFile := fileWhy == ""
	cut, notCopied := device.copyFact(version, found)
	playsHLS := notCopied == ""
	if playsFile {
		dv := dvFieldsOf(*picture, shownFile, transformFile)
		renditions = append(renditions, Rendition{ID: originalRenditionID, Delivery: "file",
			Picture: RenditionPicture{Sent: "as-it-is", Codec: picture.Codec, Width: picture.Width, Height: picture.Height,
				HDR: picture.HDR(), Shown: shownFile,
				RangePreservation: rangePreservationFor(*picture, shownFile, false, transformFile),
				SourceProfile:     dv.sourceProfile, EnhancementLayer: dv.enhancementLayer,
				DeliveredProfile: dv.deliveredProfile, Transform: dv.transform}})
	} else if playsHLS {
		shown := cut.shown
		hdr := picture.HDR()
		if stripsDolbyVision(*picture, shown) {
			hdr = shown
		}
		dv := dvFieldsOf(*picture, shown, "")
		renditions = append(renditions, Rendition{ID: originalRenditionID, Delivery: "hls",
			Picture: RenditionPicture{Sent: "as-it-is", Codec: picture.Codec, Width: picture.Width, Height: picture.Height,
				HDR: hdr, Shown: shown, RangePreservation: rangePreservation(*picture, shown, false),
				SourceProfile: dv.sourceProfile, EnhancementLayer: dv.enhancementLayer,
				DeliveredProfile: dv.deliveredProfile}})
	}
	if device.reencodeFact(version, found) != "" {
		return renditions
	}
	original := len(renditions) > 0
	displayed := displayedArea(*picture)
	hasHDR := device.hasHDRReencode(*picture)
	seen := map[string]bool{}
	var reencoded []Rendition
	for _, target := range reencodeTargets(*picture) {
		if device.targetFact(*picture, target, failures, hasHDR) != "" {
			continue
		}
		kept := rangePreservation(*picture, target.shown, true)
		dv := dvFieldsOf(*picture, target.shown, "")
		for _, box := range device.reencodeBoxesFor(target.codec, target.shown) {
			width, height, _, ok := device.reencodeFrameInBoxFor(*picture, box, target.codec, target.shown)
			if !ok {
				continue
			}
			if original && playsHLS && float64(width*height)+1e-6 >= displayed {
				continue
			}
			id := reencodedRenditionID(target.codec, target.shown, width, height)
			if seen[id] {
				continue
			}
			seen[id] = true
			reencoded = append(reencoded, Rendition{ID: id, Delivery: "hls", box: box,
				Picture: RenditionPicture{Sent: "re-encoded", Codec: target.codec, Width: width, Height: height,
					HDR: picture.HDR(), Shown: target.shown, RangePreservation: kept,
					SourceProfile: dv.sourceProfile, EnhancementLayer: dv.enhancementLayer,
					DeliveredProfile: dv.deliveredProfile,
					FilmCodec:        picture.Codec, FilmWidth: picture.Width, FilmHeight: picture.Height}})
		}
	}
	slices.SortStableFunc(reencoded, func(left, right Rendition) int {
		if order := firstTrue(left.Picture.Shown != "sdr", right.Picture.Shown != "sdr"); order != 0 {
			return order
		}
		leftPixels, rightPixels := left.Picture.Width*left.Picture.Height, right.Picture.Width*right.Picture.Height
		if leftPixels != rightPixels {
			return cmp.Compare(rightPixels, leftPixels)
		}
		if left.Picture.Width != right.Picture.Width {
			return cmp.Compare(right.Picture.Width, left.Picture.Width)
		}
		if left.Picture.Height != right.Picture.Height {
			return cmp.Compare(right.Picture.Height, left.Picture.Height)
		}
		return cmp.Compare(left.ID, right.ID)
	})
	return append(renditions, reencoded...)
}

// displayedArea is the film picture's displayed pixel area, taking its sample
// aspect ratio into account.
func displayedArea(picture media.Picture) float64 {
	aspect := picture.SampleAspectRatio
	if aspect <= 0 {
		aspect = 1
	}
	return float64(picture.Width) * aspect * float64(picture.Height)
}

func findRendition(renditions []Rendition, id string) *Rendition {
	at := slices.IndexFunc(renditions, func(each Rendition) bool { return each.ID == id })
	if at < 0 {
		return nil
	}
	return &renditions[at]
}

// renditionFitsCap says whether the cap holds the rendition by its own ceiling:
// six bits per pixel per second for H.264 SDR or four bits per pixel per second
// for 10-bit HDR re-encodes, with the converted sound beside it and the cap's
// headroom above both. It is not the cap's box that counts: a film wider than
// it is tall delivers less than the box it fills the width of.
func renditionFitsCap(chosen Rendition, maxBitrate int64) bool {
	bpp := int64(spec.SDRBitsPerPixel)
	if chosen.Picture.Sent == "re-encoded" && chosen.Picture.Shown != "sdr" {
		bpp = spec.HDRBitsPerPixel
	}
	ceiling := int64(chosen.Picture.Width)*int64(chosen.Picture.Height)*bpp + convertedAudioBitrate
	return spec.CapHolds(maxBitrate, ceiling)
}

// reencodeBoxesFor are the boxes this device's HLS entries for (codec, shown)
// can be asked for: the engine's boxes for codec and each matching entry's own box.
func (device Device) reencodeBoxesFor(codec, shown string) []spec.Box {
	profile := reencodeProfileFor(codec)
	maxW, maxH := spec.MaxBoxFor(codec)
	boxes := spec.BoxesFor(codec)
	for _, video := range device.videoOverHLS() {
		if video.Codec != codec || !slices.Contains(video.Profiles, profile) || !slices.Contains(video.Ranges, shown) {
			continue
		}
		width, height := maxW, maxH
		if video.MaxWidth > 0 && video.MaxWidth < width {
			width = video.MaxWidth
		}
		if video.MaxHeight > 0 && video.MaxHeight < height {
			height = video.MaxHeight
		}
		if width >= 2 && height >= 2 {
			boxes = append(boxes, spec.Box{Width: width, Height: height})
		}
	}
	return boxes
}

// reencodeFrameInBoxFor is reencodeFrameFor for one box: the largest output any
// matching entry takes inside it, with the box's ceiling on the device's own
// limits. ok is false when no entry takes the box.
func (device Device) reencodeFrameInBoxFor(picture media.Picture, box spec.Box, codec, shown string) (width, height, level int, ok bool) {
	profile := reencodeProfileFor(codec)
	frameRate := spec.FrameRateOf(picture.Stream())
	for _, video := range device.videoOverHLS() {
		if video.Codec != codec || !slices.Contains(video.Profiles, profile) || !slices.Contains(video.Ranges, shown) {
			continue
		}
		if video.MaxFrameRate > 0 && frameRate > video.MaxFrameRate+frameRateSlack {
			continue
		}
		if video.MaxWidth > 0 && box.Width > video.MaxWidth || video.MaxHeight > 0 && box.Height > video.MaxHeight {
			continue
		}
		limW, limH := tighter(video.MaxWidth, box.Width), tighter(video.MaxHeight, box.Height)
		fitWidth, fitHeight := spec.FittedFor(codec, picture.Width, picture.Height, picture.SampleAspectRatio,
			tighter(limW, device.within.Width), tighter(limH, device.within.Height))
		if fitWidth < 2 || fitHeight < 2 || !device.holds(fitWidth, fitHeight) {
			continue
		}
		foundLevel, fits := reencodeLevelFor(codec, fitWidth, fitHeight, frameRate)
		if !fits || (video.MaxLevel > 0 && foundLevel > video.MaxLevel) {
			continue
		}
		if !ok || fitWidth*fitHeight > width*height {
			width, height, level, ok = fitWidth, fitHeight, foundLevel, true
		}
	}
	return width, height, level, ok
}

// renditionOfStarted is the rendition a started playback actually delivers.
func renditionOfStarted(started Started) Rendition {
	if started.Picture.FilmCodec != "" {
		return Rendition{ID: reencodedRenditionID(started.Picture.Codec, started.Picture.Shown, started.Picture.Width, started.Picture.Height), Delivery: started.Delivery,
			Picture: RenditionPicture{Sent: "re-encoded", Codec: started.Picture.Codec, Width: started.Picture.Width,
				Height: started.Picture.Height, HDR: started.Picture.HDR, Shown: started.Picture.Shown,
				FilmCodec: started.Picture.FilmCodec, FilmWidth: started.Picture.FilmWidth, FilmHeight: started.Picture.FilmHeight,
				RangePreservation: started.Picture.RangePreservation,
				SourceProfile:     started.Picture.SourceProfile, EnhancementLayer: started.Picture.EnhancementLayer,
				DeliveredProfile: started.Picture.DeliveredProfile, Transform: started.Picture.Transform}}
	}
	return Rendition{ID: originalRenditionID, Delivery: started.Delivery,
		Picture: RenditionPicture{Sent: "as-it-is", Codec: started.Picture.Codec, Width: started.Picture.Width,
			Height: started.Picture.Height, HDR: started.Picture.HDR, Shown: started.Picture.Shown,
			RangePreservation: started.Picture.RangePreservation,
			SourceProfile:     started.Picture.SourceProfile, EnhancementLayer: started.Picture.EnhancementLayer,
			DeliveredProfile: started.Picture.DeliveredProfile, Transform: started.Picture.Transform}}
}

package playback

import (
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
}

func reencodedRenditionID(width, height int) string {
	return fmt.Sprintf("re-encoded-%dx%d", width, height)
}

// renditionsFor lists the actionable renditions for a version's present copy on
// the declared device, best first, from the device statement and ready-copy
// facts only: the film's own picture when the device can play or copy it, then
// the distinct re-encode boxes below it. When the film's own picture cannot
// play, the largest re-encode the device takes is first, even at the film's own
// size.
func renditionsFor(device Device, version collection.Version, found collection.Copy) []Rendition {
	picture := found.Reading.Picture
	if picture == nil {
		return nil
	}
	var renditions []Rendition
	original := false
	if shown, ok := device.playsAsItIs(version, found, collection.Track{}); ok {
		original = true
		renditions = append(renditions, Rendition{ID: originalRenditionID, Delivery: "file",
			Picture: RenditionPicture{Sent: "as-it-is", Codec: picture.Codec, Width: picture.Width, Height: picture.Height,
				HDR: picture.HDR(), Shown: shown}})
	} else if device.playsConverted(version, found) {
		original = true
		shown := shownOverHLS(device, *picture)
		hdr := picture.HDR()
		if stripsDolbyVision(*picture, shown) {
			hdr = shown
		}
		renditions = append(renditions, Rendition{ID: originalRenditionID, Delivery: "hls",
			Picture: RenditionPicture{Sent: "as-it-is", Codec: picture.Codec, Width: picture.Width, Height: picture.Height,
				HDR: hdr, Shown: shown}})
	}
	if !device.reencodesPicture(version, found) {
		return renditions
	}
	seen := map[string]bool{}
	for _, box := range device.reencodeBoxes() {
		width, height, level := device.reencodeFrameInBox(*picture, box)
		if level == 0 {
			continue
		}
		if original && width*height >= picture.Width*picture.Height {
			continue
		}
		id := reencodedRenditionID(width, height)
		if seen[id] {
			continue
		}
		seen[id] = true
		renditions = append(renditions, Rendition{ID: id, Delivery: "hls", box: box,
			Picture: RenditionPicture{Sent: "re-encoded", Codec: "h264", Width: width, Height: height,
				HDR: picture.HDR(), Shown: "sdr", FilmCodec: picture.Codec, FilmWidth: picture.Width, FilmHeight: picture.Height}})
	}
	return renditions
}

func findRendition(renditions []Rendition, id string) *Rendition {
	at := slices.IndexFunc(renditions, func(each Rendition) bool { return each.ID == id })
	if at < 0 {
		return nil
	}
	return &renditions[at]
}

// renditionFitsCap says whether the rendition's delivered picture ceiling fits
// inside the cap's box: the ceiling is six bits per pixel per second, so it
// fits exactly when the picture's pixel count does.
func renditionFitsCap(chosen Rendition, capWidth, capHeight int) bool {
	return int64(chosen.Picture.Width)*int64(chosen.Picture.Height) <= int64(capWidth)*int64(capHeight)
}

// reencodeBoxes are the boxes this device's H.264 High SDR entries can be
// asked for: the engine's boxes and each entry's own box, largest first.
func (device Device) reencodeBoxes() []spec.Box {
	boxes := spec.Boxes()
	for _, video := range device.videoOverHLS() {
		if video.Codec != "h264" || !slices.Contains(video.Profiles, "high") || !slices.Contains(video.Ranges, "sdr") {
			continue
		}
		width, height := spec.MaxWidth, spec.MaxHeight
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

// reencodeFrameInBox is reencodeFrame for one box: the largest output any of
// the device's H.264 High SDR entries takes inside it, with the box's ceiling
// on the device's own limits. level 0 means no entry takes the box.
func (device Device) reencodeFrameInBox(picture media.Picture, box spec.Box) (width, height, level int) {
	frameRate := spec.FrameRateOf(picture.Stream())
	for _, video := range device.videoOverHLS() {
		if video.Codec != "h264" || !slices.Contains(video.Profiles, "high") || !slices.Contains(video.Ranges, "sdr") {
			continue
		}
		if video.MaxFrameRate > 0 && frameRate > video.MaxFrameRate+frameRateSlack {
			continue
		}
		if video.MaxWidth > 0 && box.Width > video.MaxWidth || video.MaxHeight > 0 && box.Height > video.MaxHeight {
			continue
		}
		fitWidth, fitHeight := spec.Fitted(picture.Width, picture.Height, picture.SampleAspectRatio,
			tighter(video.MaxWidth, box.Width), tighter(video.MaxHeight, box.Height))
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

// renditionOfStarted is the rendition a started playback actually delivers.
func renditionOfStarted(started Started) Rendition {
	if started.Picture.FilmCodec != "" {
		return Rendition{ID: reencodedRenditionID(started.Picture.Width, started.Picture.Height), Delivery: started.Delivery,
			Picture: RenditionPicture{Sent: "re-encoded", Codec: started.Picture.Codec, Width: started.Picture.Width,
				Height: started.Picture.Height, HDR: started.Picture.HDR, Shown: started.Picture.Shown,
				FilmCodec: started.Picture.FilmCodec, FilmWidth: started.Picture.FilmWidth, FilmHeight: started.Picture.FilmHeight}}
	}
	return Rendition{ID: originalRenditionID, Delivery: started.Delivery,
		Picture: RenditionPicture{Sent: "as-it-is", Codec: started.Picture.Codec, Width: started.Picture.Width,
			Height: started.Picture.Height, HDR: started.Picture.HDR, Shown: started.Picture.Shown}}
}

package playback

import (
	"context"
	"errors"
	"slices"
	"strings"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// pictureLimit is how.why where the size limit chose what is sent.
const pictureLimit = "picture-limit"

// limited is the request with its size limit set on the device, which every way
// of sending a picture asks. It is the one place the limit of a Play is settled.
func (request Request) limited() Request {
	request.Device.within = request.MaxPicture
	return request
}

// bounded says a size limit is set.
func (device Device) bounded() bool { return device.within != spec.Box{} }

// holds says a picture of width×height is inside the size limit, if there is one.
func (device Device) holds(width, height int) bool {
	return !device.bounded() || width <= device.within.Width && height <= device.within.Height
}

// belowHD says a picture is smaller than 720p both ways.
func belowHD(width, height int) bool { return width < 1280 && height < 720 }

// wantsHD says the size limit leaves room for 720p.
func (device Device) wantsHD() bool {
	return device.within.Width >= 1280 && device.within.Height >= 720
}

// shrinks says the size limit makes a conversion to width×height smaller than it
// would be without it.
func (device Device) shrinks(picture media.Picture, maxBitrate int64, target reencodeTarget, width, height int) bool {
	if !device.bounded() {
		return false
	}
	capWidth, capHeight := 0, 0
	if maxBitrate > 0 {
		capWidth, capHeight, _ = spec.CapBoxFor(target.codec, maxBitrate, convertedAudioBitrate)
	}
	device.within = spec.Box{}
	ownWidth, ownHeight, _, ok := device.reencodeFrameFor(picture, capWidth, capHeight, target.codec, target.shown)
	return ok && width*height < ownWidth*ownHeight
}

// atPreparedSize says a conversion is the size its kind is prepared at.
func atPreparedSize(picture media.Picture, option reencodeOption) bool {
	width, height := spec.Fitted(picture.Width, picture.Height, picture.SampleAspectRatio, 0, 0)
	if option.target.hdr() {
		width, height = spec.FittedFor(option.target.codec, picture.Width, picture.Height, picture.SampleAspectRatio, 0, 0)
	}
	return option.width == width && option.height == height
}

// withPictureLimit adds picture-limit to why when the size limit is why another
// version was not sent: a larger one that could play was passed over for being
// over it, or a picture of HD or more was preferred to one below it.
func withPictureLimit(device Device, chosen candidate, all []candidate, why []string) []string {
	if !device.bounded() || slices.Contains(why, pictureLimit) {
		return why
	}
	sent := deliveredBy(device, chosen)
	decided := func(other candidate) bool {
		film := other.copy.Reading.Picture
		if other.version.ID == chosen.version.ID || film == nil ||
			other.refusal != "" && !isCapacityRefusal(other.refusal) {
			return false
		}
		its := deliveredBy(device, other)
		// A version without the saved sound language would not have been sent.
		larger := film.Width*film.Height > sent.pixels && (its.audioHintMet || !sent.audioHintMet)
		switch {
		case larger && !device.holds(film.Width, film.Height):
			return true
		case !device.wantsHD():
			return false
		case belowHD(sent.width, sent.height):
			// The larger one needed a conversion no machine could make.
			return larger && !its.kept && other.refusal != ""
		}
		// The larger one was converted ahead of a picture below HD.
		return !sent.kept && its.kept && other.refusal == "" && belowHD(its.width, its.height) && sent.pixels > its.pixels
	}
	if !slices.ContainsFunc(all, decided) {
		return why
	}
	return slices.Insert(slices.Clone(why), slices.Index(why, "data-cap")+1, pictureLimit)
}

// LimitRefusal is a refusal that limits this Play sent stand behind: without
// those PlaysWithout names, a version's own picture would be sent now.
type LimitRefusal struct {
	Refusal      Refusal
	PlaysWithout []string
}

func (limit LimitRefusal) Error() string { return string(limit.Refusal) }

func (limit LimitRefusal) Unwrap() error { return limit.Refusal }

// restated is the error of a refused Play that sent a size limit, naming the
// fewest of the limits it sent without which the film's own picture plays. A
// rendition the viewer chose was asked for exactly, and is not restated.
func (service *Service) restated(ctx context.Context, who Who, request Request, copies []collection.Copy, checking []string, err error) error {
	var refusal Refusal
	if !request.Device.bounded() || request.RenditionID != nil || !errors.As(err, &refusal) || !slices.Contains(refusalOrder, refusal) {
		return err
	}
	for _, without := range [][]string{{"maxPicture"}, {"maxBitrate"}, {"maxPicture", "maxBitrate"}} {
		trial := request
		if slices.Contains(without, "maxBitrate") {
			if request.MaxBitrate == 0 {
				continue
			}
			trial.MaxBitrate = 0
		}
		if slices.Contains(without, "maxPicture") {
			trial.MaxPicture = spec.Box{}
			trial = trial.limited()
		}
		if !service.sendsUnconverted(ctx, who, trial, copies, checking) {
			continue
		}
		if slices.Equal(without, []string{"maxPicture"}) {
			refusal = PictureLimitNotMet
		}
		return LimitRefusal{Refusal: refusal, PlaysWithout: without}
	}
	return err
}

// sendsUnconverted says Play would send a version's own picture now, of the
// version asked for where one was. Nothing is reserved or recorded.
func (service *Service) sendsUnconverted(ctx context.Context, who Who, request Request, copies []collection.Copy, checking []string) bool {
	ctx = explaining(context.WithValue(ctx, dryRunKey{}, true))
	request.dry = true
	all, err := service.candidates(ctx, who, request, copies, checking)
	if err != nil {
		return false
	}
	all = slices.DeleteFunc(all, func(each candidate) bool {
		return each.conversion != nil && each.conversion.reencoded ||
			request.VersionID != "" && !strings.EqualFold(each.version.ID, request.VersionID)
	})
	_, _, _, err = service.chooseAndStart(ctx, &who, request, &all, &joinBudget{})
	return err == nil
}

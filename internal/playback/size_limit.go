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

// pictureLimit is how.why where the viewer's size limit chose what is sent, and
// what the choice names whichever limit it was until namedLimits says.
const pictureLimit = "picture-limit"

const serverPictureLimit = "server-picture-limit"

// limited is the request with its size limits set on the device, which every way
// of sending a picture asks: one box, the smaller of the viewer's and the
// server's side by side. It is the one place the limit of a Play is settled.
func (request Request) limited(server spec.Box) Request {
	request.ServerPicture = server
	request.Device.within = smallerBox(request.MaxPicture, server)
	return request
}

func smallerBox(one, other spec.Box) spec.Box {
	return spec.Box{Width: tighter(one.Width, other.Width), Height: tighter(one.Height, other.Height)}
}

// namedLimits names in why the limit that set each side of the box: the
// server's alone where the box is its own, else the viewer's alone where it is
// theirs, else both.
func namedLimits(viewer, server spec.Box, why []string) []string {
	at := slices.Index(why, pictureLimit)
	if at < 0 || server == (spec.Box{}) {
		return why
	}
	switch smallerBox(viewer, server) {
	case server:
		return slices.Replace(slices.Clone(why), at, at+1, serverPictureLimit)
	case viewer:
		return why
	}
	return slices.Insert(slices.Clone(why), at+1, serverPictureLimit)
}

// bounded says a size limit is set.
func (device Device) bounded() bool { return device.within != spec.Box{} }

// holds says a picture of width×height is inside the size limit, if there is one.
func (device Device) holds(width, height int) bool { return device.within.Holds(width, height) }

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

// keepsOwnOut says the size limit alone keeps the film's own picture from being
// sent, so converting it is the limit's doing at whatever size it comes out.
func (device Device) keepsOwnOut(version collection.Version, found collection.Copy, measured bool, maxBitrate int64) bool {
	picture := found.Reading.Picture
	if device.holds(picture.Width, picture.Height) ||
		maxBitrate > 0 && !(found.Peak.Measured() && spec.CapHolds(maxBitrate, found.Peak.Bps)) {
		return false
	}
	// The picture's own facts are judged without the limit; a file is not.
	device.within = spec.Box{}
	_, notAsFile := device.fileFact(version, found, collection.Track{})
	return notAsFile == "" || device.pictureFact(version, found, measured) == ""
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
	// Action is what the app can do, "" for the reason's own.
	Action string
}

func (limit LimitRefusal) Error() string { return string(limit.Refusal) }

func (limit LimitRefusal) Unwrap() error { return limit.Refusal }

// serverRefusal restates err where the server's limit is why nothing of what the
// Play asked for can be sent, and is nil where it isn't: a cause that can clear
// keeps its own reason.
func (service *Service) serverRefusal(ctx context.Context, who Who, request Request, err error) error {
	var refusal Refusal
	if service.MaxPicture == (spec.Box{}) || !errors.As(err, &refusal) || !slices.Contains([]Refusal{
		ServerPictureLimitNotMet, PictureLimitNotMet, DataCapNotMet, RenditionUnavailable, DeviceCannotPlay}, refusal) {
		return nil
	}
	here, failed := service.PlayableHere(ctx, who.DeviceID, request.TitleID, request.Versions, request.Device)
	if failed != nil {
		return failed
	}
	// A rendition over the limit was refused as such; so is a Play whose
	// viewer's limit takes nothing away from the server's.
	behind := refusal == ServerPictureLimitNotMet ||
		refusal == PictureLimitNotMet && smallerBox(request.MaxPicture, service.MaxPicture) == service.MaxPicture
	// Else every version the Play could choose has no way inside the limit.
	shut, fits := false, false
	for _, version := range request.Versions {
		if request.VersionID != "" && !strings.EqualFold(version.ID, request.VersionID) {
			continue
		}
		shut = shut || here[version.ID].Refusal == ServerPictureLimitNotMet
		fits = fits || mayFit(version, here)
	}
	if !behind && (!shut || fits) {
		return nil
	}
	return LimitRefusal{Refusal: ServerPictureLimitNotMet, Action: actionWithin(request.Versions, here)}
}

// actionWithin is what an app can do about the server's limit: choose another
// version while one fits or may yet, else only the operator can help.
func actionWithin(versions []collection.Version, here map[string]Playable) string {
	for _, version := range versions {
		if mayFit(version, here) {
			return "choose-another"
		}
	}
	return "ask-operator"
}

// mayFit says the version is sent within the server's limit now, or may be once
// it is read.
func mayFit(version collection.Version, here map[string]Playable) bool {
	return here[version.ID].Playable || version.State == "waiting" || version.ReadAgain
}

// restated is the error of a refused Play that a size limit stands behind: the
// server's where nothing else would help, else the fewest of the limits the Play
// sent without which the film's own picture plays. A rendition the viewer chose
// was asked for exactly, and is not restated for the viewer's limit.
func (service *Service) restated(ctx context.Context, who Who, request Request, copies []collection.Copy, checking []string, err error) error {
	if restated := service.serverRefusal(ctx, who, request, err); restated != nil {
		return restated
	}
	var refusal Refusal
	if request.MaxPicture == (spec.Box{}) || request.RenditionID != nil || !errors.As(err, &refusal) || !slices.Contains(refusalOrder, refusal) {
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
			trial = trial.limited(trial.ServerPicture)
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

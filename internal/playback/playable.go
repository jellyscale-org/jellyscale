package playback

import (
	"context"
	"slices"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// DevicePlayable says whether a version plays on device from its ready facts
// and copies. Known is false when there is nothing to judge: the version is not
// read or has no present copy. It uses only the declared device statement and
// the version's own facts, never capacity, machines, jobs, history, stores or
// providers.
func DevicePlayable(device Device, version collection.Version, copies []collection.Copy) (playable, known bool) {
	renditions, known := deviceRenditions(device, version, copies)
	return len(renditions) > 0, known
}

// Playable is one version's answer before Play: whether it can play, and the
// renditions it can play in when it can.
type Playable struct {
	Playable   bool
	Renditions []Rendition
}

// deviceRenditions lists a version's actionable renditions from its ready facts
// and the declared device, and whether there is an answer at all.
func deviceRenditions(device Device, version collection.Version, copies []collection.Copy) ([]Rendition, bool) {
	if version.State != "read" {
		return nil, false
	}
	at := slices.IndexFunc(copies, func(found collection.Copy) bool { return found.VersionID == version.ID && !found.Held })
	if at < 0 {
		return nil, false
	}
	return renditionsFor(device, version, copies[at]), true
}

func (device Device) playsConverted(version collection.Version, found collection.Copy) bool {
	picture := found.Reading.Picture
	if !slices.Contains(device.Delivery, "hls") || device.cannot(version.ID, "") || picture == nil {
		return false
	}
	if shownOverHLS(device, *picture) == "" {
		return false
	}
	if !(spec.Source{Streams: found.Reading.Streams()}).CanCopyPicture() || len(found.Keyframes) == 0 {
		return false
	}
	_, cut := spec.CopyLayout(found.Keyframes, found.VideoEndTicks-found.Keyframes[0])
	return cut
}

func (device Device) reencodesPicture(version collection.Version, found collection.Copy) bool {
	return device.reencodesPictureWithFailures(version, found, defaultReencodeFailures(device, version.ID))
}

func (device Device) reencodesPictureWithFailures(version collection.Version, found collection.Copy, failures reencodeFailures) bool {
	picture := found.Reading.Picture
	if picture == nil || !slices.Contains(device.Delivery, "hls") {
		return false
	}
	if compatibility(picture) == 0 {
		return false
	}
	if !reencodeLengthKnown(picture, version, found) {
		return false
	}
	hasHDR := device.hasHDRReencode(*picture)
	if !failures.withholds("h264", "sdr", hasHDR) {
		if device.fitsAnyReencodeBox(*picture, "h264", "sdr") {
			return true
		}
	}
	if shown, _, ok := hdrReencodeTarget(*picture); ok {
		for _, codec := range []string{"hevc", "av1"} {
			if !failures.withholds(codec, shown, hasHDR) {
				if device.fitsAnyReencodeBox(*picture, codec, shown) {
					return true
				}
			}
		}
	}
	return false
}

// reencodeLengthKnown mirrors collection.PictureLength: a measured picture end
// wins over what the reading says, and no positive length has no layout to
// re-encode.
func reencodeLengthKnown(picture *media.Picture, version collection.Version, found collection.Copy) bool {
	if found.VideoEndTicks > 0 {
		return found.VideoEndTicks > found.PictureStartMs*ticksPerMs
	}
	return picture.LengthMs > 0 || lengthOf(version) > 0
}

// PlayableHere answers DevicePlayable and the version's renditions for each
// version that has an answer. It reads only the title's present read copies
// from Postgres (plus this device's 7-day re-encode playbacks only when
// cannotPlay names a version-level failure) and creates no playback, job,
// reservation, store read or provider request.
func (service *Service) PlayableHere(ctx context.Context, deviceID, titleID string, versions []collection.Version, device Device) (map[string]Playable, error) {
	answers := map[string]Playable{}
	if len(versions) == 0 || service.Pool == nil {
		return answers, nil
	}
	if !slices.ContainsFunc(versions, func(version collection.Version) bool { return version.State == "read" }) {
		return answers, nil
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	copies, err := collection.PresentCopies(ctx, service.Pool, titleID)
	if err != nil {
		return nil, err
	}
	for _, version := range versions {
		if version.State != "read" {
			continue
		}
		at := slices.IndexFunc(copies, func(found collection.Copy) bool { return found.VersionID == version.ID && !found.Held })
		if at < 0 {
			continue
		}
		failures, err := service.reencodeFailuresFor(ctx, deviceID, device, version.ID)
		if err != nil {
			return nil, err
		}
		renditions := renditionsForWithFailures(device, version, copies[at], failures)
		answers[version.ID] = Playable{Playable: len(renditions) > 0, Renditions: renditions}
	}
	return answers, nil
}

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
	if version.State != "read" {
		return false, false
	}
	at := slices.IndexFunc(copies, func(found collection.Copy) bool { return found.VersionID == version.ID && !found.Held })
	if at < 0 {
		return false, false
	}
	found := copies[at]
	if _, ok := device.playsAsItIs(version, found, collection.Track{}); ok {
		return true, true
	}
	if device.playsConverted(version, found) || device.reencodesPicture(version, found) {
		return true, true
	}
	return false, true
}

func (device Device) playsConverted(version collection.Version, found collection.Copy) bool {
	picture := found.Reading.Picture
	if !slices.Contains(device.Delivery, "hls") || device.cannot(version.ID, "") || picture == nil {
		return false
	}
	if shownOverHLS(device, *picture) == "" {
		return false
	}
	return spec.Source{Streams: found.Reading.Streams()}.CanCopyPicture()
}

func (device Device) reencodesPicture(version collection.Version, found collection.Copy) bool {
	picture := found.Reading.Picture
	if picture == nil || !slices.Contains(device.Delivery, "hls") {
		return false
	}
	if compatibility(picture) == 0 || device.failedOnReencode(version.ID) {
		return false
	}
	if !reencodeLengthKnown(picture, version, found) {
		return false
	}
	_, _, level := device.reencodeFrame(*picture, 0, 0)
	return level != 0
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

// PlayableHere answers DevicePlayable for each version that has an answer. It
// reads only the title's present read copies from Postgres and creates no
// playback, job, reservation, store read or provider request.
func (service *Service) PlayableHere(ctx context.Context, titleID string, versions []collection.Version, device Device) (map[string]bool, error) {
	answers := map[string]bool{}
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
		if playable, known := DevicePlayable(device, version, copies); known {
			answers[version.ID] = playable
		}
	}
	return answers, nil
}

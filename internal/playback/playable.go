package playback

import (
	"context"
	"slices"

	"jellyscale/internal/collection"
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
	return slices.Contains(device.Delivery, "hls") && !device.cannot(version.ID, "") &&
		picture != nil && shownOverHLS(device, *picture) != ""
}

func (device Device) reencodesPicture(version collection.Version, found collection.Copy) bool {
	picture := found.Reading.Picture
	if picture == nil || !slices.Contains(device.Delivery, "hls") {
		return false
	}
	if compatibility(picture) == 0 || device.failedOnReencode(version.ID) {
		return false
	}
	_, _, level := device.reencodeFrame(*picture, 0, 0)
	return level != 0
}

// PlayableHere answers DevicePlayable for each version that has an answer. It
// reads only the title's copies from Postgres and creates no playback, job,
// reservation, store read or provider request.
func (service *Service) PlayableHere(ctx context.Context, titleID string, versions []collection.Version, device Device) (map[string]bool, error) {
	answers := map[string]bool{}
	if len(versions) == 0 || service.Pool == nil {
		return answers, nil
	}
	copies, _, err := collection.Copies(ctx, service.Pool, titleID)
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

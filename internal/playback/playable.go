package playback

import (
	"context"
	"slices"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// Playable is one version's answer before Play: whether it can play, and the
// renditions it can play in when it can.
type Playable struct {
	Playable   bool
	Renditions []Rendition
	// Refusal and Action say why it can't play where the server's limit is why,
	// else they are empty.
	Refusal Refusal
	Action  string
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

// PlayableHere says whether each version with ready facts plays on device, and
// its renditions when it does. It reads only the title's present read copies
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
	// The server's limit alone: an app's own is sent with its Play only.
	device.within = service.MaxPicture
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
		here := Playable{Playable: len(renditions) > 0, Renditions: renditions}
		if !here.Playable && device.bounded() {
			unbounded := device
			unbounded.within = spec.Box{}
			if len(renditionsForWithFailures(unbounded, version, copies[at], failures)) > 0 {
				here.Refusal = ServerPictureLimitNotMet
			}
		}
		answers[version.ID] = here
	}
	action := actionWithin(versions, answers)
	for id, here := range answers {
		if here.Refusal != "" {
			here.Action = action
			answers[id] = here
		}
	}
	return answers, nil
}

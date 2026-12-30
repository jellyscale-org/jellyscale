package playback

import (
	"slices"

	"jellyscale/internal/collection"
)

// IndexDigest is indexDigest, for the checks that put a keyframe index in the
// database a plan is cut on.
var IndexDigest = indexDigest

// PlanRevision is planRevision, for the checks that store a plan of a later
// revision than this build reads.
const PlanRevision = planRevision

// BitmapPlanRevision is bitmapPlanRevision, for checks verifying bitmap cue plan gating.
const BitmapPlanRevision = bitmapPlanRevision

// TextSubtitleLinksPlanRevision is textSubtitleLinksPlanRevision, for checks
// verifying per-track unselected text subtitle link plan gating.
const TextSubtitleLinksPlanRevision = textSubtitleLinksPlanRevision

// DerivedPlanRevision is derivedPlanRevision, for the checks that read the plan
// a derived text track is stored in.
const DerivedPlanRevision = derivedPlanRevision

// DevicePlayable says whether a version plays on device from its ready facts
// and copies. Known is false when there is nothing to judge: the version is not
// read or has no present copy. It uses only the declared device statement and
// the version's own facts, never capacity, machines, jobs, history, stores or
// providers.
func DevicePlayable(device Device, version collection.Version, copies []collection.Copy) (playable, known bool) {
	renditions, known := deviceRenditions(device, version, copies)
	return len(renditions) > 0, known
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

// renditionsFor lists the actionable renditions for a version's present copy on
// the declared device, best first, from the device statement and ready-copy
// facts only: the film's own picture when the device can play or copy it, then
// the distinct re-encode outputs below it, best first. When the film's own
// picture cannot play, the largest re-encode the device takes is first, even at
// the film's own size. A file that plays as-is but cannot be copied over HLS
// also offers the same-size re-encode a track pick can fall back to.
func renditionsFor(device Device, version collection.Version, found collection.Copy) []Rendition {
	return renditionsForWithFailures(device, version, found, defaultReencodeFailures(device, version.ID))
}

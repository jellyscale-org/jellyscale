package playback

import (
	"slices"

	"jellyscale/internal/collection"
)

// deliveryKind is one way a version reaches the player.
type deliveryKind string

const (
	deliverFile  deliveryKind = "file"             // the file as it is
	deliverRemux deliveryKind = "remux"            // the picture copied over HLS, its sound as it is
	deliverAudio deliveryKind = "audio-conversion" // the picture copied over HLS, its sound converted
	deliverLive  deliveryKind = "live"             // the picture re-encoded for this viewer; a ready prepared rendition may stand in
)

// What a plan leaves to a Play: what only a Play asks or reads.
const (
	unknownPicks    = "track-picks"        // the tracks the viewer picks
	unknownCap      = "data-cap"           // the viewer's data cap, and whether the film's own picture holds it, which its measured peak says
	unknownCapacity = "capacity"           // whether a machine takes the conversion
	unknownHistory  = "conversion-record"  // whether converting this film failed before
	unknownPrepared = "prepared-rendition" // whether a ready prepared rendition stands in for the live one
)

// deliveryOption is one way to deliver a version: what the player is shown,
// and how it gets there.
type deliveryOption struct {
	kind          deliveryKind
	shown         string         // the range the player is shown the picture in
	width, height int            // the picture the player receives
	reencode      reencodeOption // what a live option re-encodes to, zero otherwise
}

// deliveryRejection is a way to deliver a version that the device or the film
// rules out. A copy that cannot be made rules out remux and audio conversion
// alike, and is listed once, as remux.
type deliveryRejection struct {
	kind   deliveryKind
	target reencodeTarget // the picture kind of a live option, zero for any
	why    string
}

// versionPlan is the one decision about how a version reaches a device, as
// Preview can make it, laid out to read. It is made from the device's statement
// and the facts of the version's copy alone, reads and starts nothing, and gives
// the same answer wherever it is made. The menu Preview publishes and Play ask
// the gates it asks (gates.go) and weigh the pictures it weighs; Play goes on to
// read what only Play can read, and to the next option when a fact it reads
// rules one out. The service asks those gates directly, which costs a fraction
// of listing every option and every reason, and the tests hold the menu and Play
// to the plan.
type versionPlan struct {
	// options are the permitted ways to deliver the version, in the order Play
	// takes them: the file as it is, the picture copied, then the re-encodes of
	// the picture, HDR before SDR and the larger first.
	options []deliveryOption
	// rejected are the ways the device or the film rule out, and why.
	rejected []deliveryRejection
	// unknown are what could change what is delivered and the plan does not
	// settle: what a Play asks, and what only a Play can read.
	unknown []string
	// ranked says why the first option stands first.
	ranked string
}

// planVersion decides how the version's present copy reaches the device, for a
// Play that picks no track and holds no cap.
func planVersion(device Device, version collection.Version, found collection.Copy, failures reencodeFailures) versionPlan {
	return planFor(device, version, found, trackPicks{}, failures)
}

// planFor is planVersion for the tracks a Play picks.
func planFor(device Device, version collection.Version, found collection.Copy, picks trackPicks, failures reencodeFailures) versionPlan {
	plan := versionPlan{unknown: []string{unknownPicks, unknownCap}}
	picture := found.Reading.Picture
	reject := func(kind deliveryKind, target reencodeTarget, why string) {
		plan.rejected = append(plan.rejected, deliveryRejection{kind: kind, target: target, why: why})
	}

	if shown, why := device.fileFor(version, found, picks); why != "" {
		reject(deliverFile, reencodeTarget{}, why)
	} else {
		plan.options = append(plan.options, deliveryOption{kind: deliverFile, shown: shown, width: picture.Width, height: picture.Height})
	}

	if cut, why := device.copyFact(version, found); why != "" {
		reject(deliverRemux, reencodeTarget{}, why)
	} else {
		plan.options = append(plan.options, deliveryOption{kind: cut.soundKind(device, version, found), shown: cut.shown, width: picture.Width, height: picture.Height})
	}

	if why := device.reencodeFact(version, found); why != "" {
		reject(deliverLive, reencodeTarget{}, why)
	} else {
		chain := automaticReencodeOptions(device, *picture, 0, failures)
		for _, each := range chain {
			plan.options = append(plan.options, deliveryOption{kind: deliverLive, shown: each.target.shown,
				width: each.width, height: each.height, reencode: each})
		}
		hasHDR := device.hasHDRReencode(*picture)
		for _, target := range reencodeTargets(*picture) {
			if slices.ContainsFunc(chain, func(each reencodeOption) bool { return each.target == target }) {
				continue
			}
			why := device.targetFact(*picture, target, failures, hasHDR)
			if why == "" {
				why = "no-frame-fits"
			}
			reject(deliverLive, target, why)
		}
	}

	if slices.ContainsFunc(plan.options, func(each deliveryOption) bool { return each.kind != deliverFile }) {
		plan.unknown = append(plan.unknown, unknownCapacity, unknownHistory)
	}
	if slices.ContainsFunc(plan.options, func(each deliveryOption) bool { return each.kind == deliverLive }) {
		plan.unknown = append(plan.unknown, unknownPrepared)
	}
	plan.ranked = rankedBecause(plan.options)
	return plan
}

// rankedBecause says why the first option stands first: a file that plays as
// it is is never converted, a picture that can be copied is never re-encoded,
// and re-encodes keep the order Play weighs pictures in.
func rankedBecause(options []deliveryOption) string {
	switch {
	case len(options) == 0:
		return ""
	case len(options) == 1:
		return "only-option"
	case options[0].kind == deliverFile:
		return "plays-as-it-is"
	case options[0].kind != deliverLive:
		return "picture-copied"
	}
	if why := options[0].delivered().decidedBy(options[1].delivered()); why != "" {
		return why
	}
	return "listed-first"
}

// delivered is the picture the option sends, as Play weighs the versions of a
// title against each other.
func (each deliveryOption) delivered() delivered {
	return delivered{kept: each.kind != deliverLive, hdr: each.shown != "sdr", pixels: each.width * each.height, asStored: each.kind == deliverFile}
}

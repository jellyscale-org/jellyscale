package playback

import (
	"slices"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// Each gate says whether the device is sent a version one way, and when it is
// not, why. The plan lists the reasons; the menu Preview publishes and Play ask
// the same gates, so they try the ways the plan permits and no others.

// fileFor is the range the device shows the copy in when it plays the copy as
// it is with the tracks picked (or the version's marked original track when
// picks allow it), else why it does not.
func (device Device) fileFor(version collection.Version, found collection.Copy, picks trackPicks) (shown, why string) {
	shown, _, why = device.fileForTransform(version, found, picks)
	return shown, why
}

// fileForTransform is fileFor with the selected client-side Dolby Vision
// transformation label ("" for unmodified native/standard Direct Play).
func (device Device) fileForTransform(version collection.Version, found collection.Copy, picks trackPicks) (shown, transform, why string) {
	shown, transform, why = device.fileFactWith(version, found, picks.audio, !picks.skipOriginal)
	if why != "" || picks.audio.ID == "" {
		return shown, transform, why
	}
	played, _ := defaultAudio(version)
	if because := unavailableBecause(device, version.ID, "", picks.audio, played.ID); because != "" {
		return "", "", because
	}
	return shown, transform, ""
}

// fileFact is playsAsItIs with its reason: the range the device shows the copy
// in when it plays the copy as it is with sound (the original when known and
// not skipped by a silent default report, else the file's default), else why it
// does not.
func (device Device) fileFact(version collection.Version, found collection.Copy, sound collection.Track) (shown, why string) {
	shown, _, why = device.fileFactTransform(version, found, sound)
	return shown, why
}

// fileFactTransform is fileFact with the selected client-side Dolby Vision
// transformation label ("" for unmodified native/standard Direct Play).
func (device Device) fileFactTransform(version collection.Version, found collection.Copy, sound collection.Track) (shown, transform, why string) {
	return device.fileFactWith(version, found, sound, !defaultSkipOriginal(device, version))
}

func (device Device) fileFactWith(version collection.Version, found collection.Copy, sound collection.Track, useOriginal bool) (shown, transform, why string) {
	switch {
	case !slices.Contains(device.Delivery, "file") || !device.playsContainer(found.Container):
		return "", "", "container-not-played"
	case device.cannot(version.ID, ""):
		return "", "", "failed-on-device"
	case found.Reading.Picture == nil:
		return "", "", "no-picture"
	case device.misreads(found):
		return "", "", "player-misreads-file"
	}
	if sound.ID == "" {
		played, _ := defaultAudio(version)
		if useOriginal {
			if orig, ok := originalAudio(version); ok && orig.ID != played.ID {
				if playable, ok := fileOriginalAudio(device, version, played.ID, orig); ok {
					sound = playable
				} else if _, copyWhy := device.copyFact(version, found); copyWhy == "" {
					return "", "", "sound-not-played"
				}
			}
		}
		if sound.ID == "" {
			sound = played
		}
	}
	if sound.ID != "" && (device.cannot(version.ID, sound.ID) || !device.playsAudio(sound)) {
		return "", "", "sound-not-played"
	}
	if shown, transform, ok := device.directPlayVideo(version.ID, found.Container, *found.Reading.Picture); ok {
		return shown, transform, ""
	}
	if !device.holds(found.Reading.Picture.Width, found.Reading.Picture.Height) {
		return "", "", pictureLimit
	}
	return "", "", "picture-not-played"
}

// copyGate is why the picture is not copied over HLS to the device, whatever the
// film's keyframes are, and the range the device shows it in over HLS when it is:
// the device takes HLS, has not failed on the version, and shows the picture.
func (device Device) copyGate(version collection.Version, found collection.Copy) (shown, why string) {
	picture := found.Reading.Picture
	switch {
	case !slices.Contains(device.Delivery, "hls"):
		return "", "hls-not-offered"
	case device.cannot(version.ID, ""):
		return "", "failed-on-device"
	case picture == nil:
		return "", "no-picture"
	}
	if shown = shownOverHLS(device, *picture); shown == "" {
		if !device.holds(picture.Width, picture.Height) {
			return "", pictureLimit
		}
		return "", "picture-not-played"
	}
	return shown, ""
}

// copyFact is what the picture is copied over HLS from, or why it cannot be:
// the copyGate, and the film's keyframes cutting a copy of it.
func (device Device) copyFact(version collection.Version, found collection.Copy) (*copySource, string) {
	shown, why := device.copyGate(version, found)
	if why != "" {
		return nil, why
	}
	return copySourceOf(version, found, shown, found.Keyframes, found.VideoEndTicks)
}

// copySourceOf is the copy of the version's picture cut on a keyframe index
// and the end of its picture, or why none can be: the engine copies no picture
// of that kind, the index is empty, or its keyframes make no playlist.
func copySourceOf(version collection.Version, found collection.Copy, shown string, keyframes []int64, end int64) (*copySource, string) {
	source := spec.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		RunTimeTicks: lengthOf(version) * ticksPerMs, Streams: found.Reading.Streams(), Keyframes: keyframes, VideoEnd: end}
	switch {
	case !source.CanCopyPicture():
		return nil, "picture-not-copyable"
	case len(keyframes) == 0:
		return nil, "no-keyframe-index"
	}
	layout, cut := spec.CopyLayout(keyframes, end-keyframes[0])
	if !cut {
		return nil, "keyframes-not-cuttable"
	}
	return &copySource{source: source, keyframes: keyframes, end: end, layout: layout, picture: *found.Reading.Picture, shown: shown}, ""
}

// soundKind says whether the copy sends the sound as it is (remux) or converted
// (audio conversion), as the conversion Play makes of it does: a track the device
// plays over HLS is still converted when the master playlist cannot name it or
// its rate is too high to copy. A film without sound has nothing to convert. It
// asks the engine only whether the sound is copied: the conversion's digest and
// spec cost a pass over every keyframe, and the plan has no use for them.
func (cut *copySource) soundKind(device Device, version collection.Version, found collection.Copy) deliveryKind {
	choice := device.soundToSend(version, found, trackPicks{skipOriginal: defaultSkipOriginal(device, version)}, cut.source.DefaultAudio(), 0)
	if choice.track.ID != "" && !cut.source.CopiesAudio(choice.copyParams(compact(found.ID))) {
		return deliverAudio
	}
	return deliverRemux
}

// reencodeFact is why the picture is not re-encoded for the device at all, ""
// when some picture kind may be: a device that takes HLS, a film whose colours
// the carried-over filters can map, and a length to cut a grid over.
func (device Device) reencodeFact(version collection.Version, found collection.Copy) string {
	picture := found.Reading.Picture
	switch {
	case picture == nil:
		return "no-picture"
	case !slices.Contains(device.Delivery, "hls"):
		return "hls-not-offered"
	case picture.HasNoBaseLayerDolbyVision():
		return "no-base-layer"
	case !reencodeLengthKnown(picture, version, found):
		return "length-unknown"
	}
	return ""
}

// reencodeTargets are the picture kinds a film may be re-encoded to, HDR before
// SDR as Play takes them: 10-bit HDR in the film's own range when it has one that
// can be kept, in each of the engine's HDR codecs, then H.264 SDR.
func reencodeTargets(picture media.Picture) []reencodeTarget {
	codecs := spec.HDRCodecs()
	targets := make([]reencodeTarget, 0, 1+len(codecs))
	if shown, transfer, ok := hdrReencodeTarget(picture); ok {
		for _, codec := range codecs {
			targets = append(targets, reencodeTarget{codec: codec, shown: shown, transfer: transfer})
		}
	}
	return append(targets, sdrTarget)
}

// targetFact is why the picture is not re-encoded to target for the device, ""
// when it is: a kind the device failed on is withheld, and one no box of the
// device's takes is not offered.
func (device Device) targetFact(picture media.Picture, target reencodeTarget, failures reencodeFailures, hasHDR bool) string {
	switch {
	case failures.withholds(target.codec, target.shown, hasHDR):
		return "withheld-after-failure"
	case !device.fitsAnyReencodeBox(picture, target.codec, target.shown):
		return "no-box-fits"
	}
	return ""
}

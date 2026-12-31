package playback

import (
	"context"

	"jellyscale/internal/collection"
	"jellyscale/internal/spec"
)

// preferredBesideDefault is the track of the wanted language a copy of the
// picture would send in place of the file's default. There is none where the
// default meets the wish as well: only an exact language beats its base.
func preferredBesideDefault(device Device, version collection.Version, found collection.Copy, wanted string) (collection.Track, bool) {
	track, ok := preferredConvertedAudio(device, version, found, wanted)
	if !ok {
		return collection.Track{}, false
	}
	played, hasDefault := defaultAudio(version)
	if !hasDefault {
		return track, true
	}
	if track.ID == played.ID {
		return collection.Track{}, false
	}
	wish, _ := languagePriority(track, wanted)
	if met, matches := languagePriority(played, wanted); matches && !specialSound(played) && met <= wish {
		return collection.Track{}, false
	}
	return track, true
}

// copyForPreferredAudio turns a version that plays as its file, on a player that
// can't choose a sound inside one, into a copy of its picture with the preferred
// language's sound. The file stays on the candidate, for where no worker takes
// the copy; where no copy can be made, the candidate is left as it was.
func (service *Service) copyForPreferredAudio(ctx context.Context, request Request, each *candidate) error {
	if each.refusal != "" || each.conversion != nil || request.PreferredAudioLanguage == "" ||
		request.AudioTrackID != nil || request.Device.File.ChoosesAudio {
		return nil
	}
	if _, ok := preferredBesideDefault(request.Device, each.version, each.copy, request.PreferredAudioLanguage); !ok {
		return nil
	}
	trial := *each
	trial.hintAudio = false
	if trial.hintSubtitle {
		trial.clearHintSubtitle() // chosen for the file; the copy chooses its own
	}
	softPicksConverted(request, &trial)
	if !trial.hintAudio || !trial.carriesSubtitle() {
		return nil
	}
	var converted *conversion
	if request.MaxBitrate == 0 {
		var err error
		if converted, err = service.converts(ctx, request.Device, each.version, each.copy, trial.picks); err != nil {
			return err
		}
	} else {
		cut, err := service.copyOf(ctx, request.Device, each.version, each.copy)
		if err != nil {
			return err
		}
		width, _, _ := spec.CapBox(request.MaxBitrate, convertedAudioBitrate)
		// The wish makes this copy, not the cap, so the cap is no reason for it.
		if converted, err = cut.under(request.Device, each.version, each.copy, trial.picks,
			capAsk{request.MaxBitrate, width, each.copy.Peak, false}); err != nil {
			return err
		}
	}
	if converted == nil || !converted.soundPlays(request.Device) {
		return nil
	}
	file := *each
	trial.otherwise, trial.conversion = &file, converted
	trial.shown, trial.transform = "", ""
	if trial.webVTT == nil {
		trial.offerWebVTT()
	}
	passedOver(ctx, each.version.ID, "file", "preferred-language")
	*each = trial
	return nil
}

package playback

import "jellyscale/internal/collection"

// bitmapTracks is the picture subtitles of the film's own file that an app that
// listed bitmap cues is given as cues, each by its id with its stream in the
// checked copy. One that could not be read, or is in a file beside the film, is
// not, and an app that did not list them is given none.
func bitmapTracks(device Device, version collection.Version, copy collection.Copy) map[string]int {
	if !device.drawsBitmapCues() {
		return nil
	}
	var cues map[string]int
	for _, track := range version.Tracks {
		if track.Kind != "subtitle" || !track.Image || track.Beside {
			continue
		}
		stream, ok := copyTrack(copy, track)
		if !ok || !stream.Image || stream.Unreadable {
			continue
		}
		if cues == nil {
			cues = map[string]int{}
		}
		cues[track.ID] = stream.Index
	}
	return cues
}

// carriesSubtitle says a conversion sends the subtitle the Play picked: as cues,
// which need no worker for the Play, or as WebVTT where the app takes it.
func (each *candidate) carriesSubtitle() bool {
	if each.picks.subtitle.ID == "" {
		return true
	}
	if _, cues := each.bitmap[each.picks.subtitle.ID]; cues {
		return true
	}
	return !each.refusesWebVTT && each.picks.webVTTCarries()
}

// markCues lists the picture subtitles the app is given as cues: none is in the
// file for the player to pick, nor a WebVTT track, and each has its link.
func markCues(subtitles []TrackSent, bitmap map[string]int) {
	for at, sent := range subtitles {
		if _, cues := bitmap[sent.TrackID]; cues {
			subtitles[at] = TrackSent{TrackID: sent.TrackID, Delivery: "bitmap-cues"}
		}
	}
}

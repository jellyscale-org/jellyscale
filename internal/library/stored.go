package library

import (
	"slices"
	"strings"

	"jellyscale/internal/media"
)

// StoredTrack gives a track stored before languages had one form the language,
// and for a file beside a film the title, that reading it now would give. video
// is the key of the copy the file is beside.
func StoredTrack(video string, track media.Track) media.Track {
	stored := track.Language
	track.Language = NormalizeLanguage(stored)
	if !track.Beside {
		return track
	}
	name, ok := parseBesideName(video, track.Key)
	if !ok {
		return track
	}
	switch {
	case track.Kind == "audio":
		return storedSound(video, track, stored, name)
	case track.Codec == "dvd_subtitle": // Its language is the .idx's.
		track.Title = name.Title
	default:
		track.Language, track.Title = name.Language, name.Title
	}
	return track
}

// storedSound keeps what a sound file says of itself, and takes from its name
// what was, or now would be, taken from it.
func storedSound(video string, track media.Track, stored string, name subtitleName) media.Track {
	// "mo" and "sh" in a name were stored without their region or script.
	shortened := stored == "ron" && name.Language == "ron-MD" || stored == "srp" && name.Language == "srp-Latn"
	if track.Language == "" || shortened {
		track.Language = name.Language
	}
	if track.Title == "" || titleOfName(video, track.Key, track.Title) {
		track.Title = name.Title
	}
	return track
}

// titleOfName says whether a title is one an earlier reader could have made of
// the file's name: its words that are no mark, less at most the one it took for
// the language.
func titleOfName(video, beside, title string) bool {
	words, _ := besideWords(video, beside)
	words = slices.DeleteFunc(words, func(word string) bool {
		return slices.Contains([]string{"default", "forced", "foreign", "cc", "hi", "sdh"}, strings.ToLower(word))
	})
	if title == strings.Join(words, " ") {
		return true
	}
	for taken := range words {
		if title == strings.Join(slices.Delete(slices.Clone(words), taken, taken+1), " ") {
			return true
		}
	}
	return false
}

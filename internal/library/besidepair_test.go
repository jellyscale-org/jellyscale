package library

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// vobSubIndex is an index with a track for each language named, in that order,
// each with the lines a ripper writes after it.
func vobSubIndex(languages ...string) []byte {
	index := "# VobSub index file, v7 (do not modify this line!)\nsize: 720x480\n"
	for at, language := range languages {
		index += fmt.Sprintf("\nid: %s, index: %d\n# Decomment next line to activate alternative name in DirectVobSub\ntimestamp: 00:00:00:200, filepos: 000000000\n", language, at)
	}
	return []byte(index)
}

// pairTracks are the tracks read from an index with the name key beside film.mkv,
// and their languages. Each is at the place in the pair that its number says.
func pairTracks(t *testing.T, key string, index []byte) (found BesideTracks, languages []string) {
	t.Helper()
	files, object := written(t, key, index)
	found, err := ReadBeside(context.Background(), files, "film.mkv", Beside{File: object})
	if err != nil {
		t.Fatal(err)
	}
	for at, track := range found.Tracks {
		if track.PairPosition != at || track.Index != at {
			t.Errorf("track %d is at place %d of the pair and has index %d, want both %[1]d", at, track.PairPosition, track.Index)
		}
		languages = append(languages, track.Language)
	}
	return found, languages
}

// Each id line of an index is a track, at the place it has in the index, whether
// or not the reader knows the language it names: a track after one it doesn't
// know is still the pair's track at its place.
func TestEachIdLineOfAVobSubIndexIsATrackAtItsPlaceWhateverItsLanguage(t *testing.T) {
	_, languages := pairTracks(t, "film.idx", vobSubIndex("en", "", "unknown", "de", "--", "en"))
	if want := []string{"eng", "", "", "deu", "", "eng"}; !slices.Equal(languages, want) {
		t.Errorf("the tracks of the index are in %q, want %q", languages, want)
	}
}

// What an index says of a track's language wins, and the name of the file fills
// what the index leaves out; a name's flags are every track's.
func TestTheNameOfAVobSubFileGivesTheLanguageItsIndexLeavesOut(t *testing.T) {
	found, languages := pairTracks(t, "film.fr.forced.idx", vobSubIndex("en", "--", "und", "de", ""))
	if want := []string{"eng", "fra", "fra", "deu", "fra"}; !slices.Equal(languages, want) {
		t.Errorf("the tracks of the index are in %q, want %q", languages, want)
	}
	for at, track := range found.Tracks {
		if !track.Forced {
			t.Errorf("track %d of a pair named as forced is not forced", at)
		}
	}
}

// An index lists as many languages as the limit, and says when it names more.
func TestAVobSubIndexOfMoreLanguagesThanTheLimitIsCutAndSaysSo(t *testing.T) {
	for _, test := range []struct {
		languages int
		limits    []string
	}{{maxPairLanguages, nil}, {maxPairLanguages + 1, []string{"languages"}}} {
		found, _ := pairTracks(t, "film.idx", vobSubIndex(slices.Repeat([]string{"fr"}, test.languages)...))
		if len(found.Tracks) != maxPairLanguages || !slices.Equal(found.Limits, test.limits) {
			t.Errorf("an index of %d languages is read as %d tracks with the limits %q, want %d with %q",
				test.languages, len(found.Tracks), found.Limits, maxPairLanguages, test.limits)
		}
	}
}

// A byte order mark that an editor puts before an index belongs to no line, so
// whatever the first line says still counts.
func TestAByteOrderMarkBeforeAVobSubIndexHidesNothingOfItsFirstLine(t *testing.T) {
	const byteOrderMark = "\xef\xbb\xbf"
	_, languages := pairTracks(t, "film.idx", []byte(byteOrderMark+"id: en, index: 0\n\nid: de, index: 1\n"))
	if want := []string{"eng", "deu"}; !slices.Equal(languages, want) {
		t.Errorf("an index whose first line is a track is read as %q, want %q", languages, want)
	}
	sized, _ := pairTracks(t, "film.idx", []byte(byteOrderMark+"size: 720x480\nid: en, index: 0\n"))
	if got := sized.Tracks[0]; got.Width != 720 || got.Height != 480 {
		t.Errorf("an index whose first line is its size gives a track of %dx%d, want 720x480", got.Width, got.Height)
	}
}

package collection

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"jellyscale/internal/media"
)

// said is what a version tells of a track's original language, and who says so.
func said(track Track) string {
	if track.Original == nil {
		return fmt.Sprintf("unknown (source %q)", track.OriginalSource)
	}
	return fmt.Sprintf("original %v (source %q)", *track.Original, track.OriginalSource)
}

// A film's own marks are what a version says of its sound tracks. A track the
// file marks original is, and one it marks a dub is not. Once the file marks a
// sound track original, the sound tracks it leaves unmarked are not original
// either; a file that marks nothing, or only a dub, leaves them unknown. A
// subtitle track is never either.
func TestAVersionSaysWhichSoundTracksAreOriginalFromTheFilesMarks(t *testing.T) {
	original, dub := true, false
	sound := func(mark *bool) media.Track { return media.Track{Kind: "audio", Codec: "aac", Original: mark} }
	subtitle := media.Track{Kind: "subtitle", Codec: "subrip", Text: true}
	const (
		unknown       = `unknown (source "")`
		isOriginal    = `original true (source "file")`
		isNotOriginal = `original false (source "file")`
	)

	for _, test := range []struct {
		name   string
		tracks []media.Track
		want   []string
	}{
		{"nothing is marked", []media.Track{sound(nil), sound(nil), subtitle}, []string{unknown, unknown, unknown}},
		{"one sound track is marked original", []media.Track{sound(&original), sound(nil), sound(nil), subtitle},
			[]string{isOriginal, isNotOriginal, isNotOriginal, unknown}},
		{"the original is not the first", []media.Track{sound(nil), sound(&original)}, []string{isNotOriginal, isOriginal}},
		{"two sound tracks are marked original", []media.Track{sound(&original), sound(nil), sound(&original)},
			[]string{isOriginal, isNotOriginal, isOriginal}},
		{"only a dub is marked", []media.Track{sound(&dub), sound(nil), sound(nil), subtitle}, []string{isNotOriginal, unknown, unknown, unknown}},
		{"an original and a dub are marked", []media.Track{sound(&dub), sound(&original), sound(nil)},
			[]string{isNotOriginal, isOriginal, isNotOriginal}},
		{"a film with no sound", []media.Track{subtitle}, []string{unknown}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stored, err := json.Marshal(media.Reading{Tracks: test.tracks})
			if err != nil {
				t.Fatal(err)
			}
			version := readVersion("version", "list", nil, stored, nil)
			var got []string
			for _, track := range version.Tracks {
				got = append(got, said(track))
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("the tracks say %q, want %q", got, test.want)
			}
		})
	}
}

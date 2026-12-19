//go:build integration

package collection_test

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"jellyscale/internal/collection"
)

const originalSoundsKey = "Marked (2001).mkv"

// withOriginalSounds is a deployment that has read a film whose file marks its
// first sound track original and its second a dub, leaves its third unmarked
// and has a subtitle track, with a sound file beside it that is marked original
// too. It returns the film's title.
func withOriginalSounds(t *testing.T) (deploy *rig, title string) {
	t.Helper()
	cues := madeText(t, "cues.srt", "1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n")
	film := madeFilm(t, ".mkv", slices.Concat(picture("320x180", "2"), tone("2"), tone("2"), tone("2"), []string{"-i", cues,
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a", "-map", "4:s", "-c:v", "libx264", "-preset", "ultrafast",
		"-c:a", "aac", "-c:s", "srt", "-disposition:a:0", "original", "-disposition:a:1", "dub"})...)
	beside := madeFilm(t, ".mka", slices.Concat(tone("1"), []string{"-c:a", "ac3", "-disposition:a:0", "original"})...)

	deploy = newRig(t)
	deploy.disk("films")
	deploy.put("films", originalSoundsKey, film)
	deploy.put("films", "Marked (2001).it.mka", beside)
	deploy.startOn()
	deploy.awaitRead("films", originalSoundsKey)
	deploy.sidesChecked(1)
	title, _ = deploy.sidedCopy()
	return deploy, title
}

// What a version says of the tracks of the film withOriginalSounds reads, with
// its marks and without them.
var (
	saidWithMarks = []string{
		"audio beside false: original true from file",
		"audio beside false: original false from file",
		"audio beside false: original false from file",
		"subtitle beside false: unknown",
		"audio beside true: unknown",
	}
	saidWithoutMarks = []string{
		"audio beside false: unknown",
		"audio beside false: unknown",
		"audio beside false: unknown",
		"subtitle beside false: unknown",
		"audio beside true: unknown",
	}
	storedWithMarks = []string{"audio original", "audio dub", "audio silent", "subtitle silent"}
)

// storedMarks are what the file said of each stored track: original, dub or
// nothing.
func storedMarks(tracks []trackFact) []string {
	var marks []string
	for _, track := range tracks {
		switch {
		case track.Original == nil:
			marks = append(marks, track.Kind+" silent")
		case *track.Original:
			marks = append(marks, track.Kind+" original")
		default:
			marks = append(marks, track.Kind+" dub")
		}
	}
	return marks
}

// answers are what a title's version says of each track, in its order.
func answers(t *testing.T, deploy *rig, title string) []string {
	t.Helper()
	versions, err := collection.Versions(context.Background(), deploy.pool("", ""), title)
	if err != nil || len(versions) != 1 || versions[0].State != "read" {
		t.Fatalf("the versions are %+v (%v), want the one film read", versions, err)
	}
	var found []string
	for _, track := range versions[0].Tracks {
		answer := "unknown"
		if track.Original != nil {
			answer = fmt.Sprintf("original %v from %s", *track.Original, track.OriginalSource)
		}
		found = append(found, fmt.Sprintf("%s beside %v: %s", track.Kind, track.Beside, answer))
	}
	return found
}

// A reading keeps only what the film's file says of each of its sound tracks,
// and what a version says of them follows from it. A sound file beside the film
// is its own file: it says nothing, though it carries a mark itself.
func TestAFilmsOriginalMarksAreStoredAsItsFileSaysAndAnsweredPerSoundTrack(t *testing.T) {
	deploy, title := withOriginalSounds(t)

	if got := storedMarks(deploy.awaitRead("films", originalSoundsKey).tracks(t).Tracks); !slices.Equal(got, storedWithMarks) {
		t.Errorf("the stored tracks are %q, want %q", got, storedWithMarks)
	}
	if got := answers(t, deploy, title); !slices.Equal(got, saidWithMarks) {
		t.Errorf("the version's tracks say\n%q\nwant\n%q", got, saidWithMarks)
	}
}

// A film read before marks were kept says nothing of its sound tracks until it
// is read again, and is read again with the identities its tracks had.
func TestAFilmReadBeforeMarksWereKeptSaysNothingUntilItIsReadAgain(t *testing.T) {
	deploy, title := withOriginalSounds(t)
	first := deploy.awaitRead("films", originalSoundsKey)

	// As the reader before marks were kept stored it: no track has a mark.
	deploy.exec(`UPDATE readings SET tracks = jsonb_set(tracks, '{tracks}',
		(SELECT jsonb_agg(track - 'original') FROM jsonb_array_elements(tracks->'tracks') AS track)) WHERE id::text = $1`, first.ID)
	if got := answers(t, deploy, title); !slices.Equal(got, saidWithoutMarks) {
		t.Fatalf("a film read before marks were kept says\n%q\nwant\n%q", got, saidWithoutMarks)
	}

	// Version 4 was the last reader that did not keep marks.
	deploy.exec("UPDATE readings SET reader = 4, attempts = 0, retry_at = NULL WHERE id::text = $1", first.ID)
	deploy.awaitReread(first.ID, strconv.Itoa(collection.ReaderVersion))
	again := deploy.awaitRead("films", originalSoundsKey)
	if again.TrackList != first.TrackList || first.TrackList == "" {
		t.Errorf("a reread that finds the marks got track list %q, want %q kept", again.TrackList, first.TrackList)
	}
	if got := storedMarks(again.tracks(t).Tracks); !slices.Equal(got, storedWithMarks) {
		t.Errorf("the tracks read again are %q, want %q", got, storedWithMarks)
	}
	if got := answers(t, deploy, title); !slices.Equal(got, saidWithMarks) {
		t.Errorf("the film read again says\n%q\nwant\n%q", got, saidWithMarks)
	}
}

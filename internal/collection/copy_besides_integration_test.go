//go:build integration

package collection_test

import (
	"context"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/testenv"
)

// A playback binds a pick of a track beside the film from its copy, so the copy
// carries the files beside it. Of what they list, only a text subtitle can be
// picked, and it is the engine's own stream, under the number the engine knows
// it by, that the pick is bound to.
func TestACopyBindsAPickOfATextSubtitleFileBesideItAndNothingElseBesideIt(t *testing.T) {
	index, pictures := testenv.VobSub(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20})
	index = append(index, []byte("\nid: de, index: 1\ntimestamp: 00:00:00:200, filepos: 000000000\n")...)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", sidedFilm, smallFilm(t, ".mkv", "red"))
	deploy.put("films", "sides/Sided (2001).idx", index)
	deploy.put("films", "sides/Sided (2001).sub", pictures)
	deploy.put("films", "sides/Sided (2001).fr.srt", sideCue)
	deploy.put("films", "sides/Sided (2001).it.mka", madeFilm(t, ".mka", append(tone("1"), "-c:a", "ac3")...))
	deploy.startOn()
	deploy.awaitRead("films", sidedFilm)
	deploy.sidesChecked(3)
	title, source := deploy.sidedCopy()
	pool, ctx := deploy.pool("", ""), context.Background()

	versions, err := collection.Versions(ctx, pool, title)
	if err != nil || len(besideOf(versions)) != 4 {
		t.Fatalf("listed beside the film: %+v, %v; want four tracks", besideOf(versions), err)
	}
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("the title's copies: %+v, %v; want one", copies, err)
	}
	playable, found, err := (&library.Sources{Pool: pool, Made: "made"}).Source(ctx, title, source)
	if err != nil || !found {
		t.Fatalf("the engine's source: %v, found %v", err, found)
	}
	text := slices.IndexFunc(playable.Streams, func(stream media.MediaStream) bool { return stream.IsExternal && stream.Codec == "subrip" })
	if text < 0 {
		t.Fatalf("the engine is given no text subtitle file beside the film: %+v", playable.Streams)
	}

	var bound []string
	for _, listed := range besideOf(versions) {
		track, ok := copies[0].Besides.TextTrack(listed.ID)
		if !ok {
			continue
		}
		bound = append(bound, listed.Language+" "+listed.Codec)
		if track.Index != playable.Streams[text].Index {
			t.Errorf("the pick of %s is bound to number %d, the engine's own is %d", listed.ID, track.Index, playable.Streams[text].Index)
		}
	}
	if want := []string{"fra subrip"}; !slices.Equal(bound, want) {
		t.Errorf("a pick binds to %q of the four tracks beside the film, want %q", bound, want)
	}
}

// A copy whose files beside it were stored in a shape that does not decode is
// played without them: what part of it decoded never binds a pick.
func TestACopyWhoseStoredFilesBesideItDoNotDecodeBindsNoPickToThem(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", sidedFilm, smallFilm(t, ".mkv", "red"))
	deploy.put("films", "sides/Sided (2001).fr.srt", sideCue)
	deploy.startOn()
	deploy.awaitRead("films", sidedFilm)
	deploy.sidesChecked(1)
	title, _ := deploy.sidedCopy()
	pool, ctx := deploy.pool("", ""), context.Background()
	versions, err := collection.Versions(ctx, pool, title)
	if err != nil || len(besideOf(versions)) != 1 {
		t.Fatalf("listed beside the film: %+v, %v; want one track", besideOf(versions), err)
	}
	pick := besideOf(versions)[0].ID
	bound := func() bool {
		t.Helper()
		copies, _, err := collection.Copies(ctx, pool, title)
		if err != nil || len(copies) != 1 {
			t.Fatalf("the title's copies: %+v, %v; want one", copies, err)
		}
		_, ok := copies[0].Besides.TextTrack(pick)
		return ok
	}
	if !bound() {
		t.Fatal("a pick of the text subtitle file beside the film binds to nothing before its facts are spoilt")
	}
	// A language that is a number, in a file that otherwise says what it says.
	deploy.exec(`UPDATE readings r SET tracks = jsonb_set(r.tracks, '{tracks,0,language}', '7')
		FROM side_files s WHERE s.reading_id = r.id`)
	if bound() {
		t.Error("a pick binds to a file whose stored facts do not decode")
	}
}

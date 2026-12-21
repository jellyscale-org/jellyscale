//go:build integration

package collection_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/testenv"
)

// previousRelease is the version of the reader that came before the one that
// lists every language of a VobSub index, whose readings an upgrade finds.
const previousRelease = 6

// A VobSub pair whose languages the release before could not all list, or none
// of them, is read again once after an upgrade though its files are as they
// were, and lists every language then. The stored readings are what that release
// left: the pair it listed one language of, and the pair it concluded names no
// track.
func TestAnUpgradeReadsAVobSubPairAgainThatTheReleaseBeforeListedTooFewLanguagesOf(t *testing.T) {
	const listed, concluded = "sides/Sided (2001).idx", "sides/Sided (2001).es.idx"
	trackOf := func(language string, at int) []byte {
		return fmt.Appendf(nil, "\nid: %s, index: %d\ntimestamp: 00:00:00:200, filepos: 000000000\n", language, at)
	}
	index, pictures := testenv.VobSub(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20})
	// The index of the first pair names English, a language it leaves out, one it
	// has no code for, and German. The second names the last two only.
	named := slices.Concat(index, trackOf("", 1), trackOf("unknown", 2), trackOf("de", 3))
	nameless := slices.Concat(bytes.Replace(index, []byte("id: en,"), []byte("id: ,"), 1), trackOf("unknown", 1))
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", sidedFilm, smallFilm(t, ".mkv", "red"))
	deploy.put("films", listed, named)
	deploy.put("films", "sides/Sided (2001).sub", pictures)
	deploy.put("films", concluded, nameless)
	deploy.put("films", "sides/Sided (2001).es.sub", pictures)
	worker := deploy.startOn()
	deploy.awaitRead("films", sidedFilm)
	deploy.sidesChecked(2)
	title, _ := deploy.sidedCopy()
	pool, ctx := deploy.pool("", ""), context.Background()
	languages := func() []string {
		t.Helper()
		versions, err := collection.Versions(ctx, pool, title)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, track := range besideOf(versions) {
			if _, err := collection.LookUpTrack(ctx, pool, title, track.ID); err != nil {
				t.Errorf("looking up the listed track %s: %v", track.ID, err)
			}
			found = append(found, track.Language)
		}
		slices.Sort(found)
		return found
	}
	// The name of the second pair gives the language its index leaves out.
	every := []string{"", "", "deu", "eng", "spa", "spa"}
	if found := languages(); !slices.Equal(found, every) {
		t.Fatalf("the pairs list the languages %q, want %q", found, every)
	}

	// The upgrade: every replica stops, and the readings are as the release before stored them.
	worker.Terminate()
	worker.ExitCode(t)
	deploy.exec(`UPDATE readings r SET reader = $1, claimed_reader = $1, track_list_id = gen_random_uuid(),
			tracks = jsonb_set(r.tracks, '{tracks}', jsonb_build_array(r.tracks -> 'tracks' -> 0))
		FROM side_files s WHERE s.reading_id = r.id AND s.key = $2`, previousRelease, listed)
	deploy.exec("UPDATE side_files SET numbers = numbers[1:1] WHERE key = $1", listed)
	deploy.exec(`UPDATE readings r SET state = 'failed', reason = 'not-a-video', reader = $1, claimed_reader = $1,
			track_list_id = NULL, tracks = NULL
		FROM side_files s WHERE s.reading_id = r.id AND s.key = $2`, previousRelease, concluded)
	deploy.exec("UPDATE side_files SET numbers = '{}' WHERE key = $1", concluded)
	if found, want := languages(), []string{"eng"}; !slices.Equal(found, want) {
		t.Fatalf("the readings the release before left list %q, want %q", found, want)
	}

	deploy.startOn()
	deploy.awaitNumber("both pairs to be read again", 2, `SELECT count(*) FROM side_files s JOIN readings r ON r.id = s.reading_id
		WHERE s.partner_key <> '' AND r.state = 'read' AND r.reader = $1`, collection.ReaderVersion)
	if found := languages(); !slices.Equal(found, every) {
		t.Errorf("after the upgrade the pairs list the languages %q, want %q", found, every)
	}
	if numbered := deploy.number("SELECT sum(cardinality(numbers))::int FROM side_files"); numbered != len(every) {
		t.Errorf("%d tracks beside the film have a number for the engine, want %d", numbered, len(every))
	}
}

//go:build integration

package collection_test

// What a viewer's lists and the engine are given of the files beside a film.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
)

const sidedFilm = "sides/Sided (2001).mkv"

func (deploy *rig) sidedCopy() (title, source string) {
	deploy.t.Helper()
	row := rowsOf[struct {
		Title  string `db:"title"`
		Source string `db:"source"`
	}](deploy.t, deploy.db.Name, "SELECT item_id::text AS title, id::text AS source FROM media_sources WHERE state = 'present'")[0]
	return row.Title, row.Source
}

func besideOf(versions []collection.Version) []collection.Track {
	var found []collection.Track
	for _, version := range versions {
		for _, track := range version.Tracks {
			if track.Beside {
				found = append(found, track)
			}
		}
	}
	return found
}

// besideStates is what is held of the files beside films and of their readings.
func (deploy *rig) besideStates() string {
	deploy.t.Helper()
	return rowsOf[struct {
		State string `db:"state"`
	}](deploy.t, deploy.db.Name, `SELECT string_agg(line, ';' ORDER BY line) AS state FROM (
		SELECT 'reading ' || id::text || ' ' || xmin::text AS line FROM readings
		UNION ALL SELECT 'beside ' || key || ' ' || xmin::text FROM side_files) AS lines`)[0].State
}

func TestATrackBesideAFilmIsItsOwnFilesAndIsRefusedOnceThatChanges(t *testing.T) {
	deploy := newRig(t)
	films := deploy.disk("films")
	deploy.put("films", sidedFilm, smallFilm(t, ".mkv", "red"))
	deploy.put("films", "sides/Sided (2001).en.srt", sideCue)
	worker := deploy.startOn()
	deploy.awaitRead("films", sidedFilm)
	deploy.sidesChecked(1)
	title, source := deploy.sidedCopy()
	pool, ctx := deploy.pool("", ""), context.Background()

	versions, err := collection.Versions(ctx, pool, title)
	if err != nil || len(besideOf(versions)) != 1 {
		t.Fatalf("versions %+v, %v; want one track beside the film", versions, err)
	}
	listed := besideOf(versions)[0]
	if found, err := collection.LookUpTrack(ctx, pool, title, listed.ID); err != nil || found != listed {
		t.Fatalf("looking up the listed track: %+v, %v", found, err)
	}

	// Wait for the initial reader work and proactive subtitle watermark before
	// snapshotting xmin so an unchanged rescan is not blamed for startup writes.
	deploy.awaitReadersAtRest()
	deploy.awaitNumber("beside subtitle prepared", 1, `SELECT count(*) FROM side_files s
		JOIN media_sources m ON m.id = s.media_source_id
		WHERE s.key = 'sides/Sided (2001).en.srt'
			AND s.prepared_token = s.checked_token AND s.prepared_etag = m.object_etag`)
	before := deploy.besideStates()
	deploy.scan(worker)
	if after := deploy.besideStates(); after != before {
		t.Errorf("an unchanged rescan wrote of the files beside films:\n%s\n%s", before, after)
	}

	release := deploy.holdScans()
	_, checked := deploy.sideTokens()
	// A read pinned to a version the file was never checked at is late.
	if err := collection.UncheckBeside(ctx, pool, source, "sides/Sided (2001).en.srt", "older"); err != nil {
		t.Fatal(err)
	}
	if _, now := deploy.sideTokens(); now != checked {
		t.Errorf("a late failed read unchecked the file: %q, then %q", checked, now)
	}

	worker.Terminate()
	worker.ExitCode(t)
	if err := collection.UncheckBeside(ctx, pool, source, "sides/Sided (2001).en.srt", checked); err != nil {
		t.Fatal(err)
	}
	if _, err := collection.LookUpTrack(ctx, pool, title, listed.ID); !errors.Is(err, collection.ErrBeingChecked) {
		t.Errorf("a track of an unchecked file: %v; want being-checked", err)
	}
	if versions, err := collection.Versions(ctx, pool, title); err != nil || len(besideOf(versions)) != 0 {
		t.Errorf("an unchecked file is still listed: %+v, %v", versions, err)
	}

	deploy.put("films", "sides/Sided (2001).en.srt", append(slices.Clone(sideCue), '\n'))
	restamp(t, films.folder, "sides/Sided (2001).en.srt")
	release()
	deploy.startOn()
	deploy.sidesChecked(1)
	eventually(t, "the old identity to be gone", func() (bool, string) {
		_, err := collection.LookUpTrack(ctx, pool, title, listed.ID)
		return errors.Is(err, collection.ErrTrackGone), errorText(err)
	})
}

func errorText(err error) string {
	if err == nil {
		return "the track"
	}
	return err.Error()
}

func (deploy *rig) sideTokens() (seen, checked string) {
	deploy.t.Helper()
	row := rowsOf[struct {
		Seen    string `db:"seen"`
		Checked string `db:"checked"`
	}](deploy.t, deploy.db.Name, "SELECT seen_token AS seen, COALESCE(checked_token, '') AS checked FROM side_files")[0]
	return row.Seen, row.Checked
}

func TestTheEngineIsGivenOnlyTheTracksBesideAFilmItCanDeliver(t *testing.T) {
	index, pictures := testenv.VobSub(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20})
	index = append(index, []byte("\nid: de, index: 1\ntimestamp: 00:00:00:200, filepos: 000000000\n")...)
	deploy := newRig(t)
	films := deploy.disk("films")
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

	if versions, err := collection.Versions(ctx, pool, title); err != nil || len(besideOf(versions)) != 4 {
		t.Fatalf("listed beside the film: %+v, %v; want four tracks", besideOf(versions), err)
	}
	playable, found, err := (&library.Sources{Pool: pool, Made: "made"}).Source(ctx, title, source)
	if err != nil || !found {
		t.Fatalf("the engine's source: %v, found %v", err, found)
	}
	var given []string
	var text media.MediaStream
	numbers := map[int]bool{}
	for _, stream := range playable.Streams {
		if numbers[stream.Index] {
			t.Errorf("two streams have number %d: %+v", stream.Index, playable.Streams)
		}
		numbers[stream.Index] = true
		if !stream.IsExternal {
			continue
		}
		given = append(given, stream.Type+" "+stream.Language+" "+stream.Codec)
		if stream.Codec == "subrip" {
			text = stream
		}
	}
	slices.Sort(given)
	if want := []string{"Subtitle eng DVDSUB", "Subtitle fra subrip"}; !slices.Equal(given, want) {
		t.Errorf("the engine is given beside the film %q; want %q", given, want)
	}

	assets := store.NewPosix(t.TempDir())
	fill := func() error {
		return subtitles.Fill(ctx, playable, store.NewPosix(films.folder), assets, text.Index, 0, slog.New(slog.DiscardHandler))
	}
	if err := fill(); err != nil {
		t.Fatalf("converting the file beside the film: %v", err)
	}
	if converted, found, err := subtitles.Read(ctx, assets, subtitles.Key(playable, text.Index)); err != nil || !found || !strings.Contains(converted.VTT, "synthetic") {
		t.Errorf("the converted track: %+v, %v, %v", converted, found, err)
	}
	// What was listed is what is read: another version of the file is not it.
	deploy.put("films", "sides/Sided (2001).fr.srt", bytes.Replace(sideCue, []byte("synthetic"), []byte("rewritten words"), 1))
	var changed *library.BesideReadError
	if err := fill(); !errors.Is(err, store.ErrChanged) || !errors.As(err, &changed) {
		t.Errorf("converting a file that has changed: %v; want its own read refused as changed", err)
	}
}

func TestAPairIsUncheckedByAFailedReadOfEitherFile(t *testing.T) {
	deploy, _, _ := withSideFiles(t, pairSide())
	_, source := deploy.sidedCopy()
	_, checked := deploy.sideTokens()
	pinned := strings.Split(checked, "\n")
	if len(pinned) != 2 {
		t.Fatalf("a pair is checked at %q; want a version for each file", checked)
	}
	pool, ctx := deploy.pool("", ""), context.Background()
	for position, key := range []string{"sides/Sided (2001).idx", "sides/Sided (2001).sub"} {
		changes := deploy.number("SELECT changes FROM side_files")
		if err := collection.UncheckBeside(ctx, pool, source, key, pinned[position]); err != nil {
			t.Fatal(err)
		}
		if deploy.number("SELECT changes FROM side_files") != changes+1 {
			t.Errorf("a failed read of %s did not have the pair checked", key)
		}
		deploy.sidesChecked(1)
	}
}

func TestAFileBesideAFilmThatIsNotOfItsKindIsSaidToBeSoAndCostsTheFilmNothing(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", sidedFilm, smallFilm(t, ".mkv", "red"))
	deploy.put("films", "sides/Sided (2001).sup", []byte("synthetic text, and no pictures at all"))
	deploy.startOn()
	deploy.awaitRead("films", sidedFilm)
	deploy.reportSays(couldNot("sides/Sided (2001).sup", "it is not a file of its kind that can be read", untilChanged))
}

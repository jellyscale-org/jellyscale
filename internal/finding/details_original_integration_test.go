//go:build integration

package finding_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv/servertest"
)

// threeSounds is a film of the container the extension names with three sound
// tracks, written with the options given.
func threeSounds(t *testing.T, extension string, options ...string) []byte {
	t.Helper()
	return made(t, extension, append([]string{
		"-f", "lavfi", "-i", "color=c=red:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-f", "lavfi", "-i", "sine=frequency=660:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
	}, options...)...)
}

// whichSoundIsOriginal is what each track of a version says of its sound being
// the original, and who says so.
func whichSoundIsOriginal(t *testing.T, version map[string]any) []map[string]any {
	t.Helper()
	said := []map[string]any{}
	for _, track := range objects(t, version, "tracks") {
		each := map[string]any{}
		for _, name := range []string{"original", "originalSource"} {
			if value, present := track[name]; present {
				each[name] = value
			}
		}
		said = append(said, each)
	}
	return said
}

// A film's details say which of its sound tracks are the original only when its
// own Matroska file says so. A mark on a track marks that track alone, unless it
// is the original, which leaves the unmarked tracks not original. A film that is
// not Matroska says nothing, though its file names a dub.
func TestAFilmsDetailsSayWhichSoundIsOriginalFromItsMatroskaFileOnly(t *testing.T) {
	deploy := started(t)
	deploy.putContent("Marked Tide (2004).mkv", threeSounds(t, ".mkv", "-disposition:a:0", "original", "-disposition:a:1", "dub"))
	deploy.putContent("Dubbed Tide (2004).mkv", threeSounds(t, ".mkv", "-disposition:a:1", "dub"))
	deploy.putContent("Plain Tide (2004).mkv", threeSounds(t, ".mkv"))
	deploy.putContent("Named Tide (2004).mp4", threeSounds(t, ".mp4", "-disposition:a:0", "dub"))
	deploy.scan()
	deploy.awaitReading()

	original := `{"original":true,"originalSource":"file"}`
	notOriginal := `{"original":false,"originalSource":"file"}`
	for _, each := range []struct{ name, want string }{
		{"Marked Tide", "[" + original + "," + notOriginal + "," + notOriginal + "]"},
		{"Dubbed Tide", "[{}," + notOriginal + ",{}]"},
		{"Plain Tide", "[{},{},{}]"},
		{"Named Tide", "[{},{},{}]"},
	} {
		versions := objects(t, deploy.details(deploy.titleID("films", each.name, "")), "versions")
		if len(versions) != 1 {
			t.Fatalf("%s has %d versions, want one", each.name, len(versions))
		}
		same(t, each.name+"'s sound tracks", whichSoundIsOriginal(t, versions[0]), each.want)
	}
}

// getTitle falls back to cached provider originalLanguage when a film's file
// leaves its audio tracks unmarked, matches nor/nob/nno and zho/cmn, keeps
// ambiguous provider values ("xx", "cn") and untagged tracks unknown, never
// overrides a file's own mark, and leaves track IDs unchanged.
func TestGetTitleFallsBackToProviderOriginalLanguageForSilentFiles(t *testing.T) {
	ctx := context.Background()
	deploy := started(t)
	deploy.putContent("Silent Lantern (2005).mkv", threeSounds(t, ".mkv",
		"-metadata:s:a:0", "language=cmn", "-metadata:s:a:1", "language=eng", "-metadata:s:a:2", "language=und"))
	deploy.putContent("Marked Lantern (2005).mkv", threeSounds(t, ".mkv",
		"-disposition:a:0", "original",
		"-metadata:s:a:0", "language=fra", "-metadata:s:a:1", "language=eng", "-metadata:s:a:2", "language=deu"))
	deploy.putContent("Ambiguous Lantern (2005).mkv", threeSounds(t, ".mkv",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=fra", "-metadata:s:a:2", "language=deu"))
	deploy.scan()
	deploy.awaitReading()

	silentID := deploy.titleID("films", "Silent Lantern", "")
	markedID := deploy.titleID("films", "Marked Lantern", "")
	ambiguousID := deploy.titleID("films", "Ambiguous Lantern", "")
	idsBefore := deploy.collectionTrackIDs(silentID)

	host, port := servertest.PostgresAddress(t)
	pool, err := pgxpool.New(ctx, fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		deploy.db.User, deploy.db.Password, host, port, deploy.db.Name))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	for _, row := range []struct{ id, lang string }{
		{silentID, "zho"},
		{markedID, "eng"},
		{ambiguousID, "xx"},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, facts, fetched_at)
			VALUES ($1::uuid, 'tmdb', jsonb_build_object('originalLanguage', $2::text), now())`, row.id, row.lang); err != nil {
			t.Fatal(err)
		}
	}

	providerTrue := `{"original":true,"originalSource":"provider"}`
	providerFalse := `{"original":false,"originalSource":"provider"}`
	fileTrue := `{"original":true,"originalSource":"file"}`
	fileFalse := `{"original":false,"originalSource":"file"}`

	for _, each := range []struct{ name, id, want string }{
		{"Silent Lantern", silentID, "[" + providerTrue + "," + providerFalse + ",{}]"},
		{"Marked Lantern", markedID, "[" + fileTrue + "," + fileFalse + "," + fileFalse + "]"},
		{"Ambiguous Lantern (xx)", ambiguousID, "[{},{},{}]"},
	} {
		versions := objects(t, deploy.details(each.id), "versions")
		if len(versions) != 1 {
			t.Fatalf("%s has %d versions, want one", each.name, len(versions))
		}
		same(t, each.name+"'s sound tracks", whichSoundIsOriginal(t, versions[0]), each.want)
	}

	if _, err := pool.Exec(ctx, `UPDATE title_enrichment SET facts = '{"originalLanguage":"cn"}'::jsonb WHERE item_id = $1::uuid`, ambiguousID); err != nil {
		t.Fatal(err)
	}
	same(t, "Ambiguous Lantern (cn)", whichSoundIsOriginal(t, objects(t, deploy.details(ambiguousID), "versions")[0]), "[{},{},{}]")

	idsAfter := deploy.collectionTrackIDs(silentID)
	if len(idsAfter) != len(idsBefore) {
		t.Fatalf("track ID versions changed: %v vs %v", idsAfter, idsBefore)
	}
	for versionID, before := range idsBefore {
		if !slices.Equal(idsAfter[versionID], before) {
			t.Errorf("version %s track IDs changed: got %v, want %v", versionID, idsAfter[versionID], before)
		}
	}
}

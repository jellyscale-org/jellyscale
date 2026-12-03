//go:build integration

package collection_test

// A file renamed between the name of a disc image and the name of a plain video
// keeps its version on disk, and on an object store when the same bytes are put
// again, so only the scan can tell it is another kind now. What the copy holds
// must be of the kind it is now.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/collection"
)

// renamedKind is one kind of plain video. shared says the kind has a
// fingerprint, so its copies share one reading; the others have one of their own.
type renamedKind struct {
	extension, color string
	shared           bool
}

var renamedKinds = []renamedKind{
	{".ts", "red", false}, {".m2ts", "green", false}, {".avi", "blue", false},
	{".mkv", "yellow", true}, {".mp4", "white", true},
}

// renamedFilm is one film that goes by two names: of a plain video, and of a
// disc image.
type renamedFilm struct {
	kind        renamedKind
	plain, disc string
	body        []byte
}

func renamedFilms(t *testing.T) []renamedFilm {
	t.Helper()
	var films []renamedFilm
	for _, kind := range renamedKinds {
		title := "Renamed " + strings.ToUpper(strings.TrimPrefix(kind.extension, ".")) + " (2001)"
		films = append(films, renamedFilm{kind: kind, plain: title + kind.extension, disc: title + ".iso",
			body: smallFilm(t, kind.extension, kind.color)})
	}
	return films
}

// forDiskAndObjectStore runs check with a deployment whose films are on disk,
// and with one whose films are in an object store.
func forDiskAndObjectStore(t *testing.T, check func(t *testing.T, deploy *rig)) {
	t.Helper()
	t.Run("disk", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		check(t, deploy)
	})
	t.Run("object store", func(t *testing.T) {
		deploy := newRig(t)
		deploy.objects("films", "seaweedfs")
		check(t, deploy)
	})
}

// moveFile gives a file another name. On disk that keeps its version; in an
// object store the same bytes are put again, which gives the same one.
func (deploy *rig) moveFile(location, from, to string) {
	deploy.t.Helper()
	folder := deploy.places[location].folder
	if folder == "" {
		deploy.rename(location, from, to)
		return
	}
	if err := os.Rename(filepath.Join(folder, from), filepath.Join(folder, to)); err != nil {
		deploy.t.Fatal(err)
	}
}

// versionOf is the version of the present copy at key.
func (deploy *rig) versionOf(key string) string {
	deploy.t.Helper()
	for _, file := range deploy.files() {
		if file.Key == key && file.State == "present" {
			return file.ETag
		}
	}
	deploy.t.Fatalf("no present copy at %s; the files: %v", key, deploy.files())
	return ""
}

// renameAll gives every film the name from picks of it, has the scan follow
// them, and returns the version each had before and after: a rename that
// changed one would prove nothing.
func (deploy *rig) renameAll(films []renamedFilm, from, to func(renamedFilm) string, scan func()) {
	deploy.t.Helper()
	before := map[string]string{}
	for _, film := range films {
		before[film.plain] = deploy.versionOf(from(film))
		deploy.moveFile("films", from(film), to(film))
	}
	scan()
	deploy.awaitReadersAtRest()
	for _, film := range films {
		if after := deploy.versionOf(to(film)); after != before[film.plain] {
			deploy.t.Fatalf("renaming %s to %s changed its version from %q to %q; the check needs it unchanged", from(film), to(film), before[film.plain], after)
		}
	}
}

// holdsNoFacts says the reading holds nothing read of a film.
func holdsNoFacts(found stored) bool {
	return found.Container == "" && found.LengthMs == nil && found.TracksJSON == "" && found.ChaptersJSON == "" &&
		len(found.Keyframes) == 0 && found.TrackList == ""
}

func expectDisc(t *testing.T, film renamedFilm, found stored, when string) {
	t.Helper()
	if !found.Checked || found.State != "unsupported" || !holdsNoFacts(found) {
		t.Errorf("%s: %s is checked %v, %q, with facts %v (container %q); want checked, unsupported, no facts",
			film.kind.extension, when, found.Checked, found.State, !holdsNoFacts(found), found.Container)
	}
}

func expectPlainRead(t *testing.T, film renamedFilm, found stored, when string) {
	t.Helper()
	if !found.Checked || found.State != "read" || found.LengthMs == nil || len(found.tracks(t).ofType("audio")) != 1 {
		t.Errorf("%s: %s is checked %v, %q (%q); want checked and read with its audio track",
			film.kind.extension, when, found.Checked, found.State, found.Reason)
	}
}

// Plain videos of every kind become disc images and plain videos again: a disc
// has nothing read of it, and a plain video is read, anew when it has no
// fingerprint, and by the reading it shares when it has one.
func TestAPlainVideoRenamedToADiscImageAndBackIsADiscThenReadAgain(t *testing.T) {
	forDiskAndObjectStore(t, func(t *testing.T, deploy *rig) {
		films := renamedFilms(t)
		for _, film := range films {
			deploy.put("films", film.plain, film.body)
		}
		worker := deploy.startOn()
		read := map[string]stored{}
		for _, film := range films {
			read[film.plain] = deploy.awaitRead("films", film.plain)
		}
		scan := func() { deploy.scan(worker) }

		deploy.renameAll(films, func(film renamedFilm) string { return film.plain }, func(film renamedFilm) string { return film.disc }, scan)
		for _, film := range films {
			expectDisc(t, film, deploy.awaitReading("films", film.disc), "as a disc image")
		}

		deploy.renameAll(films, func(film renamedFilm) string { return film.disc }, func(film renamedFilm) string { return film.plain }, scan)
		for _, film := range films {
			again := deploy.awaitReading("films", film.plain)
			expectPlainRead(t, film, again, "as a plain video again")
			first := read[film.plain]
			switch {
			case film.kind.shared && (again.ID != first.ID || again.TrackList != first.TrackList):
				t.Errorf("%s: it is read by reading %s (tracks %s); want the shared reading %s (%s)",
					film.kind.extension, again.ID, again.TrackList, first.ID, first.TrackList)
			case !film.kind.shared && again.ID == first.ID:
				t.Errorf("%s: it is read by reading %s, which it had before it was a disc image; want one made again", film.kind.extension, again.ID)
			}
		}
	})
}

// Disc images of every kind of content become plain videos and disc images
// again.
func TestADiscImageRenamedToAPlainVideoAndBackIsReadThenADiscAgain(t *testing.T) {
	forDiskAndObjectStore(t, func(t *testing.T, deploy *rig) {
		films := renamedFilms(t)
		for _, film := range films {
			deploy.put("films", film.disc, film.body)
		}
		worker := deploy.startOn()
		for _, film := range films {
			expectDisc(t, film, deploy.awaitReading("films", film.disc), "as a disc image")
		}
		scan := func() { deploy.scan(worker) }

		deploy.renameAll(films, func(film renamedFilm) string { return film.disc }, func(film renamedFilm) string { return film.plain }, scan)
		for _, film := range films {
			expectPlainRead(t, film, deploy.awaitReading("films", film.plain), "as a plain video")
		}

		deploy.renameAll(films, func(film renamedFilm) string { return film.plain }, func(film renamedFilm) string { return film.disc }, scan)
		for _, film := range films {
			expectDisc(t, film, deploy.awaitReading("films", film.disc), "as a disc image again")
		}
	})
}

// A plain video with a subtitle file beside it, renamed to a disc image with
// its bytes unchanged, drops the beside file so no viewer can still resolve it.
func TestAPlainVideoWithABesideTrackRenamedToADiscImageDropsItsBesideTrack(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	const plain, disc, side = "Sided (2001).mkv", "Sided (2001).iso", "Sided (2001).en.srt"
	deploy.put("films", plain, smallFilm(t, ".mkv", "red"))
	deploy.put("films", side, sideCue)
	worker := deploy.startOn()
	deploy.awaitRead("films", plain)
	deploy.sidesChecked(1)

	title, _ := deploy.sidedCopy()
	pool, ctx := deploy.pool("", ""), context.Background()
	versions, err := collection.Versions(ctx, pool, title)
	if err != nil || len(besideOf(versions)) != 1 {
		t.Fatalf("versions %+v, %v; want one track beside the film", versions, err)
	}
	listed := besideOf(versions)[0]
	if _, err := collection.LookUpTrack(ctx, pool, title, listed.ID); err != nil {
		t.Fatalf("looking up the beside track before rename: %v", err)
	}

	deploy.moveFile("films", plain, disc)
	deploy.scan(worker)
	deploy.awaitReadersAtRest()
	found := deploy.awaitReading("films", disc)
	if !found.Checked || found.State != "unsupported" {
		t.Fatalf("as a disc image: checked %v, state %q; want checked and unsupported", found.Checked, found.State)
	}
	if left := rowsOf[struct {
		Count int `db:"count"`
	}](t, deploy.db.Name, "SELECT count(*)::int AS count FROM side_files")[0].Count; left != 0 {
		t.Errorf("%d beside rows remain after renaming to a disc image; want 0", left)
	}
	if _, err := collection.LookUpTrack(ctx, pool, title, listed.ID); !errors.Is(err, collection.ErrTrackGone) {
		t.Errorf("looking up the old beside track after rename: %v; want ErrTrackGone", err)
	}
}

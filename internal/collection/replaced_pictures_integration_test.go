//go:build integration

package collection_test

import (
	"context"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/testenv/servertest"
)

type nextPicturesRow struct {
	ID     string `db:"id"`
	Poster string `db:"poster"`
	Wide   string `db:"wide"`
}

const nextPicturesSQL = `SELECT id::text AS id, COALESCE(next_pictures#>>'{poster,key}', '') AS poster,
	COALESCE(next_pictures#>>'{wide,key}', '') AS wide FROM items`

// expectNextPictures checks the pictures chosen for the title remembered as label
// that it does not have yet, "" for none.
func expectNextPictures(label, poster, wide string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		for _, row := range rowsOf[nextPicturesRow](scene.t, scene.deploy.db.Name, nextPicturesSQL) {
			if row.ID == scene.ids[label] && (row.Poster != poster || row.Wide != wide) {
				scene.t.Errorf("title %s (%s) waits for the poster %q and the wide picture %q, want %q and %q",
					row.ID, label, row.Poster, row.Wide, poster, wide)
			}
		}
	}
}

// keptPictures records the pictures the title remembered as label has as kept in
// the made location, as the job that keeps them does.
func keptPictures(label string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		conn := servertest.Connect(scene.t, scene.deploy.db.Name)
		defer conn.Close(context.Background())
		for _, columns := range []string{"picture_location, picture_key, picture_version", "wide_location, wide_key, wide_version"} {
			var file collection.PictureFile
			err := conn.QueryRow(context.Background(), `SELECT COALESCE(f.a, ''), COALESCE(f.b, ''), COALESCE(f.c, '')
				FROM (SELECT `+columns+` FROM items WHERE id = $1::uuid) f (a, b, c)`,
				scene.ids[label]).Scan(&file.Location, &file.Key, &file.Version)
			if err != nil {
				scene.t.Fatal(err)
			}
			if file.Key == "" {
				continue
			}
			if _, err := conn.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, item_id, source_id, idx, kind, state)
				VALUES ($1, $2, '', 0, 'pictures', 'done')`, file.CopyFolder(), scene.ids[label]); err != nil {
				scene.t.Fatal(err)
			}
		}
	}
}

// TestAKeptPictureStaysUntilItsReplacementIsKept checks that a title keeps the
// picture it has in the made location while another chosen for it has not been
// read, and drops both once no picture is beside it.
func TestAKeptPictureStaysUntilItsReplacementIsKept(t *testing.T) {
	const film = "Re Film (2001)/Re Film (2001)"
	const wide = "Re Film (2001)/fanart.jpg"
	onDiskFilms(t,
		put("films", film+".mkv", content("re", 4096)),
		put("films", film+"-poster.jpg", content("re-poster", 2048)),
		put("films", wide, jpegSized(32, 18)),
		startWorker(),
		remember("film", "films", film+".mkv"),
		keptPictures("film"),

		put("films", film+".jpg", content("re-new", 2048)),
		put("films", wide, jpegSized(640, 360)),
		scanNow(),
		expectPicture("film", "films", film+"-poster.jpg"),
		expectWide("film", wide+" 32x18"),
		expectNextPictures("film", film+".jpg", wide),

		// The film's own choice is back, so nothing waits.
		remove("films", film+".jpg"),
		scanNow(),
		expectPicture("film", "films", film+"-poster.jpg"),
		expectNextPictures("film", "", wide),

		// The kept copy outlives the file it was made from.
		put("films", film+".jpg", content("re-again", 2048)),
		remove("films", film+"-poster.jpg"),
		scanNow(),
		expectPicture("film", "films", film+"-poster.jpg"),
		expectNextPictures("film", film+".jpg", wide),

		remove("films", film+".jpg"),
		remove("films", wide),
		scanNow(),
		expectNoPicture("film"),
		expectWide("film", ""),
		expectNextPictures("film", "", ""),
	)
}

// TestAPictureNotKeptIsReplacedAtOnce checks that a title whose picture has no
// kept copy takes the one chosen for it at the scan.
func TestAPictureNotKeptIsReplacedAtOnce(t *testing.T) {
	const film = "Nk Film (2001)"
	onDiskFilms(t,
		put("films", film+".mkv", content("nk", 4096)),
		put("films", film+"-poster.jpg", content("nk-poster", 2048)),
		startWorker(),
		remember("film", "films", film+".mkv"),
		put("films", film+".jpg", content("nk-new", 2048)),
		scanNow(),
		expectPicture("film", "films", film+".jpg"),
		expectNextPictures("film", "", ""),
	)
}

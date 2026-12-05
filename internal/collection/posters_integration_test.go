//go:build integration

package collection_test

import (
	"os"
	"testing"
)

// pictureRow is the picture a title records: where it is, its key and its version.
type pictureRow struct {
	ID       string `db:"id"`
	Location string `db:"picture_location"`
	Key      string `db:"picture_key"`
	Version  string `db:"picture_version"`
}

const picturesSQL = `SELECT id::text AS id, COALESCE(picture_location, '') AS picture_location,
	COALESCE(picture_key, '') AS picture_key, COALESCE(picture_version, '') AS picture_version FROM items`

// expectPicture checks that the title remembered as label records the picture at key in location, with a version.
func expectPicture(label, location, key string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		for _, row := range rowsOf[pictureRow](scene.t, scene.deploy.db.Name, picturesSQL) {
			if row.ID == scene.ids[label] {
				if row.Location != location || row.Key != key || row.Version == "" {
					scene.t.Errorf("title %s (%s) records the picture %q in %q with version %q; want %q in %q", row.ID, label, row.Key, row.Location, row.Version, key, location)
				}
				return
			}
		}
		scene.t.Errorf("title %s (%s) is not in the store", scene.ids[label], label)
	}
}

// expectNoPicture checks that the title remembered as label records no picture.
func expectNoPicture(label string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		for _, row := range rowsOf[pictureRow](scene.t, scene.deploy.db.Name, picturesSQL) {
			if row.ID == scene.ids[label] && row.Key != "" {
				scene.t.Errorf("title %s (%s) still records the picture %q", row.ID, label, row.Key)
			}
		}
	}
}

// expectMadeNothing checks that the made location holds no file: no picture was made from a film.
func expectMadeNothing() op {
	return func(scene *scenario) {
		scene.t.Helper()
		entries, err := os.ReadDir(scene.deploy.places["made"].folder)
		if err != nil {
			scene.t.Fatal(err)
		}
		if len(entries) != 0 {
			scene.t.Errorf("the made location holds %d entries after a scan; want none", len(entries))
		}
	}
}

// TestAPosterBesideAFilmIsItsPictureAndNothingIsMade checks that the poster kept
// beside a film is the film's picture, recorded by where it is, and that no
// picture is made from the film itself.
func TestAPosterBesideAFilmIsItsPictureAndNothingIsMade(t *testing.T) {
	onDiskFilms(t,
		put("films", "Pi Film (2001).mkv", content("pi", 4096)),
		put("films", "Pi Film (2001).jpg", content("pi-poster", 2048)),
		startWorker(),
		remember("film", "films", "Pi Film (2001).mkv"),
		expectPicture("film", "films", "Pi Film (2001).jpg"),
		expectMadeNothing(),
	)
}

// TestTheFirstPictureInTheOrderIsTheTitlesAndTheOthersAreNamed checks the order
// of pictures: the picture named as the film's file, then the one with -poster,
// then the folder's; within a name jpg before png.
func TestTheFirstPictureInTheOrderIsTheTitlesAndTheOthersAreNamed(t *testing.T) {
	onDiskFilms(t,
		put("films", "Pr Film (2001).mkv", content("pr", 4096)),
		put("films", "Pr Film (2001).png", content("pr-png", 2048)),
		put("films", "Pr Film (2001).jpg", content("pr-jpg", 2048)),
		put("films", "Pr Film (2001)-poster.jpg", content("pr-poster", 2048)),
		startWorker(),
		remember("film", "films", "Pr Film (2001).mkv"),
		expectPicture("film", "films", "Pr Film (2001).jpg"),
		expectLines(
			"Picture Pr Film (2001).png is not used: Pr Film (2001).jpg comes first.",
			"Picture Pr Film (2001)-poster.jpg is not used: Pr Film (2001).jpg comes first.",
		),
	)
}

// TestAShowsPosterIsItsPictureAndAPictureGoneIsDropped checks the show's poster,
// that a picture whose file is gone is dropped at that scan, and that a hidden
// title keeps its picture.
func TestAShowsPosterIsItsPictureAndAPictureGoneIsDropped(t *testing.T) {
	onDiskFilms(t,
		put("films", "Sp Show (2009)/poster.jpg", content("sp-poster", 2048)),
		put("films", "Sp Show (2009)/Season 01/Sp Show (2009) - S01E01 - One.mkv", content("sp-one", 4096)),
		put("films", "Dp Film (2001).mkv", content("dp", 4096)),
		put("films", "Dp Film (2001).jpg", content("dp-poster", 2048)),
		put("films", "Dp Other (2001).mkv", content("dp-other", 4096)),
		put("films", "Hp Film (2001).mkv", content("hp", 4096)),
		put("films", "Hp Film (2001).jpg", content("hp-poster", 2048)),
		put("films", "Hp Other (2001).mkv", content("hp-other", 4096)),
		put("films", "Hp Third (2001).mkv", content("hp-third", 4096)),
		startWorker(),
		rememberShow("show", "films", "Sp Show (2009)/Season 01/Sp Show (2009) - S01E01 - One.mkv"),
		expectPicture("show", "films", "Sp Show (2009)/poster.jpg"),
		remember("dropped", "films", "Dp Film (2001).mkv"),
		expectPicture("dropped", "films", "Dp Film (2001).jpg"),
		remove("films", "Dp Film (2001).jpg"),
		scanNow(),
		expectNoPicture("dropped"),
		remember("hidden", "films", "Hp Film (2001).mkv"),
		expectPicture("hidden", "films", "Hp Film (2001).jpg"),
		remove("films", "Hp Film (2001).mkv"),
		scanNow(),
		expectTitleState("hidden", true),
		expectPicture("hidden", "films", "Hp Film (2001).jpg"),
	)
}

// TestAPictureLargerThanTenMiBIsNotChosenAndTheReportSaysSo checks that a picture
// over 10 MiB is passed over for the next in the order, or for none, and named;
// one of exactly 10 MiB is chosen.
func TestAPictureLargerThanTenMiBIsNotChosenAndTheReportSaysSo(t *testing.T) {
	onDiskFilms(t,
		put("films", "Lg Film (2001).mkv", content("lg", 4096)),
		put("films", "Lg Film (2001).jpg", content("lg-large", 10<<20+1)),
		put("films", "Lg Film (2001)-poster.jpg", content("lg-poster", 2048)),
		put("films", "Lo Film (2001).mkv", content("lo", 4096)),
		put("films", "Lo Film (2001).jpg", content("lo-large", 11<<20)),
		put("films", "Ex Film (2001).mkv", content("ex", 4096)),
		put("films", "Ex Film (2001).jpg", content("ex-exact", 10<<20)),
		startWorker(),
		remember("passed", "films", "Lg Film (2001).mkv"),
		expectPicture("passed", "films", "Lg Film (2001)-poster.jpg"),
		remember("none", "films", "Lo Film (2001).mkv"),
		expectNoPicture("none"),
		remember("exact", "films", "Ex Film (2001).mkv"),
		expectPicture("exact", "films", "Ex Film (2001).jpg"),
		expectLines(
			"Picture Lg Film (2001).jpg is not used: it is larger than 10 MiB.",
			"Picture Lo Film (2001).jpg is not used: it is larger than 10 MiB.",
		),
	)
}

// TestAPictureInALocationThatIsAwayIsKeptWhenTheOtherCopysIsTooLarge checks that
// a scan keeps a film's picture while the location holding it does not answer,
// even though the copy that does answer has only a picture over 10 MiB; and that
// a picture kept that grows past 10 MiB is dropped.
func TestAPictureInALocationThatIsAwayIsKeptWhenTheOtherCopysIsTooLarge(t *testing.T) {
	onFilmsAndShelf(t,
		put("films", "Ts Film (2001).mkv", content("ts", 4096)),
		put("films", "Ts Film (2001).jpg", content("ts-small", 2048)),
		put("shelf", "Ts Film (2001).mkv", content("ts", 4096)),
		put("shelf", "Ts Film (2001).jpg", content("ts-large", 11<<20)),
		put("films", "Ot Film (2001).mkv", content("ot", 4096)),
		put("shelf", "Gr Film (2001).mkv", content("gr", 4096)),
		put("shelf", "Gr Film (2001).jpg", content("gr-small", 2048)),
		startWorker(),
		remember("film", "films", "Ts Film (2001).mkv"),
		expectPicture("film", "films", "Ts Film (2001).jpg"),
		remember("grown", "shelf", "Gr Film (2001).mkv"),
		expectPicture("grown", "shelf", "Gr Film (2001).jpg"),
		unmount("films"),
		put("shelf", "Gr Film (2001).jpg", content("gr-large", 11<<20)),
		scanNow(),
		expectTitleState("film", false),
		expectPicture("film", "films", "Ts Film (2001).jpg"),
		expectNoPicture("grown"),
	)
}

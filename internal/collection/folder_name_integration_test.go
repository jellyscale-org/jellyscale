//go:build integration

package collection_test

import (
	"regexp"
	"slices"
	"testing"
)

// TestAFolderThatNamedAFileGoesOnNamingIt checks that a film its folder named
// keeps that name whatever is added beside it: another video is another title,
// a version named after the folder joins the film, a replacement stays the
// film, and a further scan writes nothing.
func TestAFolderThatNamedAFileGoesOnNamingIt(t *testing.T) {
	const (
		movie   = "Example Film (2001)/movie.mkv"
		other   = "Example Film (2001)/movie2.mkv"
		version = "Example Film (2001)/Example Film (2001) - 4K.mkv"
	)
	joinedOrSplit := regexp.MustCompile(`^(Split|Titles) `)
	titles := []string{film("Example Film", 2001, "", "", ""), film("movie2", -1, "", "", "")}
	for _, kind := range []string{"disk", "garage"} {
		t.Run(kind, func(t *testing.T) {
			deploy := newRig(t)
			declareFilms(deploy, kind)
			var row string
			var marks []string
			runSteps(t, deploy,
				put("films", movie, content("folder-movie", 4096)),
				startWorker(),
				remember("film", "films", movie),
				func(scene *scenario) { row = rowAt(scene, movie) },

				put("films", other, content("folder-other", 4096)),
				scanNow(),
				expectTitles(titles...),
				expectSameTitle("film", "films", movie),
				expectNotSameTitle("film", "films", other),
				expectNoLine(joinedOrSplit),
				expectRow(&row, movie),

				put("films", version, content("folder-version", 4096)),
				scanNow(),
				expectTitles(titles...),
				expectSameTitle("film", "films", movie),
				expectSameTitle("film", "films", version),
				expectNoLine(joinedOrSplit),
				expectRow(&row, movie),

				put("films", movie, content("folder-replaced", 4096)),
				scanNow(),
				expectTitles(titles...),
				expectSameTitle("film", "films", movie),
				expectNoLine(joinedOrSplit),
				expectRow(&row, movie),

				func(scene *scenario) {
					// Reading goes on behind the scans, and writes the rows too.
					scene.deploy.awaitNumber("the readers with nothing left to do", 0, `SELECT
						(SELECT count(*) FROM media_sources WHERE state = 'present'
							AND (checked_token IS DISTINCT FROM object_etag OR worker IS NOT NULL)) +
						(SELECT count(*) FROM readings WHERE state = 'waiting' OR worker IS NOT NULL)`)
					marks = marksOf(scene.deploy)
				},
				scanNow(),
				func(scene *scenario) {
					scene.t.Helper()
					if after := marksOf(scene.deploy); !slices.Equal(marks, after) {
						scene.t.Errorf("a further scan rewrote rows:\nbefore: %v\nafter: %v", marks, after)
					}
				},
			)
		})
	}
}

// storedRow is a file's own row ID.
type storedRow struct {
	ID  string `db:"id"`
	Key string `db:"store_key"`
}

// rowAt returns the ID of the one row at key.
func rowAt(scene *scenario, key string) string {
	scene.t.Helper()
	var found []string
	for _, row := range rowsOf[storedRow](scene.t, scene.deploy.db.Name, "SELECT id::text AS id, store_key FROM media_sources") {
		if row.Key == key {
			found = append(found, row.ID)
		}
	}
	if len(found) != 1 {
		scene.t.Fatalf("%d rows at %s; want one", len(found), key)
	}
	return found[0]
}

// expectRow checks that the file at key still has the row it had.
func expectRow(row *string, key string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		if got := rowAt(scene, key); got != *row {
			scene.t.Errorf("%s has row %s; want %s, the row it had", key, got, *row)
		}
	}
}

//go:build integration

package collection_test

import (
	"regexp"
	"testing"
)

// TestAFileThatCannotBeReadIsNamedWithItsReasonAndTakenAtTheNextScan checks that
// a file the store refuses is named in the report with its reason, and that
// it is taken at the next scan once it can be read.
func TestAFileThatCannotBeReadIsNamedWithItsReasonAndTakenAtTheNextScan(t *testing.T) {
	onDiskFilms(t,
		put("films", "Cr Unread (2001).mkv", content("cr", 4096)),
		unreadable("films", "Cr Unread (2001).mkv"),
		startWorker(),
		expectLines("Could not read Cr Unread (2001).mkv in location films: the store refused access. It is taken at the next scan."),
		expectTitles(),
		readable("films", "Cr Unread (2001).mkv"),
		scanNow(),
		expectTitles(film("Cr Unread", 2001, "", "", "")),
	)
}

// TestALinkIsSkippedAndNamedInTheReport checks that a symbolic link is not
// followed, and the report names it as skipped.
func TestALinkIsSkippedAndNamedInTheReport(t *testing.T) {
	onDiskFilms(t,
		put("films", "Lk Real (2001).mkv", content("lk", 4096)),
		link("films", "Lk Link (2001).mkv", "Lk Real (2001).mkv"),
		startWorker(),
		expectLines("Skipped link Lk Link (2001).mkv in location films: links are not followed."),
		expectTitles(film("Lk Real", 2001, "", "", "")),
	)
}

// TestARescanWritesNoTitleOrFileRowThatDidNotChange checks the mechanism of a
// rescan of an unchanged collection: each title and file row keeps the
// transaction that last wrote it, so the scan wrote nothing to them.
func TestARescanWritesNoTitleOrFileRowThatDidNotChange(t *testing.T) {
	var before []string
	steps := append(filmSet("films", "Rw", 50), startWorker())
	steps = append(steps,
		func(scene *scenario) {
			scene.deploy.awaitReadersAtRest()
			before = marksOf(scene.deploy)
		},
		scanNow(),
		func(scene *scenario) {
			scene.t.Helper()
			if after := marksOf(scene.deploy); !equalStrings(before, after) {
				scene.t.Errorf("a rescan of an unchanged collection rewrote rows:\nbefore: %v\nafter: %v", before, after)
			}
		},
		expectTitles(titleSet("Rw", 50)...),
	)
	onDiskFilms(t, steps...)
}

// TestARescanReadsNoFileThatDidNotChange makes an unchanged file unreadable after
// the first scan. A rescan that reads it again would name it in the report.
// The films are real, so that the readers' own first reads name nothing.
func TestARescanReadsNoFileThatDidNotChange(t *testing.T) {
	onDiskFilms(t,
		append([]op{
			put("films", filmKey("Nr", 1), smallFilm(t, ".mkv", "red")),
			put("films", filmKey("Nr", 2), smallFilm(t, ".mkv", "green")),
			put("films", filmKey("Nr", 3), smallFilm(t, ".mkv", "blue")),
		},
			startWorker(),
			func(scene *scenario) { scene.deploy.awaitReadersAtRest() },
			unreadable("films", filmKey("Nr", 1)),
			scanNow(),
			// A re-read of the unchanged file would come from the readers, after the scan.
			func(scene *scenario) {
				scene.t.Helper()
				scene.deploy.awaitReadersAtRest()
				pattern := regexp.MustCompile(`^Could not read `)
				for _, line := range scene.deploy.report() {
					if pattern.MatchString(line) {
						scene.t.Errorf("the report has the line %q, which must not be there", line)
					}
				}
			},
			expectTitles(titleSet("Nr", 3)...),
		)...,
	)
}

// markRow is a row's transaction mark: its ID and the transaction that last wrote it.
type markRow struct {
	Mark string `db:"mark"`
}

const marksSQL = `SELECT id::text || ':' || xmin::text AS mark FROM items
	UNION ALL SELECT id::text || ':' || xmin::text FROM media_sources ORDER BY mark`

// marksOf returns the transaction mark of every title and file row.
func marksOf(deploy *rig) []string {
	var marks []string
	for _, row := range rowsOf[markRow](deploy.t, deploy.db.Name, marksSQL) {
		marks = append(marks, row.Mark)
	}
	return marks
}

// equalStrings reports whether two lists hold the same strings in the same order.
func equalStrings(before, after []string) bool {
	if len(before) != len(after) {
		return false
	}
	for index := range before {
		if before[index] != after[index] {
			return false
		}
	}
	return true
}

// TestAnUnreadableFolderHidesNothing makes a folder of a films location refuse
// every read after its films were listed. The report says its films are left as
// they were, and nothing is hidden or held.
func TestAnUnreadableFolderHidesNothing(t *testing.T) {
	onDiskFilms(t,
		put("films", "Uf Folder (2001)/Uf Film (2001).mkv", content("uf", 4096)),
		put("films", "Uf Keep (2001).mkv", content("uf-keep", 4096)),
		startWorker(),
		remember("film", "films", "Uf Folder (2001)/Uf Film (2001).mkv"),
		unreadableFolder("films", "Uf Folder (2001)"),
		scanNow(),
		expectLines("Folder Uf Folder (2001) in location films could not be read: its films are left as they were."),
		expectFiles("hidden", 0),
		expectFiles("held", 0),
		expectTitleState("film", false),
		expectTitles(film("Uf Folder", 2001, "", "", ""), film("Uf Keep", 2001, "", "", "")),
	)
}

//go:build integration

package collection_test

import (
	"context"
	"fmt"
	"regexp"
	"testing"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/testenv/servertest"
)

var (
	lookAlikeLine = regexp.MustCompile(`^[0-9]+ listed films look alike `)
	conflictLine  = regexp.MustCompile(`^Title .+ has files naming different identifiers `)
)

// recordPlace writes a viewer watch-history row for the title remembered as label.
func recordPlace(label string, positionMS int64) (profileID string, step op) {
	profileID = uuid.NewString()
	return profileID, func(scene *scenario) {
		servertest.RunSQL(scene.t, scene.deploy.db.Name,
			"INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, $3)",
			profileID, scene.ids[label], positionMS)
	}
}

// expectPlace checks that profileID still has positionMS recorded on the title remembered as label.
func expectPlace(profileID, label string, positionMS int64) op {
	return func(scene *scenario) {
		scene.t.Helper()
		type placeRow struct {
			Position int64 `db:"position_ms"`
		}
		rows := rowsOf[placeRow](scene.t, scene.deploy.db.Name,
			fmt.Sprintf("SELECT position_ms FROM places WHERE profile_id = '%s'::uuid AND title_id = '%s'::uuid", profileID, scene.ids[label]))
		if len(rows) != 1 || rows[0].Position != positionMS {
			scene.t.Errorf("places(%s, %s) = %v; want %d", profileID, label, rows, positionMS)
		}
	}
}

// seedCombinedFilm inserts a pre-upgrade film that has two present files with
// different bytes combined under one title ID, along with a watch-history row.
func seedCombinedFilm(t *testing.T, deploy *rig, name string, year int, keyA string, bodyA []byte, keyB string, bodyB []byte) (itemID, profileID string) {
	t.Helper()
	deploy.migrate()
	films := deploy.places["films"]
	deploy.put("films", keyA, bodyA)
	deploy.put("films", keyB, bodyB)
	itemID = uuid.NewString()
	profileID = uuid.NewString()
	nameKey := fmt.Sprintf("film|%s|%d|", collection.Fold(name), year)
	servertest.RunSQL(t, deploy.db.Name,
		`INSERT INTO items (id, kind, created, added_order, name, year, name_key, label)
		 VALUES ($1::uuid, 'film', 1, 1, $2, $3, $4, '')`,
		itemID, name, year, nameKey)
	for _, entry := range []struct {
		key    string
		body   []byte
		offset string
	}{
		{keyA, bodyA, "2 days"},
		{keyB, bodyB, "1 day"},
	} {
		stat, err := films.remote.Stat(context.Background(), entry.key)
		if err != nil {
			t.Fatal(err)
		}
		servertest.RunSQL(t, deploy.db.Name,
			`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state, awaited, added_at, finished_state, finished_location)
			 VALUES ($1::uuid, $2::uuid, 'films', $3, $4, $4, $5, $6, $7, 'present', false, now() - $8::interval, 'present', 'films')`,
			uuid.NewString(), itemID, entry.key, stat.ETag, stat.Size, sampled(fmt.Sprint(stat.Size), entry.body), nameKey, entry.offset)
	}
	servertest.RunSQL(t, deploy.db.Name,
		"INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, 42000)",
		profileID, itemID)
	return itemID, profileID
}

// TestSameNameAndYearFilmsStaySeparateAndReportLookAlikes verifies that two
// different untagged films sharing a name and year remain two listed titles
// across separate folders, shared folders, renames, year corrections, and
// different locations, and that every scan reports them as look-alikes.
func TestSameNameAndYearFilmsStaySeparateAndReportLookAlikes(t *testing.T) {
	cases := []struct {
		name  string
		steps []op
		keyA  string
		keyB  string
		locB  string
	}{
		{
			name: "separate folders",
			keyA: "Dir A/Twin Film (2001).mkv",
			keyB: "Dir B/Twin Film (2001).mkv",
			locB: "films",
			steps: []op{
				put("films", "Dir A/Twin Film (2001).mkv", content("twin-sep-a", 4096)),
				put("films", "Dir B/Twin Film (2001).mkv", content("twin-sep-b", 4096)),
				startWorker(),
			},
		},
		{
			name: "shared non-film folder",
			keyA: "Shared/Twin Film (2001).mkv",
			keyB: "Shared/Twin.Film.2001.720p.mkv",
			locB: "films",
			steps: []op{
				put("films", "Shared/Twin Film (2001).mkv", content("twin-shared-a", 4096)),
				put("films", "Shared/Twin.Film.2001.720p.mkv", content("twin-shared-b", 4096)),
				startWorker(),
			},
		},
		{
			name: "location root",
			keyA: "Twin Film (2001).mkv",
			keyB: "Twin.Film.2001.720p.mkv",
			locB: "films",
			steps: []op{
				put("films", "Twin Film (2001).mkv", content("twin-root-a", 4096)),
				put("films", "Twin.Film.2001.720p.mkv", content("twin-root-b", 4096)),
				startWorker(),
			},
		},
		{
			name: "after later rename",
			keyA: "Dir A/Twin Film (2001).mkv",
			keyB: "Dir B/Twin Film (2001).mkv",
			locB: "films",
			steps: []op{
				put("films", "Dir A/Twin Film (2001).mkv", content("twin-ren-a", 4096)),
				put("films", "Dir B/Other Name (2001).mkv", content("twin-ren-b", 4096)),
				startWorker(),
				rename("films", "Dir B/Other Name (2001).mkv", "Dir B/Twin Film (2001).mkv"),
				scanNow(),
			},
		},
		{
			name: "after year correction",
			keyA: "Twin Film (2001).mkv",
			keyB: "Twin.Film.2001.720p.mkv",
			locB: "films",
			steps: []op{
				put("films", "Twin Film (2001).mkv", content("twin-yr-a", 4096)),
				put("films", "Twin.Film.2002.720p.mkv", content("twin-yr-b", 4096)),
				startWorker(),
				rename("films", "Twin.Film.2002.720p.mkv", "Twin.Film.2001.720p.mkv"),
				scanNow(),
			},
		},
		{
			name: "same folder name on separate locations",
			keyA: "Twin Film (2001)/Twin Film (2001).mkv",
			keyB: "Twin Film (2001)/Twin Film (2001).mkv",
			locB: "shelf",
			steps: []op{
				declareDisk("shelf"),
				put("films", "Twin Film (2001)/Twin Film (2001).mkv", content("twin-loc-a", 4096)),
				put("shelf", "Twin Film (2001)/Twin Film (2001).mkv", content("twin-loc-b", 4096)),
				startWorker(),
			},
		},
		{
			name: "cut losing its label in a shared folder",
			keyA: "Twin Film (2001).720p.mkv",
			keyB: "Twin Film (2001).mkv",
			locB: "films",
			steps: []op{
				put("films", "Twin Film (2001).mkv", content("twin-cut-a", 4096)),
				put("films", "Twin Film (2001) - Director's Cut.mkv", content("twin-cut-b", 4096)),
				startWorker(),
				rename("films", "Twin Film (2001) - Director's Cut.mkv", "Twin Film (2001).720p.mkv"),
				scanNow(),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			steps := append(tc.steps,
				remember("a", "films", tc.keyA),
				expectNotSameTitle("a", tc.locB, tc.keyB),
				expectNoLine(joinLine),
				expectTitles(film("Twin Film", 2001, "", "", ""), film("Twin Film", 2001, "", "", "")),
				expectLines("2 listed films look alike (Twin Film, 2001): "+tc.keyA+" in location films, "+tc.keyB+" in location "+tc.locB+". All are listed. If they are different films, give each an identifier; if they are copies of one film, give them the same identifier or keep them together in the film's own folder (named with the film's name and year)."),
				// The look-alike note repeats on subsequent scans until resolved.
				scanNow(),
				expectLineCount("2 listed films look alike (Twin Film, 2001):", 1),
			)
			runSteps(t, deploy, steps...)
		})
	}
}

// TestCopiesWithSameIdentifierOrOwnFolderStayOneTitle verifies that copies
// sharing a TMDB or IMDb identifier, or kept together in the film's own folder,
// remain a single title with no look-alike report line.
func TestCopiesWithSameIdentifierOrOwnFolderStayOneTitle(t *testing.T) {
	cases := []struct {
		name string
		keyA string
		keyB string
		want string
	}{
		{"same tmdb id", "Dir A/One Film (2001) {tmdb-42}.mkv", "Dir B/One Film (2001) {tmdb-42}.mkv", film("One Film", 2001, "", "42", "")},
		{"same imdb id", "Dir A/One Film (2001) [imdbid-tt0000042].mkv", "Dir B/One Film (2001) [imdbid-tt0000042].mkv", film("One Film", 2001, "", "", "tt0000042")},
		{"same own film folder", "One Film (2001)/One Film (2001).mkv", "One Film (2001)/One.Film.2001.720p.mkv", film("One Film", 2001, "", "", "")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			runSteps(t, deploy,
				put("films", tc.keyA, content(tc.name+"-a", 4096)),
				put("films", tc.keyB, content(tc.name+"-b", 4096)),
				startWorker(),
				remember("film", "films", tc.keyA),
				expectSameTitle("film", "films", tc.keyB),
				expectVersionsOf("film", 2),
				expectTitles(tc.want),
				expectNoLine(lookAlikeLine),
			)
		})
	}
}

// TestReplacementContinuesHistoryOnlyWhenSoleTitleIsConfirmedGone verifies the
// replacement rule against confirmed removal, unreachable locations, held
// locations, and ambiguous pairs.
func TestReplacementContinuesHistoryOnlyWhenSoleTitleIsConfirmedGone(t *testing.T) {
	t.Run("confirmed gone continues title and watch history", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		profile, savePlace := recordPlace("old", 123000)
		runSteps(t, deploy,
			put("films", "Solo Film (2001).mkv", content("solo-old", 4096)),
			put("films", "Anchor (2001).mkv", content("solo-anchor", 4096)),
			startWorker(),
			remember("old", "films", "Solo Film (2001).mkv"),
			savePlace,
			remove("films", "Solo Film (2001).mkv"),
			put("films", "Solo.Film.2001.1080p.mkv", content("solo-new", 4096)),
			scanNow(),
			expectSameTitle("old", "films", "Solo.Film.2001.1080p.mkv"),
			expectPlace(profile, "old", 123000),
			expectNoLine(lookAlikeLine),
		)
	})

	t.Run("unreachable location is not treated as removal", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		profile, savePlace := recordPlace("old", 99000)
		runSteps(t, deploy,
			put("films", "Away Film (2001).mkv", content("away-old", 4096)),
			startWorker(),
			remember("old", "films", "Away Film (2001).mkv"),
			savePlace,
			unmount("films"),
			put("shelf", "Away.Film.2001.1080p.mkv", content("away-new", 4096)),
			scanNow(),
			expectNotSameTitle("old", "shelf", "Away.Film.2001.1080p.mkv"),
			expectPlace(profile, "old", 99000),
			expectLinePattern(lookAlikeLine),
		)
	})

	t.Run("held location is not treated as removal", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		profile, savePlace := recordPlace("old", 77000)
		runSteps(t, deploy,
			put("films", "Held Film (2001).mkv", content("held-old", 4096)),
			startWorker(),
			remember("old", "films", "Held Film (2001).mkv"),
			savePlace,
			remove("films", "Held Film (2001).mkv"),
			put("films", "Held.Film.2001.1080p.mkv", content("held-new", 4096)),
			scanNow(),
			expectNotSameTitle("old", "films", "Held.Film.2001.1080p.mkv"),
			expectPlace(profile, "old", 77000),
			expectLinePattern(lookAlikeLine),
			// Once the operator confirms the old file gone, the lone replacement
			// first listed during the loss continues the original title and history.
			scanNow("films"),
			expectSameTitle("old", "films", "Held.Film.2001.1080p.mkv"),
			expectTitleState("old", false),
			expectPlace(profile, "old", 77000),
			expectNoLine(lookAlikeLine),
		)
	})

	t.Run("two titles with same name and year never absorb a replacement", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		runSteps(t, deploy,
			put("films", "Dir A/Pair Film (2001).mkv", content("pair-a", 4096)),
			put("films", "Dir B/Pair Film (2001).mkv", content("pair-b", 4096)),
			put("films", "Anchor (2001).mkv", content("pair-anchor", 4096)),
			startWorker(),
			remember("a", "films", "Dir A/Pair Film (2001).mkv"),
			remember("b", "films", "Dir B/Pair Film (2001).mkv"),
			remove("films", "Dir A/Pair Film (2001).mkv"),
			put("films", "Dir C/Pair Film (2001).mkv", content("pair-c", 4096)),
			scanNow(),
			expectNotSameTitle("a", "films", "Dir C/Pair Film (2001).mkv"),
			expectNotSameTitle("b", "films", "Dir C/Pair Film (2001).mkv"),
			expectTitleState("a", true),
		)
	})
}

// TestPreUpgradeCombinedFilmKeepsIdentityAndSeparatesWhenGivenDifferentIDs
// verifies that titles combined before upgrading keep their identity and watch
// history across scans, and that adding different identifiers to their distinct
// versions in one scan separates them cleanly under the older version's ID.
func TestPreUpgradeCombinedFilmKeepsIdentityAndSeparatesWhenGivenDifferentIDs(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	const (
		keyA    = "Legacy Film (2001).mkv"
		keyB    = "Legacy.Film.2001.720p.mkv"
		taggedA = "Legacy Film (2001) {tmdb-101}.mkv"
		taggedB = "Legacy Film (2001) {tmdb-202}.mkv"
	)
	itemID, profileID := seedCombinedFilm(t, deploy, "Legacy Film", 2001,
		keyA, content("legacy-a", 4096),
		keyB, content("legacy-b", 4096))

	runSteps(t, deploy,
		startWorker(),
		remember("legacy", "films", keyA),
		func(scene *scenario) {
			if scene.ids["legacy"] != itemID {
				scene.t.Errorf("pre-upgrade title ID changed to %s; want %s", scene.ids["legacy"], itemID)
			}
		},
		expectSameTitle("legacy", "films", keyB),
		expectVersionsOf("legacy", 2),
		expectPlace(profileID, "legacy", 42000),
		expectNoLine(conflictLine),

		// Adding different IDs in one scan separates distinct versions cleanly.
		rename("films", keyA, taggedA),
		rename("films", keyB, taggedB),
		scanNow(),
		remember("second", "films", taggedB),
		expectSameTitle("legacy", "films", taggedA),
		expectNotSameTitle("legacy", "films", taggedB),
		expectPlace(profileID, "legacy", 42000),
		expectTitles(
			film("Legacy Film", 2001, "", "101", ""),
			film("Legacy Film", 2001, "", "202", ""),
		),
		expectLines("Split "+taggedB+" in location films from title {legacy}: it now reads as title {second}."),
		expectNoLine(conflictLine),
		expectNoLine(lookAlikeLine),

		// Subsequent scan stays stable with two separate titles and no conflict.
		scanNow(),
		expectSameTitle("legacy", "films", taggedA),
		expectSameTitle("second", "films", taggedB),
		expectNoLine(conflictLine),
		expectNoLine(lookAlikeLine),
	)
}

// TestConflictingIDsInsideOwnFolderAndUnseparableCases covers splitting two
// files combined via their own film folder, splitting three versions with one
// untagged, and reporting unseparable conflicts (identical bytes or held file).
func TestConflictingIDsInsideOwnFolderAndUnseparableCases(t *testing.T) {
	t.Run("own film folder separates cleanly on different imdb IDs", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		const (
			keyA    = "Folder Split (2001)/Folder Split (2001).mkv"
			keyB    = "Folder Split (2001)/Folder.Split.2001.720p.mkv"
			taggedA = "Folder Split (2001)/Folder Split (2001) [imdbid-tt0000111].mkv"
			taggedB = "Folder Split (2001)/Folder Split (2001) [imdbid-tt0000222].mkv"
		)
		runSteps(t, deploy,
			put("films", keyA, content("fsplit-a", 4096)),
			put("films", keyB, content("fsplit-b", 4096)),
			startWorker(),
			remember("first", "films", keyA),
			expectSameTitle("first", "films", keyB),
			rename("films", keyA, taggedA),
			rename("films", keyB, taggedB),
			scanNow(),
			remember("second", "films", taggedB),
			expectSameTitle("first", "films", taggedA),
			expectNotSameTitle("first", "films", taggedB),
			expectTitles(
				film("Folder Split", 2001, "", "", "tt0000111"),
				film("Folder Split", 2001, "", "", "tt0000222"),
			),
			expectNoLine(conflictLine),
			expectNoLine(lookAlikeLine),
		)
	})

	t.Run("three versions with first untagged separates the two tagged versions", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		const (
			keyU = "Three (2001)/Three (2001) a.mkv"
			keyA = "Three (2001)/Three (2001) b.mkv"
			keyB = "Three (2001)/Three (2001) c.mkv"
			tagA = "Three (2001)/Three (2001) b {tmdb-11}.mkv"
			tagB = "Three (2001)/Three (2001) c {tmdb-22}.mkv"
		)
		runSteps(t, deploy,
			put("films", keyU, content("three-u", 4096)),
			put("films", keyA, content("three-a", 4096)),
			put("films", keyB, content("three-b", 4096)),
			startWorker(),
			remember("first", "films", keyU),
			rename("films", keyA, tagA),
			rename("films", keyB, tagB),
			scanNow(),
			expectSameTitle("first", "films", tagA),
			expectNotSameTitle("first", "films", tagB),
			expectTitles(
				film("Three", 2001, "", "11", ""),
				film("Three", 2001, "", "22", ""),
			),
		)
	})

	t.Run("identical copies given different IDs stay together and report why", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		same := content("same-conflict", 4096)
		const (
			keyA = "Same Bytes (2001).mkv"
			keyB = "Same.Bytes.2001.720p.mkv"
			tagA = "Same Bytes (2001) {tmdb-301}.mkv"
			tagB = "Same Bytes (2001) {tmdb-302}.mkv"
		)
		runSteps(t, deploy,
			put("films", keyA, same),
			put("films", keyB, same),
			startWorker(),
			remember("film", "films", keyA),
			rename("films", keyA, tagA),
			rename("films", keyB, tagB),
			scanNow(),
			expectSameTitle("film", "films", tagA),
			expectSameTitle("film", "films", tagB),
			expectLines("Title {film} has files naming different identifiers (tmdb-301, tmdb-302) that were not separated because its files have the same bytes. Give its copies the same identifier, or replace one with a different file so they can be listed separately."),
		)
	})

	t.Run("waiting title given different IDs stays together and reports why", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		const (
			keyA = "Wait Film (2001)/Wait Film (2001).mkv"
			keyB = "Wait Film (2001)/Wait.Film.2001.720p.mkv"
			keyC = "Wait Film (2001)/Wait.Film.2001.4K.mkv"
			tagA = "Wait Film (2001)/Wait Film (2001) {tmdb-401}.mkv"
			tagB = "Wait Film (2001)/Wait.Film.2001.720p {tmdb-402}.mkv"
		)
		runSteps(t, deploy,
			put("films", keyA, content("wait-a", 4096)),
			put("films", keyB, content("wait-b", 4096)),
			put("shelf", keyC, content("wait-a", 4096)),
			startWorker(),
			remember("film", "films", keyA),
			expectSameTitle("film", "films", keyB),
			// Remove keyC so shelf loses 1 of 1 files; it is awaited while keyA and keyB stay present.
			remove("shelf", keyC),
			rename("films", keyA, tagA),
			rename("films", keyB, tagB),
			scanNow(),
			expectSameTitle("film", "films", tagA),
			expectSameTitle("film", "films", tagB),
			expectLines("Title {film} has files naming different identifiers (tmdb-401, tmdb-402) that were not separated because a file of it may still be there. Give its copies the same identifier, or replace one with a different file so they can be listed separately."),
		)
	})
}

// TestLookAlikeLineClearsWhenResolved verifies that giving one of two
// look-alike films a different identifier stops the look-alike report line.
func TestLookAlikeLineClearsWhenResolved(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", "Clear Film (2001).mkv", content("clear-a", 4096)),
		put("films", "Clear.Film.2001.720p.mkv", content("clear-b", 4096)),
		startWorker(),
		expectLinePattern(lookAlikeLine),
		rename("films", "Clear Film (2001).mkv", "Clear Film (2001) {tmdb-501}.mkv"),
		rename("films", "Clear.Film.2001.720p.mkv", "Clear Film (2001) {tmdb-502}.mkv"),
		scanNow(),
		expectNoLine(lookAlikeLine),
	)
}

// TestOwnFilmFolderSubfoldersAndLabelledCopiesStayOneTitle checks that copies
// inside subfolders of a film's own folder, and labelled copies (cuts, parts,
// editions) inside the film's own folder, stay one title per cut.
func TestOwnFilmFolderSubfoldersAndLabelledCopiesStayOneTitle(t *testing.T) {
	t.Run("subfolders inside film folder", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		runSteps(t, deploy,
			put("films", "Sub Film (2001)/Sub Film (2001).mkv", content("sub-root", 4096)),
			put("films", "Sub Film (2001)/4K/Sub Film (2001).mkv", content("sub-4k", 4096)),
			put("films", "Other Sub (2001)/1080p/Other Sub (2001).mkv", content("other-1080", 4096)),
			put("films", "Other Sub (2001)/2160p/Other Sub (2001).mkv", content("other-2160", 4096)),
			startWorker(),
			remember("sub", "films", "Sub Film (2001)/Sub Film (2001).mkv"),
			expectSameTitle("sub", "films", "Sub Film (2001)/4K/Sub Film (2001).mkv"),
			expectVersionsOf("sub", 2),
			remember("other", "films", "Other Sub (2001)/1080p/Other Sub (2001).mkv"),
			expectSameTitle("other", "films", "Other Sub (2001)/2160p/Other Sub (2001).mkv"),
			expectVersionsOf("other", 2),
			expectTitles(film("Sub Film", 2001, "", "", ""), film("Other Sub", 2001, "", "", "")),
			expectNoLine(lookAlikeLine),
		)
	})

	t.Run("labelled copies inside base film folder stay one title per cut", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		runSteps(t, deploy,
			put("films", "Cut Film (2001)/Cut Film (2001).mkv", content("cut-base", 4096)),
			put("films", "Cut Film (2001)/Cut Film (2001) - Extended.mkv", content("cut-ext-a", 4096)),
			put("films", "Cut Film (2001)/Cut Film (2001) - Extended 720p.mkv", content("cut-ext-b", 4096)),
			put("films", "Cut Film (2001)/Cut Film (2001) - Part 1.mkv", content("cut-p1-a", 4096)),
			put("films", "Cut Film (2001)/Cut Film (2001) - Part 1 720p.mkv", content("cut-p1-b", 4096)),
			put("films", "Cut Film (2001)/Cut Film (2001) {edition-Final} 1080p.mkv", content("cut-fin-a", 4096)),
			put("films", "Cut Film (2001)/Cut Film (2001) {edition-Final} 720p.mkv", content("cut-fin-b", 4096)),
			startWorker(),
			remember("ext", "films", "Cut Film (2001)/Cut Film (2001) - Extended.mkv"),
			expectSameTitle("ext", "films", "Cut Film (2001)/Cut Film (2001) - Extended 720p.mkv"),
			expectVersionsOf("ext", 2),
			remember("part", "films", "Cut Film (2001)/Cut Film (2001) - Part 1.mkv"),
			expectSameTitle("part", "films", "Cut Film (2001)/Cut Film (2001) - Part 1 720p.mkv"),
			expectVersionsOf("part", 2),
			remember("final", "films", "Cut Film (2001)/Cut Film (2001) {edition-Final} 1080p.mkv"),
			expectSameTitle("final", "films", "Cut Film (2001)/Cut Film (2001) {edition-Final} 720p.mkv"),
			expectVersionsOf("final", 2),
			expectTitles(
				film("Cut Film", 2001, "", "", ""),
				film("Cut Film", 2001, "Extended", "", ""),
				film("Cut Film", 2001, "Part 1", "", ""),
				film("Cut Film", 2001, "Final", "", ""),
			),
			expectNoLine(lookAlikeLine),
		)
	})
}

// TestUnfinishedCopyLeavesNoExtraTitleOrLostHistory checks that a scan running
// mid-copy (both a shorter partial file and a full-size blank pre-allocated
// file) hides rather than holds the old partial row once the copy finishes, so
// a later replacement upgrade still continues the original title and history.
func TestUnfinishedCopyLeavesNoExtraTitleOrLostHistory(t *testing.T) {
	full := content("copy-full", 200<<10)
	cases := []struct {
		name    string
		partial []byte
	}{
		{"shorter partial file", full[:len(full)/2]},
		{"full-size blank file", blank(len(full))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			deploy.disk("shelf")
			profile, savePlace := recordPlace("orig", 55000)
			runSteps(t, deploy,
				put("films", "Copy Film (2001).mkv", full),
				startWorker(),
				remember("orig", "films", "Copy Film (2001).mkv"),
				savePlace,
				// Scan runs while the copy to shelf is unfinished.
				put("shelf", "Copy Film (2001).mkv", tc.partial),
				scanNow(),
				// Copy finishes.
				put("shelf", "Copy Film (2001).mkv", full),
				scanNow(),
				expectFiles("held", 0),
				expectSameTitle("orig", "shelf", "Copy Film (2001).mkv"),
				expectTitles(film("Copy Film", 2001, "", "", "")),
				expectNoLine(lookAlikeLine),
				// Later upgrade removes both copies and adds a new encode.
				remove("films", "Copy Film (2001).mkv"),
				remove("shelf", "Copy Film (2001).mkv"),
				put("films", "Copy Film (2001) 2160p.mkv", content("copy-2160p", 4096)),
				scanNow("films", "shelf"),
				expectSameTitle("orig", "films", "Copy Film (2001) 2160p.mkv"),
				expectPlace(profile, "orig", 55000),
				expectTitles(film("Copy Film", 2001, "", "", "")),
			)
		})
	}
}

// TestHiddenNamesakeDoesNotBlockReplacement verifies that a hidden namesake left
// behind by an earlier deletion does not block a later one-scan upgrade of the
// current listed film.
func TestHiddenNamesakeDoesNotBlockReplacement(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	profile, savePlace := recordPlace("current", 64000)
	runSteps(t, deploy,
		put("films", "Swap Film (2001).mkv", content("swap-a", 4096)),
		put("films", "Anchor (2001).mkv", content("swap-anchor", 4096)),
		startWorker(),
		put("films", "Swap Film (2001) 1080p.mkv", content("swap-b", 4096)),
		scanNow(),
		remember("current", "films", "Swap Film (2001) 1080p.mkv"),
		savePlace,
		remove("films", "Swap Film (2001).mkv"),
		scanNow(),
		// Replace the sole listed copy in one scan; the hidden namesake is ignored.
		remove("films", "Swap Film (2001) 1080p.mkv"),
		put("films", "Swap Film (2001) 2160p.mkv", content("swap-c", 4096)),
		scanNow(),
		expectSameTitle("current", "films", "Swap Film (2001) 2160p.mkv"),
		expectPlace(profile, "current", 64000),
		expectNoLine(lookAlikeLine),
	)
}

// TestHeldReplacementContinuesHistoryAfterConfirmation verifies own-folder held
// replacement, bulk re-encode continuation after --gone, and that a namesake
// already present before a loss is never recombined by --gone.
func TestHeldReplacementContinuesHistoryAfterConfirmation(t *testing.T) {
	t.Run("own film folder matches held file immediately", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		profile, savePlace := recordPlace("orig", 31000)
		runSteps(t, deploy,
			put("films", "Own Held (2001)/Own Held (2001).mkv", content("own-held-a", 4096)),
			startWorker(),
			remember("orig", "films", "Own Held (2001)/Own Held (2001).mkv"),
			savePlace,
			remove("films", "Own Held (2001)/Own Held (2001).mkv"),
			put("films", "Own Held (2001)/Own Held (2001) 2160p.mkv", content("own-held-b", 4096)),
			scanNow(),
			expectSameTitle("orig", "films", "Own Held (2001)/Own Held (2001) 2160p.mkv"),
			expectPlace(profile, "orig", 31000),
			expectNoLine(lookAlikeLine),
		)
	})

	t.Run("bulk re-encode continues history after gone confirmation", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		pA, saveA := recordPlace("a", 11000)
		pB, saveB := recordPlace("b", 22000)
		pC, saveC := recordPlace("c", 33000)
		runSteps(t, deploy,
			put("films", "Bulk A (2001).mkv", content("bulk-a1", 4096)),
			put("films", "Bulk B (2001).mkv", content("bulk-b1", 4096)),
			put("films", "Bulk C (2001).mkv", content("bulk-c1", 4096)),
			put("films", "Bulk Keep (2001).mkv", content("bulk-keep", 4096)),
			startWorker(),
			remember("a", "films", "Bulk A (2001).mkv"),
			remember("b", "films", "Bulk B (2001).mkv"),
			remember("c", "films", "Bulk C (2001).mkv"),
			saveA, saveB, saveC,
			remove("films", "Bulk A (2001).mkv"),
			remove("films", "Bulk B (2001).mkv"),
			remove("films", "Bulk C (2001).mkv"),
			put("films", "Bulk A (2001) 1080p.mkv", content("bulk-a2", 4096)),
			put("films", "Bulk B (2001) 1080p.mkv", content("bulk-b2", 4096)),
			put("films", "Bulk C (2001) 1080p.mkv", content("bulk-c2", 4096)),
			scanNow(),
			expectFiles("held", 3),
			scanNow("films"),
			expectSameTitle("a", "films", "Bulk A (2001) 1080p.mkv"),
			expectSameTitle("b", "films", "Bulk B (2001) 1080p.mkv"),
			expectSameTitle("c", "films", "Bulk C (2001) 1080p.mkv"),
			expectPlace(pA, "a", 11000),
			expectPlace(pB, "b", 22000),
			expectPlace(pC, "c", 33000),
			expectNoLine(lookAlikeLine),
		)
	})

	t.Run("namesake present before loss is never recombined by gone", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		runSteps(t, deploy,
			put("films", "Old Twin (2001).mkv", content("old-twin-a", 4096)),
			put("shelf", "Old Twin (2001).mkv", content("old-twin-b", 4096)),
			startWorker(),
			remember("a", "films", "Old Twin (2001).mkv"),
			remember("b", "shelf", "Old Twin (2001).mkv"),
			expectNotSameTitle("a", "shelf", "Old Twin (2001).mkv"),
			remove("films", "Old Twin (2001).mkv"),
			scanNow(),
			expectFiles("held", 1),
			scanNow("films"),
			expectTitleState("a", true),
			expectSameTitle("b", "shelf", "Old Twin (2001).mkv"),
			expectNoLine(joinLine),
		)
	})

	t.Run("other film upgraded while held never joins into held title", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		runSteps(t, deploy,
			put("films", "Upgrade Twin (2001).mkv", content("up-twin-a", 4096)),
			put("shelf", "Upgrade Twin (2001).mkv", content("up-twin-b", 4096)),
			put("shelf", "Anchor (2001).mkv", content("up-twin-anchor", 4096)),
			startWorker(),
			remember("a", "films", "Upgrade Twin (2001).mkv"),
			remember("b", "shelf", "Upgrade Twin (2001).mkv"),
			expectNotSameTitle("a", "shelf", "Upgrade Twin (2001).mkv"),
			// Film A goes missing and is held.
			remove("films", "Upgrade Twin (2001).mkv"),
			scanNow(),
			expectFiles("held", 1),
			// Film B is replaced with a new file while Film A is held; B becomes hidden, C is listed.
			remove("shelf", "Upgrade Twin (2001).mkv"),
			put("shelf", "Upgrade Twin (2001) 2160p.mkv", content("up-twin-c", 4096)),
			scanNow(),
			expectTitleState("b", true),
			remember("c", "shelf", "Upgrade Twin (2001) 2160p.mkv"),
			// Confirming Film A gone must not join Film C into Film A.
			scanNow("films"),
			expectTitleState("a", true),
			expectNotSameTitle("a", "shelf", "Upgrade Twin (2001) 2160p.mkv"),
			expectNoLine(joinLine),
			expectLines("Confirmed gone title {a} was not joined with its new namesake: another title with the same name and year existed before the loss began. Give them the same identifier if they are one film."),
		)
	})

	t.Run("waiting namesake at confirmation never joins into held title", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		runSteps(t, deploy,
			put("films", "Wait Twin (2001).mkv", content("wait-twin-a", 4096)),
			put("shelf", "Wait Twin (2001).mkv", content("wait-twin-b", 4096)),
			startWorker(),
			remember("a", "films", "Wait Twin (2001).mkv"),
			remember("b", "shelf", "Wait Twin (2001).mkv"),
			remove("films", "Wait Twin (2001).mkv"),
			scanNow(),
			expectFiles("held", 1),
			// Unmount shelf so B is waiting, and add a new file in films.
			unmount("shelf"),
			put("films", "Wait Twin (2001) 1080p.mkv", content("wait-twin-c", 4096)),
			scanNow(),
			expectNotSameTitle("a", "films", "Wait Twin (2001) 1080p.mkv"),
			// Confirming films gone must not join C into A while B existed before the loss.
			scanNow("films"),
			expectTitleState("a", true),
			expectNotSameTitle("a", "films", "Wait Twin (2001) 1080p.mkv"),
			expectNoLine(joinLine),
			expectLines("Confirmed gone title {a} was not joined with its new namesake: another title with the same name and year existed before the loss began. Give them the same identifier if they are one film."),
		)
	})

	t.Run("namesake hidden before loss began does not block gone replacement", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		profile, savePlace := recordPlace("a", 88000)
		runSteps(t, deploy,
			put("films", "Earlier Hidden (2001).mkv", content("eh-a", 4096)),
			put("shelf", "Earlier Hidden (2001).mkv", content("eh-b", 4096)),
			put("shelf", "Anchor (2001).mkv", content("eh-anchor", 4096)),
			startWorker(),
			remember("a", "films", "Earlier Hidden (2001).mkv"),
			savePlace,
			// Film B is removed and hidden before Film A's loss begins.
			remove("shelf", "Earlier Hidden (2001).mkv"),
			scanNow(),
			// Now Film A is held and replaced during its loss.
			remove("films", "Earlier Hidden (2001).mkv"),
			put("films", "Earlier Hidden (2001) 1080p.mkv", content("eh-c", 4096)),
			scanNow(),
			expectFiles("held", 1),
			scanNow("films"),
			expectSameTitle("a", "films", "Earlier Hidden (2001) 1080p.mkv"),
			expectTitleState("a", false),
			expectPlace(profile, "a", 88000),
			expectNoLine(lookAlikeLine),
		)
	})

	t.Run("held file keeps its loss scan across more than ten intervening scans", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		profile, savePlace := recordPlace("orig", 44000)
		var heldScan int64
		steps := []op{
			put("films", "Long Hold (2001).mkv", content("long-hold-1", 4096)),
			startWorker(),
			remember("orig", "films", "Long Hold (2001).mkv"),
			savePlace,
			remove("films", "Long Hold (2001).mkv"),
			put("films", "Long Hold (2001) 1080p.mkv", content("long-hold-2", 4096)),
			scanNow(),
			expectFiles("held", 1),
			func(scene *scenario) {
				type scanRef struct {
					ID int64 `db:"changed_scan"`
				}
				rows := rowsOf[scanRef](scene.t, scene.deploy.db.Name,
					"SELECT changed_scan FROM media_sources WHERE state = 'held'")
				if len(rows) != 1 {
					scene.t.Fatalf("expected 1 held row, got %d", len(rows))
				}
				heldScan = rows[0].ID
			},
		}
		for range 12 {
			steps = append(steps, scanNow())
		}
		steps = append(steps,
			func(scene *scenario) {
				type countRow struct {
					N int `db:"n"`
				}
				rows := rowsOf[countRow](scene.t, scene.deploy.db.Name,
					fmt.Sprintf("SELECT count(*) AS n FROM scans WHERE id = %d", heldScan))
				if len(rows) != 1 || rows[0].N != 1 {
					scene.t.Fatalf("scan row %d for held file was pruned (count=%v)", heldScan, rows)
				}
			},
			scanNow("films"),
			expectSameTitle("orig", "films", "Long Hold (2001) 1080p.mkv"),
			expectTitleState("orig", false),
			expectPlace(profile, "orig", 44000),
			expectNoLine(lookAlikeLine),
		)
		runSteps(t, deploy, steps...)
	})

	t.Run("pre-loss namesake overwritten by staged file never joins", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		runSteps(t, deploy,
			put("films", "Staged Twin (2001).mkv", content("st-a", 4096)),
			put("shelf", "Staged Twin (2001).mkv", content("st-b", 4096)),
			startWorker(),
			remember("a", "films", "Staged Twin (2001).mkv"),
			remember("b", "shelf", "Staged Twin (2001).mkv"),
			expectNotSameTitle("a", "shelf", "Staged Twin (2001).mkv"),
			remove("films", "Staged Twin (2001).mkv"),
			scanNow(),
			expectFiles("held", 1),
			// Film B's upgrade arrives in incoming, then moves over B's path.
			put("shelf", "incoming/Staged Twin (2001).mkv", content("st-c", 4096)),
			scanNow(),
			rename("shelf", "incoming/Staged Twin (2001).mkv", "Staged Twin (2001).mkv"),
			scanNow(),
			expectTitleState("b", true),
			scanNow("films"),
			expectTitleState("a", true),
			expectNotSameTitle("a", "shelf", "Staged Twin (2001).mkv"),
			expectNoLine(joinLine),
			expectLines("Confirmed gone title {a} was not joined with its new namesake: another title with the same name and year existed before the loss began. Give them the same identifier if they are one film."),
		)
	})

	t.Run("post-loss waiting namesake blocks gone join", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		runSteps(t, deploy,
			put("films", "Post Wait (2001).mkv", content("pw-a", 4096)),
			startWorker(),
			remember("a", "films", "Post Wait (2001).mkv"),
			remove("films", "Post Wait (2001).mkv"),
			scanNow(),
			expectFiles("held", 1),
			// A namesake arrives after A's loss began, then is replaced so it is held too.
			put("shelf", "Post Wait (2001).mkv", content("pw-b", 4096)),
			scanNow(),
			remember("b", "shelf", "Post Wait (2001).mkv"),
			remove("shelf", "Post Wait (2001).mkv"),
			put("shelf", "Post Wait (2001) 2160p.mkv", content("pw-c", 4096)),
			scanNow(),
			expectFiles("held", 2),
			scanNow("films"),
			expectTitleState("a", true),
			expectNotSameTitle("a", "shelf", "Post Wait (2001) 2160p.mkv"),
			expectNoLine(joinLine),
			expectLines("Confirmed gone title {a} was not joined with its new namesake: another title with the same name and year is waiting on a missing file. Give them the same identifier if they are one film."),
		)
	})

	t.Run("namesake listed beside second copy before that copy is removed never joins", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			tail []op
		}{
			{
				name: "second copy held before gone",
				tail: []op{
					remove("shelf", "Two Copy (2001) {tmdb-77}.mkv"),
					scanNow(),
					expectFiles("held", 2),
					scanNow("films", "shelf"),
				},
			},
			{
				name: "second copy removed in gone scan",
				tail: []op{
					remove("shelf", "Two Copy (2001) {tmdb-77}.mkv"),
					scanNow("films", "shelf"),
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deploy := newRig(t)
				deploy.disk("films")
				deploy.disk("shelf")
				steps := []op{
					put("films", "Two Copy (2001) {tmdb-77}.mkv", content("tc-a", 4096)),
					put("shelf", "Two Copy (2001) {tmdb-77}.mkv", content("tc-b", 4096)),
					startWorker(),
					remember("orig", "films", "Two Copy (2001) {tmdb-77}.mkv"),
					expectSameTitle("orig", "shelf", "Two Copy (2001) {tmdb-77}.mkv"),
					// First copy is removed and held while second copy stays present.
					remove("films", "Two Copy (2001) {tmdb-77}.mkv"),
					scanNow(),
					expectFiles("held", 1),
					// An untagged namesake arrives while the second copy is still playing.
					put("films", "Two Copy (2001).mkv", content("tc-other", 4096)),
					scanNow(),
					expectNotSameTitle("orig", "films", "Two Copy (2001).mkv"),
				}
				steps = append(steps, tc.tail...)
				steps = append(steps,
					expectTitleState("orig", true),
					expectNotSameTitle("orig", "films", "Two Copy (2001).mkv"),
					expectNoLine(joinLine),
				)
				runSteps(t, deploy, steps...)
			})
		}
	})
}

// TestRenamingOneSameIDCopyStaysOnItsTitle checks that renaming one copy whose
// identifier already matches its current title never creates a second title or
// emits spurious Split/Join lines, whether other copies are mounted or away.
func TestRenamingOneSameIDCopyStaysOnItsTitle(t *testing.T) {
	t.Run("both locations mounted", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		runSteps(t, deploy,
			put("films", "Example Film (2001) {tmdb-10}.mkv", content("id-ren-a", 4096)),
			put("shelf", "Example Film (2001) {tmdb-10}.mkv", content("id-ren-b", 4096)),
			startWorker(),
			remember("film", "films", "Example Film (2001) {tmdb-10}.mkv"),
			expectSameTitle("film", "shelf", "Example Film (2001) {tmdb-10}.mkv"),
			rename("films", "Example Film (2001) {tmdb-10}.mkv", "Exemple Film (2001) {tmdb-10}.mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Exemple Film (2001) {tmdb-10}.mkv"),
			expectSameTitle("film", "shelf", "Example Film (2001) {tmdb-10}.mkv"),
			expectNoLine(splitLine),
			expectNoLine(joinLine),
		)
	})

	t.Run("other location unmounted", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.disk("shelf")
		runSteps(t, deploy,
			put("films", "Example Film (2001) {tmdb-10}.mkv", content("id-away-a", 4096)),
			put("shelf", "Example Film (2001) {tmdb-10}.mkv", content("id-away-b", 4096)),
			startWorker(),
			remember("film", "films", "Example Film (2001) {tmdb-10}.mkv"),
			unmount("shelf"),
			rename("films", "Example Film (2001) {tmdb-10}.mkv", "Exemple Film (2001) {tmdb-10}.mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Exemple Film (2001) {tmdb-10}.mkv"),
			expectListedFilms(1),
			expectNoLine(splitLine),
			expectNoLine(joinLine),
		)
	})
}

// TestThreeLookAlikeFilmsEmitOneReportLine verifies that a group of three
// namesakes emits a single look-alike report line rather than three pairwise ones.
func TestThreeLookAlikeFilmsEmitOneReportLine(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", "Trio Film (2001) a.mkv", content("trio-a", 4096)),
		put("films", "Trio Film (2001) b.mkv", content("trio-b", 4096)),
		put("films", "Trio Film (2001) c.mkv", content("trio-c", 4096)),
		startWorker(),
		expectListedFilms(3),
		expectLineCount("3 listed films look alike (Trio Film, 2001):", 1),
		expectLines("3 listed films look alike (Trio Film, 2001): Trio Film (2001) a.mkv in location films, Trio Film (2001) b.mkv in location films, Trio Film (2001) c.mkv in location films. All are listed. If they are different films, give each an identifier; if they are copies of one film, give them the same identifier or keep them together in the film's own folder (named with the film's name and year)."),
	)
}

//go:build integration

package collection_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

// onBothStores runs check against a films location on disk and one in object
// storage. The path of each root itself holds a system folder's name, which
// must count for nothing.
func onBothStores(t *testing.T, check func(t *testing.T, deploy *rig)) {
	t.Run("disk", func(t *testing.T) {
		deploy := newRig(t)
		folder := filepath.Join(t.TempDir(), "#recycle")
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		deploy.places["films"] = place{remote: store.NewPosix(folder), folder: folder}
		deploy.lines = append(deploy.lines, diskLines("films", folder)...)
		check(t, deploy)
	})
	t.Run("object storage", func(t *testing.T) {
		deploy := newRig(t)
		deploy.objectsUnder("films", "seaweedfs", "@eaDir/")
		check(t, deploy)
	})
}

// putAside writes a file into a system folder of a location. No listing has it,
// so it is removed by name when the check ends.
func (deploy *rig) putAside(name, key string, body []byte) {
	deploy.t.Helper()
	deploy.put(name, key, body)
	remote := deploy.places[name].remote
	deploy.t.Cleanup(func() {
		if err := remote.Delete(context.Background(), key); err != nil {
			deploy.t.Errorf("delete a fixture: %v", err)
		}
	})
}

// setAside leaves the location and the database as a release that listed system
// folders left them: the file of the row at key is at aside, and is recorded there.
func setAside(name, key, aside string, body []byte) op {
	return func(scene *scenario) {
		scene.t.Helper()
		scene.deploy.putAside(name, aside, body)
		scene.deploy.remove(name, key)
		recordAside(name, key, aside)(scene)
	}
}

// recordAside changes only the database: the row of the file at key is recorded
// at aside.
func recordAside(name, key, aside string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		conn := servertest.Connect(scene.t, scene.deploy.db.Name)
		defer conn.Close(context.Background())
		tag, err := conn.Exec(context.Background(),
			"UPDATE media_sources SET store_key = $3 WHERE location = $1 AND store_key = $2", name, key, aside)
		if err != nil || tag.RowsAffected() != 1 {
			scene.t.Fatalf("record %s at %s: %d rows, %v", key, aside, tag.RowsAffected(), err)
		}
	}
}

// expectBytes checks that the file at key holds exactly body.
func expectBytes(name, key string, body []byte) op {
	return func(scene *scenario) {
		scene.t.Helper()
		reader, _, err := scene.deploy.places[name].remote.Open(context.Background(), key, 0, "")
		if err != nil {
			scene.t.Errorf("open %s: %v", key, err)
			return
		}
		defer reader.Close()
		got, err := io.ReadAll(reader)
		if err != nil || !bytes.Equal(got, body) {
			scene.t.Errorf("%s changed: %d bytes, %v", key, len(got), err)
		}
	}
}

func asideKey(key string) string { return "#recycle/" + key }

func expectAsideLine(label, key string) op {
	return expectLines(fmt.Sprintf("Hidden %s in location films, of title {%s}: it is in a recycle bin or system folder.", asideKey(key), label))
}

func TestNoScanListsWhatIsInARecycleBinOrSystemFolder(t *testing.T) {
	onBothStores(t, func(t *testing.T, deploy *rig) {
		for _, key := range []string{"Keep 01 (2001).mkv", "Recycle/Keep 02 (2001).mkv", "#recycled/Keep 03 (2001).mkv"} {
			deploy.put("films", key, content(key, 2048))
		}
		aside := []string{
			"#recycle/Aside 01 (2001).mkv", "deep/er/#Recycle/Aside 02 (2001).mkv", "@EADIR/Aside 03 (2001).mkv",
			".Trash-1000/Aside 04 (2001).mkv", "$recycle.bin/Aside 05 (2001).mkv", "System Volume Information/Aside 06 (2001).mkv",
		}
		for _, key := range aside {
			deploy.putAside("films", key, content(key, 2048))
		}
		steps := []op{startWorker(), expectFiles("present", 3), expectFiles("hidden", 0), expectTitles(titleSet("Keep", 3)...)}
		for _, key := range aside {
			steps = append(steps, expectBytes("films", key, content(key, 2048)))
		}
		runSteps(t, deploy, steps...)
	})
}

// TestKnownFilesInARecycleBinAreHiddenAndComeBackWhenTakenOut checks a
// location most of whose files are in its recycle bin: they are hidden, not
// held, the location is not taken for one that is away, and a file taken out is
// the same title with its watch history.
func TestKnownFilesInARecycleBinAreHiddenAndComeBackWhenTakenOut(t *testing.T) {
	onBothStores(t, func(t *testing.T, deploy *rig) {
		deploy.disk("other")
		keys := func(index int) string { return filmKey("Aside", index) }
		body := func(index int) []byte {
			if index == 7 {
				return blank(2048) // No content identity: held, were it only missing.
			}
			return content(keys(index), 2048)
		}
		steps := filmSet("films", "Keep", 3)
		for index := 1; index <= 7; index++ {
			steps = append(steps, put("films", keys(index), body(index)))
		}
		steps = append(steps, startWorker(),
			remember("one", "films", keys(1)),
			remember("blank", "films", keys(7)),
			remember("kept", "films", filmKey("Keep", 1)),
			watched("one"),
		)
		for index := 1; index <= 7; index++ {
			steps = append(steps, setAside("films", keys(index), asideKey(keys(index)), body(index)))
		}
		moved := filmKey("Keep", 1)
		steps = append(steps,
			// An ordinary file that moves to another location in the same scan
			// still takes its title there.
			put("other", moved, content(moved, 2048)),
			remove("films", moved),
			scanNow(),
			expectFiles("hidden", 7),
			expectFiles("held", 0),
			expectFiles("present", 3),
			expectSameTitle("kept", "other", moved),
			expectTitles(titleSet("Keep", 3)...),
			expectTitleState("one", true),
			expectAsideLine("one", keys(1)),
			expectAsideLine("blank", keys(7)),
		)
		for index := 1; index <= 7; index++ {
			steps = append(steps, expectBytes("films", asideKey(keys(index)), body(index)))
		}
		back := "Returned/" + keys(1)
		steps = append(steps,
			put("films", back, body(1)),
			remove("films", asideKey(keys(1))),
			scanNow(),
			expectSameTitle("one", "films", back),
			expectTitleState("one", false),
			expectStillWatched("one"),
		)
		runSteps(t, deploy, steps...)
	})
}

// watched keeps a place in the title remembered as label, for a new profile.
func watched(label string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		conn := servertest.Connect(scene.t, scene.deploy.db.Name)
		defer conn.Close(context.Background())
		if _, err := conn.Exec(context.Background(), `
			WITH account AS (INSERT INTO accounts (issuer, subject) VALUES ('https://id.example.test', 'viewer') RETURNING id),
			profile AS (INSERT INTO profiles (account_id, name) SELECT id, 'viewer' FROM account RETURNING id)
			INSERT INTO places (profile_id, title_id, position_ms, moved_at, played_at)
			SELECT id, $1::uuid, 5000, now(), now() FROM profile`, scene.ids[label]); err != nil {
			scene.t.Fatal(err)
		}
	}
}

func expectStillWatched(label string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		query := fmt.Sprintf("SELECT count(*) FROM places WHERE title_id = '%s' AND position_ms = 5000", scene.ids[label])
		if got := servertest.CountRows(scene.t, scene.deploy.db.Name, query); got != 1 {
			scene.t.Errorf("title %s has %d kept places; want 1", label, got)
		}
	}
}

// TestALossBesideARecycleBinIsJudgedAgainstOrdinaryFilesAlone checks that what
// is in a recycle bin does not hide a real loss among the other files.
func TestALossBesideARecycleBinIsJudgedAgainstOrdinaryFilesAlone(t *testing.T) {
	onDiskFilms(t, func() []op {
		steps := append(filmSet("films", "Keep", 3), filmSet("films", "Aside", 7)...)
		steps = append(steps, startWorker())
		for index := 1; index <= 7; index++ {
			key := filmKey("Aside", index)
			steps = append(steps, setAside("films", key, asideKey(key), content(key, 2048)))
		}
		steps = append(steps, removeFilms("films", "Keep", 1, 2)...)
		return append(steps,
			scanNow(),
			expectFiles("hidden", 7),
			expectFiles("held", 2),
			expectLinePattern(heldSummary(2, 3)),
			expectTitles(titleSet("Keep", 3)...),
		)
	}()...)
}

// TestFilesDeletedFromARecycleBinAreHidden checks files recorded in a recycle
// bin that was emptied since: those an earlier scan already held, and one no
// scan has missed yet. None stays listed as a film that can't be played.
func TestFilesDeletedFromARecycleBinAreHidden(t *testing.T) {
	onBothStores(t, func(t *testing.T, deploy *rig) {
		steps := append(filmSet("films", "Keep", 1), filmSet("films", "Aside", 5)...)
		steps = append(steps, startWorker())
		steps = append(steps, removeFilms("films", "Aside", 1, 4)...)
		steps = append(steps, scanNow(), expectFiles("held", 4), expectFiles("present", 2),
			remove("films", filmKey("Aside", 5)))
		for index := 1; index <= 5; index++ {
			key := filmKey("Aside", index)
			steps = append(steps, recordAside("films", key, asideKey(key)))
		}
		runSteps(t, deploy, append(steps,
			scanNow(),
			expectFiles("held", 0),
			expectFiles("hidden", 5),
			expectTitles(titleSet("Keep", 1)...),
		)...)
	})
}

// TestAShowKeepsTheEpisodesOutsideARecycleBin checks a show that keeps some
// episodes and loses others, and one that is in the recycle bin only.
func TestAShowKeepsTheEpisodesOutsideARecycleBin(t *testing.T) {
	key := func(show string, number int) string {
		return fmt.Sprintf("%s/Season 01/%s S01E%02d.mkv", show, show, number)
	}
	steps := []op{}
	kept := []string{key("Tidewater", 1), key("Tidewater", 2), key("Tidewater", 3)}
	lost := []string{key("Tidewater", 4), key("Tidewater", 5), key("Tidewater", 6), key("Lantern", 1), key("Lantern", 2)}
	for _, each := range slices.Concat(kept, lost) {
		steps = append(steps, put("films", each, content(each, 2048)))
	}
	steps = append(steps, startWorker())
	for _, each := range lost {
		steps = append(steps, setAside("films", each, asideKey(each), content(each, 2048)))
	}
	onDiskFilms(t, append(steps,
		scanNow(),
		expectFiles("present", 3),
		expectFiles("hidden", 5),
		expectFiles("held", 0),
		expectTitles(
			episode("Tidewater", -1, 1, 1, 1, "", ""),
			episode("Tidewater", -1, 1, 2, 2, "", ""),
			episode("Tidewater", -1, 1, 3, 3, "", ""),
		),
	)...)
}

// TestAScheduledScanHidesKnownFilesInARecycleBin checks that they are not left
// as they were for the grace a scheduled scan gives a move.
func TestAScheduledScanHidesKnownFilesInARecycleBin(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	for index := 1; index <= 3; index++ {
		key := filmKey("Aside", index)
		deploy.put("films", key, content(key, 2048))
	}
	scanner := openTestPool(t, deploy)
	runFullRequest(t, deploy, scanner)
	scene := &scenario{t: t, deploy: deploy, ids: map[string]string{}}
	for index := 1; index <= 3; index++ {
		key := filmKey("Aside", index)
		setAside("films", key, asideKey(key), content(key, 2048))(scene)
	}
	runOneScheduled(t, deploy, scanner)
	expectFiles("hidden", 3)(scene)
	expectFiles("held", 0)(scene)
}

// TestAWatchedFolderHintListsNothingInARecycleBin checks hints for a recycle
// bin, and for the folder that holds one.
func TestAWatchedFolderHintListsNothingInARecycleBin(t *testing.T) {
	onBothStores(t, func(t *testing.T, deploy *rig) {
		deploy.migrate()
		scanner, pool, _ := openCountingScanner(t, deploy, 0)
		runFullRequest(t, deploy, scanner)
		deploy.put("films", "Films/Keep 01 (2001).mkv", nonBlankBytes(1, 4096))
		deploy.putAside("films", "Films/#recycle/Aside 01 (2001).mkv", nonBlankBytes(2, 4096))
		for _, folder := range []string{"Films", "Films/#recycle"} {
			if err := collection.AddHint(context.Background(), pool, collection.Hint{
				Location: "films", Folder: folder, Kind: collection.HintFolder,
			}); err != nil {
				t.Fatal(err)
			}
		}
		settleAllNow(t, pool)
		runScannerUntil(t, scanner, func() bool {
			return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
		})
		scene := &scenario{t: t, deploy: deploy, ids: map[string]string{}}
		expectFiles("present", 1)(scene)
		expectTitles(titleSet("Keep", 1)...)(scene)
	})
}

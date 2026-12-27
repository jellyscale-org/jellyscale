//go:build integration

package collection_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// op is one step of a scenario: a change to a location, a scan, or a check of
// what the scan made. A scenario runs its steps in order.
type op func(*scenario)

// scenario is one run of steps against a rig. ids remembers the title IDs the
// steps name, by label, and the report lines may use them as {label}. lastScan
// is the scan whose report notes the scenario's report assertions read.
type scenario struct {
	t        *testing.T
	deploy   *rig
	worker   *servertest.Process
	ids      map[string]string
	lastScan int64
}

var finishedIDLine = regexp.MustCompile(`(?m)^Scan ([0-9]+) finished: `)

func lastFinishedID(process *servertest.Process) int64 {
	found := finishedIDLine.FindAllStringSubmatch(process.Out().String(), -1)
	if len(found) == 0 {
		return 0
	}
	id, _ := strconv.ParseInt(found[len(found)-1][1], 10, 64)
	return id
}

func (scene *scenario) reportLines() []string {
	scene.t.Helper()
	if scene.lastScan > 0 {
		return scene.deploy.reportNotes(scene.lastScan)
	}
	return scene.deploy.report()
}

// runSteps runs steps in order against deploy.
func runSteps(t *testing.T, deploy *rig, steps ...op) {
	t.Helper()
	scene := &scenario{t: t, deploy: deploy, ids: map[string]string{}}
	for _, step := range steps {
		step(scene)
	}
}

// startWorker migrates the database and starts the worker, which scans at its
// start. It waits for that first scan and for readers to settle, so later file
// edits cannot race checks of rows from the start scan.
func startWorker() op {
	return func(scene *scenario) {
		scene.deploy.migrate()
		scene.worker = scene.deploy.worker()
		scene.deploy.awaitFinished(scene.worker, 1)
		scene.lastScan = lastFinishedID(scene.worker)
		scene.deploy.awaitReadersAtRest()
	}
}

// put writes a file. Before startWorker, it is part of the first scan.
func put(name, key string, body []byte) op {
	return func(scene *scenario) { scene.deploy.put(name, key, body) }
}

// remove deletes a file.
func remove(name, key string) op {
	return func(scene *scenario) { scene.deploy.remove(name, key) }
}

// rename gives a file a new key in its location.
func rename(name, key, newKey string) op {
	return func(scene *scenario) { scene.deploy.rename(name, key, newKey) }
}

// copyTo copies a file, and keeps the original.
func copyTo(from, key, to, newKey string) op {
	return func(scene *scenario) { scene.deploy.copyKey(from, key, to, newKey) }
}

// unmount takes a folder of a disk location away with its files: the location no
// longer answers.
func unmount(name string) op {
	return func(scene *scenario) {
		if err := os.RemoveAll(scene.deploy.places[name].folder); err != nil {
			scene.t.Fatalf("take the folder of %s away: %v", name, err)
		}
	}
}

// remount makes the folder of a disk location again, empty, so the location
// answers with no files.
func remount(name string) op {
	return func(scene *scenario) {
		if err := os.MkdirAll(scene.deploy.places[name].folder, 0o755); err != nil {
			scene.t.Fatalf("make the folder of %s again: %v", name, err)
		}
	}
}

// scanNow asks for a scan, with the names of gone locations, waits for that
// exact scan to finish, and waits for readers to settle before later steps.
func scanNow(gone ...string) op {
	return func(scene *scenario) {
		id := scene.deploy.requestScan(gone...)
		scene.deploy.awaitScan(scene.worker, id)
		scene.lastScan = id
		scene.deploy.awaitReadersAtRest()
	}
}

// scanWithoutReaders asks for a scan and waits for that exact scan to finish,
// without waiting for readers to check every row it added.
func scanWithoutReaders(gone ...string) op {
	return func(scene *scenario) {
		id := scene.deploy.requestScan(gone...)
		scene.deploy.awaitScan(scene.worker, id)
		scene.lastScan = id
	}
}

// undeclare takes a location out of the configuration and starts a worker that
// reads the new configuration, which scans at its start.
func undeclare(name string) op {
	return func(scene *scenario) {
		scene.worker.Kill()
		scene.deploy.undeclare(name)
		scene.worker = scene.deploy.worker()
		scene.deploy.awaitFinished(scene.worker, 1)
		scene.lastScan = lastFinishedID(scene.worker)
		scene.deploy.awaitReadersAtRest()
	}
}

// remember keeps the title of the file that is present at key in location, under label.
func remember(label, name, key string) op {
	return func(scene *scenario) { scene.ids[label] = scene.presentTitle(name, key) }
}

// presentTitle returns the title of the present row of a file.
func (scene *scenario) presentTitle(name, key string) string {
	scene.t.Helper()
	for _, file := range scene.deploy.files() {
		if file.Location == name && file.Key == key && file.State == "present" {
			return file.ItemID
		}
	}
	scene.t.Fatalf("no present row for %s in %s; the rows: %v", key, name, scene.deploy.files())
	return ""
}

// expectSameTitle checks that the file at key in location is still the title remembered as label.
func expectSameTitle(label, name, key string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		if got := scene.presentTitle(name, key); got != scene.ids[label] {
			scene.t.Errorf("%s in %s is title %s; want %s, the title remembered as %s", key, name, got, scene.ids[label], label)
		}
	}
}

// expectTitleState checks that the title remembered as label is hidden, or listed.
func expectTitleState(label string, hidden bool) op {
	return func(scene *scenario) {
		scene.t.Helper()
		for _, row := range scene.deploy.titles() {
			if row.ID == scene.ids[label] {
				if row.Hidden != hidden {
					scene.t.Errorf("title %s (%s) hidden = %v; want %v", row.ID, label, row.Hidden, hidden)
				}
				return
			}
		}
		scene.t.Errorf("title %s (%s) is not in the store", scene.ids[label], label)
	}
}

// expectMerged checks that the title remembered as label is joined into the one remembered as into.
func expectMerged(label, into string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		for _, row := range scene.deploy.titles() {
			if row.ID == scene.ids[label] {
				if row.MergedInto != scene.ids[into] {
					scene.t.Errorf("title %s (%s) is merged into %q; want %s (%s)", row.ID, label, row.MergedInto, scene.ids[into], into)
				}
				return
			}
		}
		scene.t.Errorf("title %s (%s) is not in the store", scene.ids[label], label)
	}
}

// expectFiles checks how many stored file rows are in state (present, held or hidden).
func expectFiles(state string, want int) op {
	return func(scene *scenario) {
		scene.t.Helper()
		count := 0
		for _, file := range scene.deploy.files() {
			if file.State == state {
				count++
			}
		}
		if count != want {
			scene.t.Errorf("%d file rows are %s; want %d. Rows: %v", count, state, want, scene.deploy.files())
		}
	}
}

// expectTitles checks the films and episodes listed, each read the way a person
// reads it (see film and episode), and that the shows listed are the shows of
// those episodes.
func expectTitles(want ...string) op {
	return expectTitlesAndShows(distinctShows(want), want...)
}

// expectTitlesAndShows is expectTitles with the number of shows given, for a
// check where two listed shows read as one name.
func expectTitlesAndShows(shows int, want ...string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		got, listedShows := readings(scene.deploy.titles())
		slices.Sort(want)
		missing, extra := diff(want, got)
		if len(missing) > 0 || len(extra) > 0 || len(want) != len(got) {
			scene.t.Errorf("the listed films and episodes differ.\nmissing:\n%s\nextra:\n%s", strings.Join(missing, "\n"), strings.Join(extra, "\n"))
		}
		if listedShows != shows {
			scene.t.Errorf("%d shows are listed; want %d", listedShows, shows)
		}
	}
}

// expectListedFilms checks how many films are listed, whatever they are called.
func expectListedFilms(want int) op {
	return func(scene *scenario) {
		scene.t.Helper()
		count := 0
		for _, row := range listed(scene.deploy.titles()) {
			if row.Kind == "film" {
				count++
			}
		}
		if count != want {
			scene.t.Errorf("%d films are listed; want %d", count, want)
		}
	}
}

// expectFilmNames checks the films listed by name, year and label alone, each as
// name|year|label, so that a check does not fix which identifier a joined title keeps.
func expectFilmNames(want ...string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		var got []string
		for _, row := range listed(scene.deploy.titles()) {
			if row.Kind == "film" {
				got = append(got, fmt.Sprintf("%s|%d|%s", row.Name, row.Year, row.Label))
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			scene.t.Errorf("the listed films are %v; want %v", got, want)
		}
	}
}

// expectLinePattern checks that at least one line of the report matches pattern.
func expectLinePattern(pattern *regexp.Regexp) op {
	return func(scene *scenario) {
		scene.t.Helper()
		report := scene.reportLines()
		if !slices.ContainsFunc(report, pattern.MatchString) {
			scene.t.Errorf("the report has no line matching %s. Its lines:\n%s", pattern, strings.Join(report, "\n"))
		}
	}
}

// expectLineCount checks that the report has want lines that start with prefix.
func expectLineCount(prefix string, want int) op {
	return func(scene *scenario) {
		scene.t.Helper()
		count := 0
		for _, line := range scene.reportLines() {
			if strings.HasPrefix(line, prefix) {
				count++
			}
		}
		if count != want {
			scene.t.Errorf("the report has %d lines starting %q; want %d", count, prefix, want)
		}
	}
}

// expectNotSameTitle checks that the file at key in location is a title other than the one remembered as label.
func expectNotSameTitle(label, name, key string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		if got := scene.presentTitle(name, key); got == scene.ids[label] {
			scene.t.Errorf("%s in %s is the title remembered as %s (%s); want another title", key, name, label, got)
		}
	}
}

// expectLinkedTo checks that the title remembered as label links to the one remembered as into.
func expectLinkedTo(label, into string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		for _, row := range scene.deploy.titles() {
			if row.ID == scene.ids[label] {
				if row.LinkedTo != scene.ids[into] {
					scene.t.Errorf("title %s (%s) links to %q; want %s (%s)", row.ID, label, row.LinkedTo, scene.ids[into], into)
				}
				return
			}
		}
		scene.t.Errorf("title %s (%s) is not in the store", scene.ids[label], label)
	}
}

// expectVersionsOf checks how many versions the title remembered as label has: its
// present files, counted by their content identities.
func expectVersionsOf(label string, want int) op {
	return func(scene *scenario) {
		scene.t.Helper()
		identities := map[string]bool{}
		for _, file := range scene.deploy.files() {
			if file.ItemID == scene.ids[label] && file.State == "present" {
				identities[file.Identity] = true
			}
		}
		if len(identities) != want {
			scene.t.Errorf("title %s (%s) has %d versions; want %d", scene.ids[label], label, len(identities), want)
		}
	}
}

// rememberShow keeps the show of the episode at key in location, under label.
func rememberShow(label, name, key string) op {
	return func(scene *scenario) {
		scene.ids[label] = scene.showOf(name, key)
	}
}

// expectShowOf checks that the episode at key in location belongs to the show remembered as label.
func expectShowOf(label, name, key string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		if got := scene.showOf(name, key); got != scene.ids[label] {
			scene.t.Errorf("%s in %s is in show %s; want %s, the show remembered as %s", key, name, got, scene.ids[label], label)
		}
	}
}

// showOf returns the show of the episode whose present file is at key in location.
func (scene *scenario) showOf(name, key string) string {
	scene.t.Helper()
	byID := map[string]titleRow{}
	titles := scene.deploy.titles()
	for _, row := range titles {
		byID[row.ID] = row
	}
	episodeRow := byID[scene.presentTitle(name, key)]
	return byID[byID[episodeRow.Parent].Parent].ID
}

// expectDuplicateLine checks that the report names two listed episodes of a show
// with the same numbers, each by its key in the location, in either order.
func expectDuplicateLine(show string, season, episodeNumber int, keyA, keyB string) op {
	pattern := regexp.MustCompile(fmt.Sprintf(`^%s has two listed episodes numbered season %d, episode %d: (.+) in location films and (.+) in location films\. Both are listed\. If they are different episodes, give one its own number\.$`,
		regexp.QuoteMeta(show), season, episodeNumber))
	return func(scene *scenario) {
		scene.t.Helper()
		report := scene.reportLines()
		for _, line := range report {
			found := pattern.FindStringSubmatch(line)
			if found != nil && slices.Equal(sortedPair(found[1], found[2]), sortedPair(keyA, keyB)) {
				return
			}
		}
		scene.t.Errorf("the report has no duplicate line for %s %d:%d between %q and %q. Its lines:\n%s", show, season, episodeNumber, keyA, keyB, strings.Join(report, "\n"))
	}
}

// sortedPair returns a and b in order.
func sortedPair(first, second string) []string {
	pair := []string{first, second}
	slices.Sort(pair)
	return pair
}

// unreadable makes the file at key in a disk location refuse every read. It is readable again when the check ends.
func unreadable(name, key string) op {
	return func(scene *scenario) {
		path := filepath.Join(scene.deploy.places[name].folder, key)
		if err := os.Chmod(path, 0); err != nil {
			scene.t.Fatal(err)
		}
		scene.t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
	}
}

// readable makes the file at key in a disk location readable again.
func readable(name, key string) op {
	return func(scene *scenario) {
		if err := os.Chmod(filepath.Join(scene.deploy.places[name].folder, key), 0o644); err != nil {
			scene.t.Fatal(err)
		}
	}
}

// link makes a symbolic link at key in a disk location, to target.
func link(name, key, target string) op {
	return func(scene *scenario) {
		path := filepath.Join(scene.deploy.places[name].folder, key)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			scene.t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			scene.t.Fatal(err)
		}
	}
}

// requestOnly asks for a scan and returns without waiting for it.
func requestOnly(gone ...string) op {
	return func(scene *scenario) {
		if code, out := scene.deploy.request(gone...); code != 0 {
			scene.t.Fatalf("scan request exited %d:\n%s", code, out)
		}
	}
}

// awaitWorkerSays waits until the worker's output matches pattern.
func awaitWorkerSays(pattern *regexp.Regexp) op {
	return func(scene *scenario) {
		scene.t.Helper()
		deadline := time.Now().Add(waitBound)
		for !pattern.MatchString(scene.worker.Out().String()) {
			if time.Now().After(deadline) {
				scene.t.Fatalf("the worker never printed a line matching %s; its output:\n%s", pattern, scene.worker.Out().String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// execSQL runs sql on the check's database, and runs drop when the check ends, so
// that what sql adds (a trigger, a function) is removed even when the check fails.
func execSQL(sql, drop string) op {
	return func(scene *scenario) {
		scene.t.Cleanup(func() { servertest.RunSQL(scene.t, scene.deploy.db.Name, drop) })
		servertest.RunSQL(scene.t, scene.deploy.db.Name, sql)
	}
}

// dropSQL runs drop on the check's database now.
func dropSQL(drop string) op {
	return func(scene *scenario) { servertest.RunSQL(scene.t, scene.deploy.db.Name, drop) }
}

// expectLines checks that the report has each line, after {label} is replaced by the title remembered as label.
func expectLines(templates ...string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		report := scene.reportLines()
		for _, template := range templates {
			line := expand(template, scene.ids)
			if !slices.Contains(report, line) {
				scene.t.Errorf("the report has no line %q. Its lines:\n%s", line, strings.Join(report, "\n"))
			}
		}
	}
}

// expectNoLine checks that no line of the report matches pattern.
func expectNoLine(pattern *regexp.Regexp) op {
	return func(scene *scenario) {
		scene.t.Helper()
		report := scene.reportLines()
		for _, line := range report {
			if pattern.MatchString(line) {
				scene.t.Errorf("the report has the line %q, which must not be there. Its lines:\n%s", line, strings.Join(report, "\n"))
			}
		}
	}
}

// expand replaces each {label} in template with the title ID remembered as label.
func expand(template string, ids map[string]string) string {
	var pairs []string
	for label, id := range ids {
		pairs = append(pairs, "{"+label+"}", id)
	}
	return strings.NewReplacer(pairs...).Replace(template)
}

// readings reads the listed films and episodes as a person does, one line each
// and sorted, and counts the listed shows.
func readings(titles []titleRow) ([]string, int) {
	byID := map[string]titleRow{}
	for _, row := range titles {
		byID[row.ID] = row
	}
	var lines []string
	shows := 0
	for _, row := range listed(titles) {
		switch row.Kind {
		case "film":
			lines = append(lines, film(row.Name, row.Year, row.Label, row.TMDB, row.IMDb))
		case "episode":
			season := byID[row.Parent]
			show := byID[season.Parent]
			lines = append(lines, episode(show.Name, show.Year, season.Season, row.Episode, row.EpisodeLast, row.Label, row.Name))
		case "show":
			shows++
		}
	}
	slices.Sort(lines)
	return lines, shows
}

// film is a film as a person reads it: its name, its year (-1 for none), its
// label and its identifiers.
func film(name string, year int, label, tmdb, imdb string) string {
	return fmt.Sprintf("film|%s|%d|%s|%s|%s", name, year, label, tmdb, imdb)
}

// episode is an episode as a person reads it: its show and the show's year, its
// season, the first and last numbers it holds, its label and its title.
func episode(show string, showYear, season, first, last int, label, name string) string {
	return fmt.Sprintf("episode|%s|%d|%d|%d|%d|%s|%s", show, showYear, season, first, last, label, name)
}

// distinctShows counts the shows among expected episode lines.
func distinctShows(lines []string) int {
	shows := map[string]bool{}
	for _, line := range lines {
		if fields := strings.Split(line, "|"); fields[0] == "episode" {
			shows[fields[1]] = true
		}
	}
	return len(shows)
}

// expectRowState checks that a stored file row of the location at key is in state.
func expectRowState(name, key, state string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		for _, file := range scene.deploy.files() {
			if file.Location == name && file.Key == key && file.State == state {
				return
			}
		}
		scene.t.Errorf("no %s row for %s in %s; the rows: %v", state, key, name, scene.deploy.files())
	}
}

// removeCommittedAddition removes a file of films that a stopped scan added and
// whose row it committed. The rows are read, so the check never assumes which
// batch the scan reached.
func removeCommittedAddition(prefix string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		var committed []string
		for _, file := range scene.deploy.files() {
			if file.Location == "films" && file.State == "present" && strings.HasPrefix(file.Key, prefix) {
				committed = append(committed, file.Key)
			}
		}
		if len(committed) == 0 {
			scene.t.Fatal("the stopped scan committed no row for a file it added")
		}
		scene.deploy.remove("films", committed[len(committed)/2])
	}
}

// unreadableFolder makes a folder of a disk location refuse every read until the check ends.
func unreadableFolder(name, folder string) op {
	return func(scene *scenario) {
		path := filepath.Join(scene.deploy.places[name].folder, folder)
		if err := os.Chmod(path, 0); err != nil {
			scene.t.Fatal(err)
		}
		scene.t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
	}
}

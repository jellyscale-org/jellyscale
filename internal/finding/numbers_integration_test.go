//go:build integration

package finding_test

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// In name order a run of digits counts by its value wherever it is in a name,
// and the letter groups and jumps stay as they were.
func TestNumbersInANameSortByTheirValue(t *testing.T) {
	// Sixty numbers before the last one, which alone tells the two apart.
	manyNumbers := "Row " + strings.Repeat("1 ", 60)
	films := []group{
		// A comma ends a number: "1,000" reads as 1 then 000.
		{"#", []string{"◆✚◆", "1,000 Lamps", "2 Harbours", "007 Docks", "The 7 Wells", "7th Gate", "10 Lanterns", "10th Gate",
			"The 731", "1000 Lamps", "99999999999999999999 Stars", "100000000000000000000 Stars"}},
		// Roman numerals are letters.
		{"P", []string{"Part 2", "Part 2 End", "Part 10", "Part 100", "Part IX", "Part Two", "Part V", "Part2", "Part10"}},
		{"R", []string{"Reel 2 Take 9", "Reel 2 Take 10", "Reel 10 Take 1", manyNumbers + "2", manyNumbers + "10"}},
		{"S", []string{"Season 9 Story", "Season 11 Story"}},
		{"U", []string{"Unit4 Bay", "Unit12 Bay"}},
		// Another script's digit does not put a title under #.
		{"other", []string{"Квелта 2", "Квелта 10", "٣ Gate"}},
	}
	shows := []group{
		{"#", []string{"9 Rooms", "10 Rooms"}},
		{"S", []string{"Station 2", "Station 10"}},
	}
	deploy := started(t)
	count := 0
	for _, each := range films {
		for _, name := range each.titles {
			deploy.put(name + " (2001).mkv")
			count++
		}
	}
	for _, each := range shows {
		for _, name := range each.titles {
			deploy.put(episodeKey(name+" (2001)", name+" (2001)", 1))
		}
	}
	deploy.scan()
	if got := deploy.listedTitles("film"); got != count {
		t.Fatalf("the fixture made %d listed films, want %d", got, count)
	}

	checkLetters(t, deploy, "films", "asc", films)
	checkLetters(t, deploy, "films", "desc", descending(films))
	checkLetters(t, deploy, "shows", "asc", shows)
	checkLetters(t, deploy, "shows", "desc", descending(shows))
	// A page of one makes every title's position a cursor the server takes back.
	var want []string
	for _, each := range films {
		want = append(want, each.titles...)
	}
	if got := names(deploy.all("films", "name", "asc", 1)); !slices.Equal(got, want) {
		t.Errorf("films one a page:\n got %q\nwant %q", got, want)
	}
}

// Leading zeros don't count: names that differ only in them are ordered as equal
// names are, by year and then in one order that holds.
func TestNamesThatDifferOnlyInLeadingZerosKeepOneOrder(t *testing.T) {
	deploy := started(t)
	deploy.put("Lamp (2001).mkv",
		"Lamp 000 (1999).mkv", "Lamp 0 (2000).mkv",
		"Lamp 1 (2001).mkv",
		"Lamp 007 (1999).mkv", "Lamp 7 (2000).mkv", "Lamp 07 (2001).mkv",
		"Lamp 8 (2001).mkv",
		// What follows the number decides before the year does.
		"Lamp 09 Alpha (2003).mkv", "Lamp 9 Beta (2002).mkv", "Lamp 009 Gamma (2001).mkv",
		"Lamp 11 (2001).mkv", "Lamp 101 (2001).mkv",
		// Alike in everything but their zeros.
		"Dock 6 (2001).mkv", "Dock 7 (2001).mkv", "Dock 07 (2001).mkv", "Dock 007 (2001).mkv", "Dock 8 (2001).mkv")
	deploy.scan()

	lamps := []string{"Lamp", "Lamp 000", "Lamp 0", "Lamp 1", "Lamp 007", "Lamp 7", "Lamp 07", "Lamp 8",
		"Lamp 09 Alpha", "Lamp 9 Beta", "Lamp 009 Gamma", "Lamp 11", "Lamp 101"}
	first := names(deploy.all("films", "name", "asc", 200))
	if len(first) != 5+len(lamps) {
		t.Fatalf("films by name: %q, want %d titles", first, 5+len(lamps))
	}
	docks, rest := first[:5], first[5:]
	alike := slices.Sorted(slices.Values(docks[1:4]))
	if docks[0] != "Dock 6" || docks[4] != "Dock 8" || !slices.Equal(alike, []string{"Dock 007", "Dock 07", "Dock 7"}) {
		t.Errorf("names alike but for zeros: %q, want Dock 6, the three sevens, Dock 8", docks)
	}
	if !slices.Equal(rest, lamps) {
		t.Errorf("films by name:\n got %q\nwant %q", rest, lamps)
	}

	// The order holds from one page size to another, backwards and after a scan.
	deploy.put("Zulu (2001).mkv")
	deploy.scan()
	want := append(slices.Clone(first), "Zulu")
	for _, limit := range []int{1, 2, 200} {
		if got := names(deploy.all("films", "name", "asc", limit)); !slices.Equal(got, want) {
			t.Errorf("%d a page after a scan:\n got %q\nwant %q", limit, got, want)
		}
		backwards := names(deploy.all("films", "name", "desc", limit))
		slices.Reverse(backwards)
		if !slices.Equal(backwards, want) {
			t.Errorf("%d a page descending, reversed:\n got %q\nwant %q", limit, backwards, want)
		}
	}
}

// storedBefore is the database a server leaves that compared digits one by one:
// its titles hold that release's sort names.
func storedBefore(t *testing.T) *deployment {
	t.Helper()
	deploy := newDeployment(t)
	applyMigrationsBefore(t, deploy.db, "0012_")
	runSQL(deploy, `INSERT INTO items (id, kind, name, name_key, year, created, added_order, sort_name, sort_group) VALUES
		('20000000-0000-4000-8000-000000000001', 'film', 'Part 10', 'part 10', 2001, 1, 1, 'part 10', 'P'),
		('20000000-0000-4000-8000-000000000002', 'film', 'Part 2', 'part 2', 2001, 2, 2, 'part 2', 'P'),
		('20000000-0000-4000-8000-000000000003', 'film', 'Alder', 'alder', 2001, 3, 3, 'alder', 'A'),
		('20000000-0000-4000-8000-000000000004', 'film', '10 Lanterns', '10 lanterns', 2001, 4, 4, '10 lanterns', '#'),
		('20000000-0000-4000-8000-000000000005', 'film', '2 Harbours', '2 harbours', 2001, 5, 5, '2 harbours', '#'),
		('20000000-0000-4000-8000-000000000006', 'film', '007 Docks', '007 docks', 2001, 6, 6, '007 docks', '#'),
		('20000000-0000-4000-8000-000000000007', 'show', 'Station 10', 'station 10', 2001, 7, 0, 'station 10', 'S'),
		('20000000-0000-4000-8000-000000000008', 'show', 'Station 2', 'station 2', 2001, 8, 0, 'station 2', 'S')`)
	deploy.serve()
	deploy.signIn()
	return deploy
}

// Titles listed before the upgrade sort by the new rule from the first answer,
// and in one order with those listed after it.
func TestTitlesListedBeforeAndAfterTheUpgradeSortNumbersAlike(t *testing.T) {
	deploy := storedBefore(t)
	checkLetters(t, deploy, "films", "asc", []group{
		{"#", []string{"2 Harbours", "007 Docks", "10 Lanterns"}},
		{"A", []string{"Alder"}},
		{"P", []string{"Part 2", "Part 10"}},
	})
	checkLetters(t, deploy, "shows", "asc", []group{{"S", []string{"Station 2", "Station 10"}}})

	// The earlier titles have no files here, so a scan would hide them; hidden
	// already, it leaves their rows as the upgrade did.
	runSQL(deploy, "UPDATE items SET hidden_since = now() WHERE kind = 'film'")
	deploy.put("9 Wells (2001).mkv", "Part 3 (2001).mkv", "Part 11 (2001).mkv")
	deploy.scan()
	runSQL(deploy, "UPDATE items SET hidden_since = NULL WHERE kind = 'film'")

	checkLetters(t, deploy, "films", "asc", []group{
		{"#", []string{"2 Harbours", "007 Docks", "9 Wells", "10 Lanterns"}},
		{"A", []string{"Alder"}},
		{"P", []string{"Part 2", "Part 3", "Part 10", "Part 11"}},
	})
}

// A cursor given before the upgrade names a place in the old order, so it is
// refused and no page is answered from it. A year order holds names too.
func TestACursorByNameFromBeforeTheUpgradeIsRefused(t *testing.T) {
	deploy := storedBefore(t)
	// As that release wrote a cursor: base64url of its JSON.
	for label, old := range map[string]struct {
		sort, order, name string
		added, id         int
	}{
		"at a numbered name":           {"name", "asc", "part 10", 1, 1},
		"at a name with no number":     {"name", "asc", "alder", 3, 3},
		"at the start of a letter":     {"name", "asc", "10 lanterns", 4, 4},
		"descending":                   {"name", "desc", "part 2", 2, 2},
		"by year, which holds a name":  {"year", "asc", "part 10", 1, 1},
		"by year descending, likewise": {"year", "desc", "part 2", 2, 2},
	} {
		cursor := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil,
			`{"s":%q,"o":%q,"n":%q,"y":2001,"a":%d,"i":"20000000-0000-4000-8000-00000000000%d"}`,
			old.sort, old.order, old.name, old.added, old.id))
		query := url.Values{"sort": {old.sort}, "order": {old.order}, "from": {cursor}}
		wantInvalid(t, "a cursor from before the upgrade, "+label, deploy.get("/api/v1/films?"+query.Encode()))
	}
}

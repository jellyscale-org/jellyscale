//go:build integration

package finding_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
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

// storedBefore is the database a server leaves that compared digits one by one,
// after the upgrade: its titles held that release's sort names.
func storedBefore(t *testing.T) *deployment {
	t.Helper()
	deploy := newDeployment(t)
	applyMigrationsBefore(t, deploy.db, "0013_")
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
	// No older server starts against the upgraded database.
	if _, minimum := servertest.Mark(t, deploy.db.Name); minimum < 13 {
		t.Errorf("the upgraded database takes a server at revision %d, want 13 or later", minimum)
	}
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

// cursorOf writes a cursor as a client holds it: base64url of its JSON.
func cursorOf(content string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(content))
}

// oldID is the id of one of the titles storedBefore holds.
const oldID = "20000000-0000-4000-8000-00000000000%d"

// A name or year cursor made under another sort rule names a place in another
// order, so the app is told to read the list again and no page is answered.
func TestACursorMadeUnderAnotherSortRuleIsRefusedAsListChanged(t *testing.T) {
	deploy := storedBefore(t)
	// As the release before wrote them: no rule, and every value of the title.
	before := func(sort, order, name string, added, id int) string {
		return fmt.Sprintf(`{"s":%q,"o":%q,"n":%q,"y":2001,"a":%d,"i":"`+oldID+`"}`, sort, order, name, added, id)
	}
	ofRule := func(sort string, rule int) string {
		return fmt.Sprintf(`{"s":%q,"o":"asc","n":"alder","y":2001,"v":%d,"i":"`+oldID+`"}`, sort, rule, 3)
	}
	for label, stale := range map[string]struct{ kind, sort, order, cursor string }{
		"at a numbered name":       {"films", "name", "asc", before("name", "asc", "part 10", 1, 1)},
		"at a name with no number": {"films", "name", "asc", before("name", "asc", "alder", 3, 3)},
		"descending":               {"films", "name", "desc", before("name", "desc", "part 2", 2, 2)},
		"by year, which holds one": {"films", "year", "asc", before("year", "asc", "part 10", 1, 1)},
		"by year descending":       {"films", "year", "desc", before("year", "desc", "part 2", 2, 2)},
		"of shows":                 {"shows", "name", "asc", before("name", "asc", "station 10", 0, 7)},
		"naming an earlier rule":   {"films", "name", "asc", ofRule("name", 1)},
		"naming a later rule":      {"films", "name", "asc", ofRule("name", 3)},
		"by year, of a later rule": {"films", "year", "asc", ofRule("year", 3)},
	} {
		query := url.Values{"sort": {stale.sort}, "order": {stale.order}, "from": {cursorOf(stale.cursor)}}
		wantRefused(t, "a cursor "+label, deploy.get("/api/v1/"+stale.kind+"?"+query.Encode()), http.StatusBadRequest, "list-changed", "reload")
	}
	// Asked for another sort, it is a request no app should make.
	asked := url.Values{"sort": {"year"}, "from": {cursorOf(before("name", "asc", "alder", 3, 3))}}
	wantInvalid(t, "an old name cursor asked by year", deploy.get("/api/v1/films?"+asked.Encode()))
}

// A cursor of the added order holds no name, so one given before the upgrade
// still pages on from where it was.
func TestAnAddedOrderCursorFromBeforeTheUpgradeStillPages(t *testing.T) {
	deploy := storedBefore(t)
	for _, each := range []struct {
		order, name string
		added       int
		want        []string
	}{
		{"asc", "part 2", 2, []string{"Part 2", "Alder", "10 Lanterns", "2 Harbours", "007 Docks"}},
		{"desc", "2 harbours", 5, []string{"2 Harbours", "10 Lanterns", "Alder", "Part 2", "Part 10"}},
	} {
		old := fmt.Sprintf(`{"s":"added","o":%q,"n":%q,"y":2001,"a":%d,"i":"`+oldID+`"}`, each.order, each.name, each.added, each.added)
		query := url.Values{"sort": {"added"}, "order": {each.order}, "limit": {"2"}, "from": {cursorOf(old)}}
		var got []string
		for range each.want {
			found := deploy.page("films", query)
			got = append(got, names(found.entries)...)
			if found.next == "" {
				break
			}
			query.Set("from", found.next)
		}
		if !slices.Equal(got, each.want) {
			t.Errorf("added %s from an old cursor: %q, want %q", each.order, got, each.want)
		}
	}
}

// A cursor holds what its sort orders by and nothing else, so that a change of
// the name rules touches only the cursors that hold a name.
func TestACursorCarriesOnlyWhatItsSortOrdersBy(t *testing.T) {
	deploy := started(t)
	// A year and a label, so that every value there is could be carried.
	deploy.put("Gate (2001) {edition-Redux}.mkv", "Pier (2002) {edition-Redux}.mkv")
	deploy.scan()
	check := func(label, cursor string, want []string) {
		t.Helper()
		content, err := base64.RawURLEncoding.DecodeString(cursor)
		var held map[string]any
		if err != nil || json.Unmarshal(content, &held) != nil {
			t.Fatalf("%s: the cursor %q is not base64url of JSON: %v", label, cursor, err)
		}
		if got := slices.Sorted(maps.Keys(held)); !slices.Equal(got, want) {
			t.Errorf("%s: the cursor holds %v, want %v: %s", label, got, want, content)
			return
		}
		if rule, named := held["v"]; named && rule != float64(2) {
			t.Errorf("%s: the cursor names sort rule %v, want 2", label, rule)
		}
	}
	byName := []string{"i", "l", "n", "o", "s", "v", "y"}
	for sort, want := range map[string][]string{"name": byName, "year": byName, "added": {"a", "i", "o", "s"}} {
		for _, order := range []string{"asc", "desc"} {
			next := deploy.page("films", url.Values{"sort": {sort}, "order": {order}, "limit": {"1"}}).next
			check("by "+sort+" "+order, next, want)
		}
	}
	letters := deploy.letters("films", "asc")
	if len(letters) == 0 {
		t.Fatal("no letters")
	}
	check("a letter", letters[0].From, byName)
}

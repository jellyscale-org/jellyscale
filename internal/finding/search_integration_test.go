//go:build integration

package finding_test

// A search reads titles and the facts stored for them. These read rows made with
// SQL, so that each case is a few rows and no deployment.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/finding"
	"jellyscale/internal/testenv/servertest"
)

// searchRows are the rows of one database a test made.
type searchRows struct {
	t        *testing.T
	pool     *pgxpool.Pool
	database servertest.Database
	viewer   finding.Viewer
}

func openSearchRows(t *testing.T) searchRows {
	t.Helper()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var accountID, profileID string
	if err := pool.QueryRow(context.Background(), `INSERT INTO accounts (issuer, subject, name) VALUES ('https://id.example.test', 'search-test-sub', 'Viewer') RETURNING id::text`).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, 'Viewer', false) RETURNING id::text`, accountID).Scan(&profileID); err != nil {
		t.Fatal(err)
	}
	return searchRows{t: t, pool: pool, database: database, viewer: finding.Viewer{AccountID: accountID, ProfileID: profileID}}
}

// searchID is the id of the title the number names.
func searchID(number int) string { return fmt.Sprintf("30000000-0000-4000-8000-%012d", number) }

// add adds a listed film or show, as a scan names it: by the name a catalogue
// compares and, to sort by, the name in lower case. A year of 0 is none.
func (rows searchRows) add(number int, kind, name string, year int) string {
	rows.t.Helper()
	id := searchID(number)
	rows.exec(`INSERT INTO items (id, kind, name, year, name_key, sort_name) VALUES ($1, $2, $3, NULLIF($4, 0), $5, $6)`,
		id, kind, name, year, fmt.Sprintf("%s|%s|%d|", kind, collection.Fold(name), year), strings.ToLower(name))
	return id
}

func (rows searchRows) exec(statement string, args ...any) {
	rows.t.Helper()
	if _, err := rows.pool.Exec(context.Background(), statement, args...); err != nil {
		rows.t.Fatalf("%s: %v", statement, err)
	}
}

// enrich stores facts for a title as the provider's answer was stored, the
// facts given as JSON, or nil for an attempt that stored none.
func (rows searchRows) enrich(id string, facts any) {
	rows.t.Helper()
	rows.exec(`INSERT INTO title_enrichment (item_id, provider, facts) VALUES ($1, 'tmdb', $2::jsonb)`, id, facts)
}

// people is the facts the enricher stores of a title's people: the directors
// joined by commas, and the cast.
func people(t *testing.T, director string, cast ...string) string {
	t.Helper()
	facts := map[string]any{"cast": cast}
	if director != "" {
		facts["director"] = director
	}
	encoded, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// searched reads a search's pages to the end, each of the size given.
func (rows searchRows) searched(query string, limit int) []finding.Found {
	rows.t.Helper()
	var all []finding.Found
	from := ""
	for pages := 0; pages < 1000; pages++ {
		page, err := finding.Search(context.Background(), rows.pool, rows.viewer, query, from, limit)
		if err != nil {
			rows.t.Fatalf("search %q: %v", query, err)
		}
		if len(page.Entries) > limit {
			rows.t.Fatalf("search %q: a page of %d entries, want at most %d", query, len(page.Entries), limit)
		}
		all = append(all, page.Entries...)
		if page.Next == "" {
			return all
		}
		from = page.Next
	}
	rows.t.Fatalf("search %q never ended", query)
	return nil
}

// find is what a search finds, each as its kind and name.
func (rows searchRows) find(query string) []string {
	rows.t.Helper()
	return foundNames(rows.searched(query, finding.MaxLimit))
}

func foundNames(found []finding.Found) []string {
	out := []string{}
	for _, each := range found {
		out = append(out, string(each.Kind)+" "+each.Name)
	}
	return out
}

func wantFound(t *testing.T, rows searchRows, query string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := rows.find(query); !slices.Equal(got, want) {
		t.Errorf("search %q:\n got %q\nwant %q", query, got, want)
	}
}

// Titles are found by the name of the title, and by the names of the people
// their stored facts hold: a director and up to ten of the cast. A title with no
// facts is found by its name alone.
func TestSearchFindsATitleByItsNameItsDirectorAndItsCast(t *testing.T) {
	rows := openSearchRows(t)
	cast := []string{"Aldo Fennimore", "Beth Quillon", "Cato Marrowby", "Dena Yarrowby", "Eli Torvald-Pryce",
		"Fern Ostrander", "Gus Halloway", "Hana Brindle", "Ivo Lanternfield", "Jory Wexcombe"}
	rows.enrich(rows.add(1, "film", "Quiet Coast", 1961), people(t, "Mara Sundquist, Perrin Odell", cast...))
	rows.enrich(rows.add(2, "show", "Harbour", 2012), people(t, "", "Aldo Fennimore", "Kit Solberg"))
	rows.add(3, "film", "Bare Field", 2000)
	rows.enrich(rows.add(4, "film", "Failed Meadow", 2003), nil)

	wantFound(t, rows, "quiet coast", "film Quiet Coast")
	wantFound(t, rows, "QUIET", "film Quiet Coast")
	wantFound(t, rows, "coast", "film Quiet Coast")
	wantFound(t, rows, "bare field", "film Bare Field")
	wantFound(t, rows, "failed", "film Failed Meadow")

	// Every one of the ten cast, the last of them too; the first is shared, below.
	for _, name := range cast[1:] {
		wantFound(t, rows, name, "film Quiet Coast")
	}
	wantFound(t, rows, "wexc", "film Quiet Coast")
	wantFound(t, rows, "jory wex", "film Quiet Coast")
	wantFound(t, rows, "torvald pryce", "film Quiet Coast")
	// A name two titles share finds both, in the order of their names.
	wantFound(t, rows, "aldo fennimore", "show Harbour", "film Quiet Coast")
	wantFound(t, rows, "kit solberg", "show Harbour")

	// Both directors, a film's alone.
	wantFound(t, rows, "mara sundquist", "film Quiet Coast")
	wantFound(t, rows, "odell", "film Quiet Coast")
	wantFound(t, rows, "perrin odell", "film Quiet Coast")

	// What is stored for no title finds none, and nor does a part from inside a word.
	wantFound(t, rows, "nobody known")
	wantFound(t, rows, "oast")
	wantFound(t, rows, "ennimore")
}

// A person is found by a name as it is written, whatever its case, accents or
// punctuation, and in any script.
func TestSearchComparesNamesWithoutCaseAccentsOrPunctuation(t *testing.T) {
	rows := openSearchRows(t)
	rows.enrich(rows.add(1, "film", "Zoë’s Lantern", 2001), people(t, "Siobhán O’Quill", "Élan Brightwater-Hale", "ЖЕНЯ Светлова"))

	for _, query := range []string{"zoes lantern", "ZOË’S", "zoe's lant", "Zoes", "lantern"} {
		wantFound(t, rows, query, "film Zoë’s Lantern")
	}
	for _, query := range []string{"siobhan oquill", "SIOBHÁN O'QUILL", "o’quill", "oquill",
		"elan brightwater hale", "ÉLAN brightwater-hale", "hale", "женя светлова", "Женя", "ЖЕНЯ СВЕТ", "светлова"} {
		wantFound(t, rows, query, "film Zoë’s Lantern")
	}
}

// A person's name is found whole: no query reaches from one name into the next,
// and no title is found for a name that its facts merely run together.
func TestSearchFindsNoNameAcrossTwoOfThem(t *testing.T) {
	rows := openSearchRows(t)
	rows.enrich(rows.add(1, "film", "Lantern", 2001), people(t, "Pat Quill, Sam Reed", "Ann Smith", "Lee Cooper"))

	wantFound(t, rows, "ann smith", "film Lantern")
	wantFound(t, rows, "lee cooper", "film Lantern")
	wantFound(t, rows, "sam reed", "film Lantern")
	for _, across := range []string{"smith lee", "ann lee", "ann smith lee", "quill sam", "pat quill sam reed", "reed ann", "reed ann smith"} {
		wantFound(t, rows, across)
	}
}

// Results come by how well the query names the title: its name, the start of its
// name, the start of a later word of it, then a person; and by name within them.
// A title found twice is listed once, at the best.
func TestSearchListsTheBestMatchesFirst(t *testing.T) {
	rows := openSearchRows(t)
	// The words of two names come before the name of the best match, so that only
	// the tier, and not the alphabet, puts a title first.
	rows.add(1, "film", "Aged Lantern", 1999)
	rows.enrich(rows.add(2, "film", "Abel Harbour", 1961), people(t, "", "Lantern Smith"))
	rows.add(3, "show", "Lantern Row", 2012)
	rows.enrich(rows.add(4, "film", "Zed", 1970), people(t, "Lanterna Vox"))
	rows.enrich(rows.add(5, "film", "Lantern Hill", 1980), people(t, "", "Lantern Smith"))
	rows.add(6, "film", "Lantern", 2001)
	rows.add(7, "film", "Moonlit Harbour", 2003)

	want := []string{"film Lantern", "film Lantern Hill", "show Lantern Row", "film Aged Lantern", "film Abel Harbour", "film Zed"}
	wantFound(t, rows, "lantern", want...)
	// Capitals and spaces do not move a title between them.
	wantFound(t, rows, "  LANTERN  ", want...)
}

// A page is as long as asked and the next starts where it ended, whatever the
// size: every title once, in one order, with ties on name and year kept apart.
func TestSearchPagesWithoutRepeatsOrGaps(t *testing.T) {
	rows := openSearchRows(t)
	rows.add(1, "film", "Lantern", 2001)
	rows.add(2, "film", "Lantern Twin", 2001)
	rows.add(3, "film", "Lantern Twin", 2001)
	rows.add(4, "show", "Lantern Twin", 2001)
	rows.add(5, "film", "Lantern Twin", 0)
	rows.add(6, "film", "Aged Lantern", 1999)
	rows.enrich(rows.add(7, "film", "Abel Quiet", 1961), people(t, "", "Lantern Smith"))
	rows.enrich(rows.add(8, "film", "Lantern Hill", 1980), people(t, "", "Lantern Smith"))
	rows.add(9, "film", "Moonlit Harbour", 2003)

	// By tier, then name, then year (none last), then id.
	whole := rows.searched("lantern", finding.MaxLimit)
	wantOrder := []string{"film Lantern", "film Lantern Hill", "film Lantern Twin", "film Lantern Twin", "show Lantern Twin",
		"film Lantern Twin", "film Aged Lantern", "film Abel Quiet"}
	if got := foundNames(whole); !slices.Equal(got, wantOrder) {
		t.Fatalf("a search for lantern:\n got %q\nwant %q", got, wantOrder)
	}
	for _, size := range []int{1, 2, 3, 4, 7, 8, 9} {
		got := rows.searched("lantern", size)
		if !slices.EqualFunc(got, whole, func(a, b finding.Found) bool { return a.ID == b.ID }) {
			t.Errorf("pages of %d:\n got %q\nwant %q", size, foundNames(got), foundNames(whole))
		}
	}
	// The last page says it is: there is no next after it.
	page, err := finding.Search(context.Background(), rows.pool, rows.viewer, "lantern", "", 8)
	if err != nil || len(page.Entries) != 8 || page.Next != "" {
		t.Errorf("a page of all 8 = %d entries, next %q, %v; want no next", len(page.Entries), page.Next, err)
	}
	if page, err = finding.Search(context.Background(), rows.pool, rows.viewer, "lantern", "", 7); err != nil || len(page.Entries) != 7 || page.Next == "" {
		t.Errorf("a page of 7 of 8 = %d entries, next %q, %v; want a next", len(page.Entries), page.Next, err)
	}
}

// What is typed is read as text. No character of it is a pattern, and a query
// with nothing to find in it finds nothing, as an answer.
func TestSearchTakesTheQueryAsTextAndNeverAsAPattern(t *testing.T) {
	rows := openSearchRows(t)
	rows.enrich(rows.add(1, "film", "100% Lantern", 2001), people(t, "", "Ann_Smith", `Back\Slash`))
	rows.add(2, "film", "Quiet Coast", 1961)

	for _, query := range []string{"%", "_", `\`, "%%", "%_", "-", "'", `"`, "...", "—", "\u0301"} {
		wantFound(t, rows, query)
	}
	// A pattern's marks are the separators other punctuation is.
	wantFound(t, rows, "100%", "film 100% Lantern")
	wantFound(t, rows, "a%", "film 100% Lantern")
	wantFound(t, rows, "ann_smith", "film 100% Lantern")
	wantFound(t, rows, `back\slash`, "film 100% Lantern")
	wantFound(t, rows, "'; DROP TABLE items; --")
	wantFound(t, rows, "quiet coast", "film Quiet Coast")
}

// Only the films and shows a viewer is listed are found: not a hidden or merged
// title, and not a season or an episode, whatever its facts say.
func TestSearchFindsOnlyListedFilmsAndShows(t *testing.T) {
	rows := openSearchRows(t)
	kept := rows.add(1, "film", "Lantern Kept", 2001)
	hidden := rows.add(2, "film", "Lantern Hidden", 2001)
	merged := rows.add(3, "film", "Lantern Merged", 2001)
	show := rows.add(4, "show", "Harbour", 2012)
	season := rows.add(5, "season", "Lantern Season", 0)
	episode := rows.add(6, "episode", "Lantern Pilot", 0)
	rows.exec("UPDATE items SET hidden_since = now() WHERE id = $1", hidden)
	rows.exec("UPDATE items SET merged_into = $2 WHERE id = $1", merged, kept)
	for _, id := range []string{kept, hidden, merged, show, season, episode} {
		rows.enrich(id, people(t, "Lantern Vox", "Lantern Smith"))
	}

	wantFound(t, rows, "lantern", "film Lantern Kept", "show Harbour")
	wantFound(t, rows, "vox", "show Harbour", "film Lantern Kept")
}

// Facts of a shape the enricher does not store hold fewer names and never fail a
// search: a name is a text of the facts and what is not one, a number, a
// null or the key of an object, is no name. A name with quotes or a backslash in
// it is found as it reads.
func TestSearchIsNotBrokenByFactsOfAnotherShape(t *testing.T) {
	rows := openSearchRows(t)
	for number, odd := range []struct{ name, facts string }{
		{"Empty Facts", `{}`},
		{"Cast Text", `{"cast": "Solo Player"}`},
		{"Cast Object", `{"cast": {"a": 1}}`},
		{"Cast Nothing", `{"cast": null, "director": null}`},
		{"Numbers", `{"director": 5, "cast": 7}`},
		{"Mixed Cast", `{"cast": [1, null, true, "Mixed Player"]}`},
		{"Empty Cast", `{"cast": []}`},
		{"Empty Director", `{"director": ""}`},
		{"Escaped Names", `{"cast": ["Quote \"Marks\" Person", "Back\\slash Person"]}`},
	} {
		rows.enrich(rows.add(number+1, "film", odd.name, 2001), odd.facts)
	}

	for _, query := range []string{"solo", "5", "7", "1", "null", "true", "a"} {
		wantFound(t, rows, query)
	}
	wantFound(t, rows, "player", "film Mixed Cast")
	wantFound(t, rows, "mixed player", "film Mixed Cast")
	wantFound(t, rows, "quote marks person", "film Escaped Names")
	wantFound(t, rows, "marks", "film Escaped Names")
	wantFound(t, rows, "back slash person", "film Escaped Names")
	wantFound(t, rows, "slash", "film Escaped Names")
	wantFound(t, rows, "empty", "film Empty Cast", "film Empty Director", "film Empty Facts")
}

// A name is found as it reads, and no letter of how JSON writes a control
// character is a letter of it: a tab or a newline in a name is a space, as any
// mark is, and no name runs into the next.
func TestSearchReadsANameAsItReadsAndNotAsItIsEscaped(t *testing.T) {
	rows := openSearchRows(t)
	rows.enrich(rows.add(1, "film", "Lantern", 2001), people(t, "Dee\x01Poe, Eve\tRay", "Ann\tSmith", "Bob\nJones", "Cy\u0001Dunn"))

	for _, query := range []string{"ann smith", "bob jones", "cy dunn", "dee poe", "eve ray"} {
		wantFound(t, rows, query, "film Lantern")
	}
	for _, query := range []string{"tsmith", "njones", "u0001dunn", "smith bob", "poe eve", "ray ann"} {
		wantFound(t, rows, query)
	}
}

// A Greek name is found by the capitals typed of it too: its sigma is one letter,
// whether it ends a word or not, as it is typed or as it is written.
func TestSearchFindsAGreekNameByAnySigmaTyped(t *testing.T) {
	rows := openSearchRows(t)
	rows.enrich(rows.add(1, "film", "Lantern", 2001), people(t, "", "ΛΥΣΣΙΟΣ ΜΑΡΟΣ"))

	for _, query := range []string{"ΛΥΣ", "ΛΥΣΣΙΟΣ", "λυσσιος", "λυσσιοσ", "ΜΑΡΟΣ", "μαροσ"} {
		wantFound(t, rows, query, "film Lantern")
	}
}

// The sharp s is a letter of its own, as the catalogue folds it: a name with
// one is found by it, and not by the two s that some write in its place.
func TestSearchKeepsTheSharpSApartFromTwoS(t *testing.T) {
	rows := openSearchRows(t)
	rows.enrich(rows.add(1, "film", "Lantern", 2001), people(t, "", "Hana Strauß"))

	wantFound(t, rows, "strauß", "film Lantern")
	wantFound(t, rows, "STRAUSS")
}

// Typing a title's name, a letter at a time, finds the title at each step: a
// number, an article or an apostrophe does not lose it on the way.
func TestSearchFindsATitleAtEachStartOfItsName(t *testing.T) {
	rows := openSearchRows(t)
	names := []string{"The Quiet Coast", "2049 Harbour", "A Lantern at Dusk", "Zoë’s Lantern", "Spider-Weave 2: Reprise",
		"Éclair of Dawn", "Ocean's Reach", "Mr. & Mrs. Lamp"}
	for number, name := range names {
		rows.add(number+1, "film", name, 2001)
	}

	for _, name := range names {
		typed := []rune(name)
		for end := 1; end <= len(typed); end++ {
			start := string(typed[:end])
			if strings.TrimSpace(start) == "" || !strings.ContainsFunc(start, func(r rune) bool {
				return r >= '0' && r <= '9' || strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZéÉëË", r)
			}) {
				continue // Nothing to find yet.
			}
			if got := rows.find(start); !slices.Contains(got, "film "+name) {
				t.Errorf("typing %q of %q found %q", start, name, got)
			}
		}
	}
}

// A search is refused as a list is: a page of a size no list has, and a cursor
// that is not one of this search.
func TestSearchRefusesWhatListsRefuse(t *testing.T) {
	rows := openSearchRows(t)
	rows.add(1, "film", "Lantern", 2001)
	rows.add(2, "film", "Lantern Hill", 2001)
	rows.add(3, "film", "Lantern Row", 2001)
	ask := func(query, from string, limit int) error {
		_, err := finding.Search(context.Background(), rows.pool, rows.viewer, query, from, limit)
		return err
	}
	first, err := finding.Search(context.Background(), rows.pool, rows.viewer, "lantern", "", 1)
	if err != nil || first.Next == "" {
		t.Fatalf("a first page of 1: next %q, %v", first.Next, err)
	}
	listed, err := finding.List(context.Background(), rows.pool, rows.viewer, finding.Films,
		finding.Query{Sort: "name", Order: "asc", Limit: 1})
	if err != nil || listed.Next == "" {
		t.Fatalf("a first page of the list: next %q, %v", listed.Next, err)
	}
	cursor := func(change func(map[string]any)) string {
		raw, err := base64.RawURLEncoding.DecodeString(first.Next)
		if err != nil {
			t.Fatal(err)
		}
		var content map[string]any
		if err := json.Unmarshal(raw, &content); err != nil {
			t.Fatal(err)
		}
		change(content)
		changed, err := json.Marshal(content)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(changed)
	}

	for label, got := range map[string]error{
		"no letter":                ask("", "", 10),
		"a limit of none":          ask("lantern", "", 0),
		"a limit above the lists'": ask("lantern", "", finding.MaxLimit+1),
		"a cursor that is not one": ask("lantern", "not-a-cursor", 10),
		"a list's cursor":          ask("lantern", listed.Next, 10),
		"another query's cursor":   ask("lantern hill", first.Next, 10),
		"a cursor of a tier none":  ask("lantern", cursor(func(content map[string]any) { content["t"] = 9 }), 10),
		"a cursor of no query":     ask("%", first.Next, 10),
	} {
		if !errors.Is(got, finding.ErrInvalid) {
			t.Errorf("%s: %v, want it invalid", label, got)
		}
	}
	// A cursor of another sort rule is a list that changed, as in a list.
	stale := cursor(func(content map[string]any) { content["v"] = 1 })
	if got := ask("lantern", stale, 10); !errors.Is(got, finding.ErrListChanged) {
		t.Errorf("a cursor of an earlier sort rule: %v, want the list changed", got)
	}
	if got := ask("lantern", first.Next, 10); got != nil {
		t.Errorf("the search's own cursor: %v, want it taken", got)
	}
}

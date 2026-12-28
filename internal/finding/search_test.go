package finding

import (
	"context"
	"errors"
	"strings"
	"testing"

	"jellyscale/internal/collection"
)

// What a viewer types is compared as the catalogue compares names, so that each
// start of a title's name, as it is typed, finds the title.
func TestSearchTermIsTheTextAsTitlesAreCompared(t *testing.T) {
	for query, want := range map[string]string{
		"The Quiet Coast":  "the quiet coast",
		"  quiet   COAST ": "quiet coast",
		"Crème Brûlée":     "creme brulee",
		"Ocean’s":          "oceans",
		"Spider-Weave":     "spider weave",
		"2049":             "2049",
		"%a":               "a",
	} {
		got, err := searchTerm(query)
		if err != nil || got != want {
			t.Errorf("searchTerm(%q) = %q, %v; want %q", query, got, err, want)
		}
	}
}

// Text with no letter or digit has nothing to find: it is an empty answer, and
// no pattern of any kind.
func TestSearchTermOfNoLetterOrDigitIsNone(t *testing.T) {
	for _, query := range []string{"%", "_", `\`, "—", "...", "́", "'’"} {
		if got, err := searchTerm(query); err != nil || got != "" {
			t.Errorf("searchTerm(%q) = %q, %v; want none", query, got, err)
		}
	}
}

func TestSearchRefusesWhatIsNotPlainText(t *testing.T) {
	for label, query := range map[string]string{
		"nothing":                  "",
		"only spaces":              "   ",
		"a NUL":                    "a\x00b",
		"a control character":      "a\x01",
		"a tab":                    "a\tb",
		"a newline":                "a\nb",
		"a delete":                 "\x7f",
		"bytes that are not UTF-8": "ab\xff\xfe",
		"one character too many":   strings.Repeat("a", MaxQueryRunes+1),
	} {
		if _, err := searchTerm(query); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want it refused", label, err)
		}
	}
	// The bound counts characters, not bytes.
	if _, err := searchTerm(strings.Repeat("𝒶", MaxQueryRunes)); err != nil {
		t.Errorf("a query of %d characters: %v, want it taken", MaxQueryRunes, err)
	}
}

// Search is refused before it reads anything where a list would be.
func TestSearchRefusesAPageThatIsNotOne(t *testing.T) {
	for _, limit := range []int{-1, 0, MaxLimit + 1} {
		if _, err := Search(context.Background(), nil, Viewer{}, "quiet", "", limit); !errors.Is(err, ErrInvalid) {
			t.Errorf("limit %d: %v, want it refused", limit, err)
		}
	}
}

// A query of no letter or digit finds nothing, so that no page of it has a
// cursor: any given is not one the server gave.
func TestSearchOfNothingToFindTakesNoCursor(t *testing.T) {
	found := row{entry: Entry{ID: "5eb97db7-0e14-4f7e-a883-38f7173f875f"}}
	cursor, err := found.cursor(searchSort, searchOrder(""), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Search(context.Background(), nil, Viewer{}, "%", cursor, 10); !errors.Is(err, ErrInvalid) {
		t.Errorf("a cursor of a query of nothing to find: %v, want it invalid", err)
	}
	if page, err := Search(context.Background(), nil, Viewer{}, "%", "", 10); err != nil || len(page.Entries) != 0 || page.Next != "" {
		t.Errorf("a query of nothing to find: %+v, %v; want an empty page", page, err)
	}
}

// Each start of a name, as it is typed, is a start of the name as it is stored:
// a number, an article or an apostrophe never stops a title from being found
// while it is typed.
func TestEveryTypedStartOfATitleIsAStartOfItsStoredName(t *testing.T) {
	for _, name := range []string{
		"The Quiet Coast", "A Lantern at Dusk", "An Evening Tide", "2049 Harbour", "Brightwater 1917",
		"Zoë’s Lantern", "Ocean's Reach", "Spider-Weave 2: Reprise", "Éclair of Dawn", "Mr. & Mrs. Lamp",
	} {
		stored, typed := collection.Fold(name), []rune(name)
		for end := 1; end <= len(typed); end++ {
			start := string(typed[:end])
			term, err := searchTerm(start)
			if err != nil || !strings.HasPrefix(stored, term) {
				t.Errorf("typing %q of %q reads %q, %v; want a start of %q", start, name, term, err, stored)
			}
		}
	}
}

// A cursor is one query's: another query's, or a list's, is invalid.
func TestASearchCursorIsTheQuerys(t *testing.T) {
	found := row{entry: Entry{ID: "5eb97db7-0e14-4f7e-a883-38f7173f875f"}, at: position{Name: "quiet coast", Tier: 2}}
	cursor, err := found.cursor(searchSort, searchOrder("quiet"), "")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decode(cursor, searchSort, searchOrder("quiet"), ""); err != nil || got.Tier != 2 || got.Name != "quiet coast" {
		t.Errorf("the query's own cursor reads %+v, %v; want tier 2 at quiet coast", got, err)
	}
	if _, err := decode(cursor, searchSort, searchOrder("harbour"), ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("another query's cursor: %v, want it invalid", err)
	}
	if _, err := decode(cursor, "name", "asc", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("a search cursor in a list: %v, want it invalid", err)
	}
	listCursor, err := found.cursor("name", "asc", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decode(listCursor, searchSort, searchOrder("quiet"), ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("a list cursor in a search: %v, want it invalid", err)
	}
	// Only a search says how well it found a title.
	if _, err := decode(listCursor, "name", "asc", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("a list cursor with a tier: %v, want it invalid", err)
	}
}

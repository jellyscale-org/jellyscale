package finding

import (
	"math"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection"
)

// The longest cursor the server can give in each sort, and in a search, is one
// it takes back, whatever a title is called: a label of 40 characters JSON
// writes in 6 bytes each, the longest sort name and the largest numbers.
func TestNoCursorGivenIsLongerThanTheOneTaken(t *testing.T) {
	year := math.MinInt32
	longest := row{
		entry: Entry{ID: "5eb97db7-0e14-4f7e-a883-38f7173f875f", Year: &year},
		at:    position{Name: strings.Repeat("n", collection.SortNameBytes), Label: strings.Repeat("\x01", labelRunes), Added: math.MinInt64},
	}
	want := longest.at
	want.ID, want.Year = longest.entry.ID, math.MinInt32
	for _, sort := range append(slices.Clone(sorts), searchSort) {
		order, tier := "desc", 0
		if sort == searchSort {
			order, tier = searchOrder(strings.Repeat("n", MaxQueryRunes)), lastTier // No other cursor has a tier.
		}
		longest.at.Tier, want.Tier = tier, tier
		filter := ""
		if sort != searchSort {
			filter = "0123456789abcdef"
		}
		cursor, err := longest.cursor(sort, order, filter)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decode(cursor, sort, order, filter)
		if err != nil || !slices.Equal(got.keys(sort, directions["desc"]), want.keys(sort, directions["desc"])) {
			t.Errorf("by %s, a cursor of %d characters is not taken back: %v", sort, len(cursor), err)
		}
	}
}

// A cursor from a client that Postgres would not take is refused as invalid.
func TestACursorThatCannotReachTheDatabaseIsRefused(t *testing.T) {
	good := position{Sort: "name", Order: "asc", ID: "5eb97db7-0e14-4f7e-a883-38f7173f875f"}
	for label, spoil := range map[string]func(*position){
		"an id that is none": func(at *position) { at.ID = "urn:nothing" },
		"a NUL in the name":  func(at *position) { at.Name = "a\x00" },
		"a NUL in the label": func(at *position) { at.Label = "\x00" },
	} {
		bad := good
		spoil(&bad)
		cursor, err := bad.encode()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decode(cursor, "name", "asc", ""); err != ErrInvalid {
			t.Errorf("%s: %v, want it refused", label, err)
		}
	}
}

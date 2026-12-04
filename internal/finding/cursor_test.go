package finding

import (
	"math"
	"strings"
	"testing"

	"jellyscale/internal/collection"
)

// The longest cursor the server can give is one it takes back, whatever a title
// is called: a label of 40 characters JSON writes in 6 bytes each, the longest
// sort name and the largest numbers.
func TestNoCursorGivenIsLongerThanTheOneTaken(t *testing.T) {
	longest := position{
		Sort: "added", Order: "desc", Name: strings.Repeat("n", collection.SortNameBytes),
		Year: math.MinInt32, Label: strings.Repeat("\x01", labelRunes), Added: math.MinInt64,
		ID: "5eb97db7-0e14-4f7e-a883-38f7173f875f",
	}
	cursor, err := longest.encode()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decode(cursor, "added", "desc"); err != nil || got != longest {
		t.Errorf("a cursor of %d characters is not taken back: %v", len(cursor), err)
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
		if _, err := decode(cursor, "name", "asc"); err != ErrInvalid {
			t.Errorf("%s: %v, want it refused", label, err)
		}
	}
}

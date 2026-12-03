package collection

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// A sort name is bounded, so that an index takes it and a cursor holding it is
// short, and is never cut in the middle of a letter.
func TestALongNameHasABoundedSortName(t *testing.T) {
	sortName, group := sortFacts(strings.Repeat("я", SortNameBytes))
	if len(sortName) > SortNameBytes || len(sortName) < SortNameBytes-utf8.UTFMax || !utf8.ValidString(sortName) {
		t.Errorf("a sort name of %d bytes, valid %v, want a valid one of at most %d", len(sortName), utf8.ValidString(sortName), SortNameBytes)
	}
	if group != "other" {
		t.Errorf("group %q, want other", group)
	}
}

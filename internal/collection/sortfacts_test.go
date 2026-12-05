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

// Writing numbers by their value lengthens a sort name, which stays bounded.
func TestANameOfManyNumbersHasABoundedSortName(t *testing.T) {
	// 80 halves read as 160 numbers: within the bound only as they are first read.
	if sortName, _ := sortFacts(strings.Repeat("½ ", 80)); len(sortName) > SortNameBytes {
		t.Errorf("a sort name of %d bytes, want at most %d", len(sortName), SortNameBytes)
	}
}

//go:build integration

package finding_test

import (
	"slices"
	"strings"
	"testing"
)

// A fraction or a raised digit after a number is not read as more digits of it,
// while a full-width digit is a digit like any other.
func TestAFractionStaysApartFromTheNumberBeforeIt(t *testing.T) {
	want := []string{
		"8½ Gates", "9 Gates", "50 Gates",
		"Gate 33", "Gate 33⅓", "Gate 34",
		"Lamp 2", "Lamp 2½", "Lamp 3", "Lamp 10",
		// A soft hyphen is not seen, so it keeps nothing apart.
		"Mill 8", "Mill 8\u00ad½", "Mill 9",
		"Pier 9", "Pier １０", "Pier 11",
		"Reel 4", "Reel 4²", "Reel 5",
	}
	deploy := started(t)
	for _, name := range want {
		// Matching names a film without its fraction, so these have a year of their
		// own to stay apart from the plain one.
		year := " (2001)"
		if strings.ContainsAny(name, "½⅓²") {
			year = " (2000)"
		}
		deploy.put(name + year + ".mkv")
	}
	deploy.scan()

	if got := names(deploy.all("films", "name", "asc", 1)); !slices.Equal(got, want) {
		t.Errorf("films by name:\n got %q\nwant %q", got, want)
	}
}

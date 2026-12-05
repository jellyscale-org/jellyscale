//go:build integration

package finding_test

import (
	"slices"
	"testing"
)

// Within a year, numbered names are in the order of their numbers' values.
func TestNumberedNamesOfOneYearSortByValue(t *testing.T) {
	deploy := started(t)
	deploy.put("Reel 12 (2000).mkv", "Reel 3 (2000).mkv",
		"Part 100 (2001).mkv", "Part 10 (2001).mkv", "Part 2 (2001).mkv",
		"Part 1 (2002).mkv")
	deploy.scan()

	want := []string{"Reel 3", "Reel 12", "Part 2", "Part 10", "Part 100", "Part 1"}
	if got := names(deploy.all("films", "year", "asc", 1)); !slices.Equal(got, want) {
		t.Errorf("films by year:\n got %q\nwant %q", got, want)
	}
	slices.Reverse(want)
	if got := names(deploy.all("films", "year", "desc", 1)); !slices.Equal(got, want) {
		t.Errorf("films by year descending:\n got %q\nwant %q", got, want)
	}
}

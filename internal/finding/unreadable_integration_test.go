//go:build integration

package finding_test

import (
	"slices"
	"testing"
)

// Titles whose files can't be read, can't be read yet, are being checked, or
// whose stored facts don't decode stay listed, and no list or letters request
// fails for them.
func TestATitleThatCannotBeReadNeverTurnsAListIntoAnError(t *testing.T) {
	deploy := started(t)
	deploy.put(
		"Bad Facts (2001).mkv",
		"Being Checked (2001).mkv",
		"Disc Image (2001).iso",
		"Not A Video (2001).mkv",
		"Still Waiting (2001).mkv",
		episodeKey("Broken Show (2001)", "Broken Show (2001)", 1),
	)
	deploy.scan()
	deploy.awaitReading()
	// No worker runs from here, so what is set below stays as set.
	deploy.worker.Kill()
	readingOf := func(key string) string {
		return "id = (SELECT reading_id FROM media_sources WHERE store_key = '" + key + "')"
	}
	// Stored facts of a shape nothing can decode.
	runSQL(deploy, `UPDATE readings SET state = 'read', tracks = '"x"', chapters = '{}' WHERE `+readingOf("Bad Facts (2001).mkv"))
	runSQL(deploy, `UPDATE readings SET state = 'waiting' WHERE `+readingOf("Still Waiting (2001).mkv"))
	runSQL(deploy, `UPDATE media_sources SET checked_token = NULL WHERE store_key = 'Being Checked (2001).mkv'`)
	if got := deploy.count(`SELECT count(*) FROM readings WHERE chapters = '{}'`); got != 1 {
		t.Fatalf("%d readings hold the broken facts, want 1: the fixture's films were given no readings", got)
	}

	films := []string{"Bad Facts", "Being Checked", "Disc Image", "Not A Video", "Still Waiting"}
	for _, sort := range []string{"name", "year", "added"} {
		got := names(deploy.all("films", sort, "asc", 0))
		slices.Sort(got)
		if !slices.Equal(got, films) {
			t.Errorf("films by %s: %q, want every one of %q", sort, got, films)
		}
		if got := names(deploy.all("shows", sort, "asc", 0)); !slices.Equal(got, []string{"Broken Show"}) {
			t.Errorf("shows by %s: %q", sort, got)
		}
	}
	for _, kind := range []string{"films", "shows"} {
		if got := deploy.letters(kind, "asc"); len(got) == 0 {
			t.Errorf("%s letters are empty", kind)
		}
	}
}

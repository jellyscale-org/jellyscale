//go:build integration

package finding_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func episodeKey(folder, show string, number int) string {
	return fmt.Sprintf("%s/Season 01/%s - S01E%02d - Part.mkv", folder, show, number)
}

// reversed is the descending order of a list: both parts reversed, with the
// undated titles still last.
func reversed(dated, undated []string) []string {
	first, second := slices.Clone(dated), slices.Clone(undated)
	slices.Reverse(first)
	slices.Reverse(second)
	return append(first, second...)
}

// A signed-in device reads every listed film and show once, in each sort and
// order, whether in one page or one title at a time. A show sorts by its newest
// listed episode, and neither a rename nor another version moves a film in the
// order it was added.
func TestFilmsAndShowsListEveryListedTitleInEachOrder(t *testing.T) {
	deploy := started(t)
	// Each step is a scan of its own, so the order titles are added in is fixed.
	deploy.put("Cedar (2005)/Cedar (2005).mkv")
	deploy.scan()
	deploy.put("alder (1999).mkv", episodeKey("Orchard (2010)", "Orchard (2010)", 1))
	deploy.scan()
	deploy.put("Birch (2005).mkv", "Birch (2005).jpg", episodeKey("meadow (2008)", "meadow (2008)", 1))
	deploy.scan()
	deploy.put("Dogwood.mkv", episodeKey("Brook", "Brook", 1))
	deploy.scan()
	deploy.put("The Elm (1987).mkv", episodeKey("The Valley (2012)", "The Valley (2012)", 1))
	deploy.scan()
	deploy.put("Fir.mkv", "Gone (2001).mkv", episodeKey("Quarry (2001)", "Quarry (2001)", 1))
	deploy.scan()
	deploy.put("Harbour Song (1999).mkv")
	deploy.scan()
	deploy.put("Harbour Song (1999) {edition-Director's Cut}.mkv")
	deploy.scan()
	deploy.put("Harbour Song.mkv")
	deploy.scan()
	deploy.put("Join Film (2001) {tmdb-55}.mkv")
	deploy.scan()
	deploy.put("Join.Film.2001.mkv")
	deploy.scan()
	deploy.rename("Join.Film.2001.mkv", "Join.Film.2001 {tmdb-55}.mkv")
	for number := 2; number <= 6; number++ {
		deploy.put(episodeKey("meadow (2008)", "meadow (2008)", number))
	}
	deploy.scan()
	deploy.put(episodeKey("Brook", "Brook", 2))
	deploy.scan()
	if got := names(deploy.all("shows", "added", "desc", 0)); !slices.Equal(got, []string{"Brook", "meadow", "Quarry", "The Valley", "Orchard"}) {
		t.Errorf("shows newest first, after Brook got an episode: %v", got)
	}
	// Brook's newest episode, one film and every episode of Quarry go; one film is renamed; one gets a second version.
	deploy.remove(episodeKey("Brook", "Brook", 2))
	deploy.remove("Gone (2001).mkv")
	deploy.remove(episodeKey("Quarry (2001)", "Quarry (2001)", 1))
	deploy.rename("alder (1999).mkv", "Yew (1999).mkv")
	deploy.put("Cedar (2005)/Cedar (2005) - 1080p.mkv")
	deploy.scan()
	if films, shows := deploy.listedTitles("film"), deploy.listedTitles("show"); films != 10 || shows != 4 {
		t.Fatalf("the fixture made %d listed films and %d shows, want 10 and 4", films, shows)
	}

	const (
		birch   = "Birch|-|2005"
		cedar   = "Cedar|-|2005"
		dogwood = "Dogwood|-|-"
		elm     = "The Elm|-|1987"
		fir     = "Fir|-|-"
		song    = "Harbour Song|-|1999"
		songCut = "Harbour Song|Director's Cut|1999"
		songOld = "Harbour Song|-|-"
		join    = "Join Film|-|2001"
		yew     = "Yew|-|1999"
	)
	byName := []string{birch, cedar, dogwood, elm, fir, song, songCut, songOld, join, yew}
	byAdded := []string{cedar, yew, birch, dogwood, elm, fir, song, songCut, songOld, join}
	showsByName := []string{"Brook|-|-", "meadow|-|2008", "Orchard|-|2010", "The Valley|-|2012"}
	showsByAdded := []string{"Orchard|-|2010", "Brook|-|-", "The Valley|-|2012", "meadow|-|2008"}

	for _, want := range []struct {
		kind, sort, order string
		list              []string
	}{
		{"films", "name", "asc", byName},
		// Only titles of one sort name are split by year: the undated one stays after the dated.
		{"films", "name", "desc", []string{yew, join, songCut, song, songOld, fir, elm, dogwood, cedar, birch}},
		{"films", "year", "asc", []string{elm, song, songCut, yew, join, birch, cedar, dogwood, fir, songOld}},
		{"films", "year", "desc", reversed([]string{elm, song, songCut, yew, join, birch, cedar}, []string{dogwood, fir, songOld})},
		{"films", "added", "asc", byAdded},
		{"films", "added", "desc", reversed(byAdded, nil)},
		{"shows", "name", "asc", showsByName},
		{"shows", "name", "desc", reversed(showsByName, nil)},
		{"shows", "year", "asc", []string{"meadow|-|2008", "Orchard|-|2010", "The Valley|-|2012", "Brook|-|-"}},
		{"shows", "year", "desc", []string{"The Valley|-|2012", "Orchard|-|2010", "meadow|-|2008", "Brook|-|-"}},
		{"shows", "added", "asc", showsByAdded},
		{"shows", "added", "desc", reversed(showsByAdded, nil)},
	} {
		for _, limit := range []int{200, 1} {
			got := described(deploy.all(want.kind, want.sort, want.order, limit))
			if want.kind == "shows" {
				got = withoutLabel(got)
			}
			expected := want.list
			if want.kind == "shows" {
				expected = withoutLabel(expected)
			}
			if !slices.Equal(got, expected) {
				t.Errorf("%s by %s %s, %d a page:\n got %q\nwant %q", want.kind, want.sort, want.order, limit, got, expected)
			}
		}
	}
	// No other show starts with Q, so a hidden Quarry would show as a letter too.
	checkLetters(t, deploy, "shows", "asc", []group{
		{"B", []string{"Brook"}}, {"M", []string{"meadow"}}, {"O", []string{"Orchard"}}, {"V", []string{"The Valley"}},
	})
	// With no sort or order, a list is by name, ascending.
	var plain struct {
		Films []map[string]any `json:"films"`
	}
	deploy.decode("/api/v1/films", &plain)
	if got := described(plain.Films); !slices.Equal(got, byName) {
		t.Errorf("films with no sort or order: %q, want name order", got)
	}
}

// withoutLabel drops the label column: a show has none.
func withoutLabel(entries []string) []string {
	var out []string
	for _, entry := range entries {
		parts := strings.Split(entry, "|")
		out = append(out, parts[0]+"|"+parts[2])
	}
	return out
}

// A list entry holds what the contract names, with null for what the files don't
// give: a poster link for the film kept with its picture, none for the show. Only a signed-in device reads lists and letters,
// and no cache may keep them.
func TestListsAreOnlyForASignedInDeviceAndHoldOnlyTheirEntries(t *testing.T) {
	deploy := started(t)
	deploy.put("Dogwood.mkv", "Dogwood.jpg", episodeKey("Brook", "Brook", 1))
	deploy.scan()

	for kind, keys := range map[string][]string{"films": {"id", "label", "name", "watched", "year"}, "shows": {"id", "name", "year"}} {
		entries := deploy.all(kind, "name", "asc", 0)
		if len(entries) != 1 {
			t.Fatalf("%s: %v, want the one title", kind, entries)
		}
		entry := entries[0]
		if link, _ := entry["poster"].(string); kind == "films" && !posterLink.MatchString(link) {
			t.Errorf("%s: the poster link %v is not a path naming the title and a digest", kind, entry["poster"])
		}
		if kind == "shows" && entry["poster"] != nil {
			t.Errorf("%s: a show with no picture has the poster link %v", kind, entry["poster"])
		}
		if wide, given := entry["widePicture"]; !given || wide != nil {
			t.Errorf("%s: a title with no wide picture is given %v, want null", kind, wide)
		}
		delete(entry, "poster")
		delete(entry, "widePicture")
		var got []string
		for key := range entry {
			got = append(got, key)
		}
		slices.Sort(got)
		if !slices.Equal(got, keys) {
			t.Errorf("%s: an entry holds %v, want %v (and poster and widePicture)", kind, got, keys)
		}
		if entry["year"] != nil || entry["label"] != nil {
			t.Errorf("%s: year %v and label %v of a title whose files give neither, want null", kind, entry["year"], entry["label"])
		}
	}

	for _, path := range []string{"/api/v1/films", "/api/v1/films/letters", "/api/v1/shows", "/api/v1/shows/letters"} {
		refused := getAt(t, deploy.base, "", path)
		if refused.status != http.StatusUnauthorized || !strings.Contains(string(refused.body), `"reason":"not-signed-in"`) {
			t.Errorf("%s with no credential: %d %s, want not-signed-in", path, refused.status, refused.body)
		}
		signedIn := deploy.get(path)
		vary := strings.ToLower(strings.Join(signedIn.header.Values("Vary"), ", "))
		if signedIn.status != http.StatusOK || !strings.Contains(signedIn.header.Get("Cache-Control"), "no-store") || !strings.Contains(vary, "authorization") {
			t.Errorf("%s: status %d, Cache-Control %q, Vary %q; want 200, no-store and a Vary on the credential", path, signedIn.status, signedIn.header.Get("Cache-Control"), vary)
		}
	}
}

// stopSQL makes the scan's second batch fail: the last of the new films is in it,
// and the show's new episode, whose key sorts first, is in the first.
const stopSQL = `
CREATE FUNCTION stop_scan_at_last() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.store_key LIKE 'Zz Filler 0599 %' THEN
    RAISE EXCEPTION 'test: the scan is stopped at its last film';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER stop_scan_at_last BEFORE INSERT ON media_sources FOR EACH ROW EXECUTE FUNCTION stop_scan_at_last();`

const stopDropSQL = `
DROP TRIGGER IF EXISTS stop_scan_at_last ON media_sources;
DROP FUNCTION IF EXISTS stop_scan_at_last();`

// A scan that stops partway leaves a show whose new episode it had written
// first in the added order already, without waiting for a finished scan.
func TestAStoppedScanLeavesAShowSortedByTheEpisodeItWrote(t *testing.T) {
	deploy := started(t)
	deploy.put(episodeKey("Aa Show (2001)", "Aa Show (2001)", 1))
	deploy.scan()
	deploy.put(episodeKey("Bb Show (2001)", "Bb Show (2001)", 1))
	deploy.scan()
	if got := names(deploy.all("shows", "added", "desc", 0)); !slices.Equal(got, []string{"Bb Show", "Aa Show"}) {
		t.Fatalf("shows newest first before the stopped scan: %v", got)
	}

	deploy.put(episodeKey("Aa Show (2001)", "Aa Show (2001)", 2))
	for number := range 600 {
		deploy.put(fmt.Sprintf("Zz Filler %04d (2001).mkv", number))
	}
	t.Cleanup(func() { runSQL(deploy, stopDropSQL) })
	runSQL(deploy, stopSQL)
	deploy.requestScan()
	deploy.awaitStoppedScan()
	if deploy.count("SELECT count(*) FROM media_sources WHERE store_key LIKE '%S01E02%'") != 1 {
		t.Fatal("the stopped scan did not commit the batch with the new episode")
	}

	if got := names(deploy.all("shows", "added", "desc", 0)); !slices.Equal(got, []string{"Aa Show", "Bb Show"}) {
		t.Errorf("shows newest first after a scan stopped with a new episode written: %v, want Aa Show first", got)
	}
}

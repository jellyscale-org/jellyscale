//go:build integration

package playback_test

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// sixSeconds is a 6 s H.264 film with AAC sound, 180 pixels tall, whose colour
// comes from its name: two names are two films. A stop at 2 s and one at 4 s are
// both part-way, and more than a second apart.
func sixSeconds(t *testing.T, name string) []byte {
	t.Helper()
	sum := sha256.Sum256([]byte(name))
	return made(t, ".mkv", "-f", "lavfi", "-i", fmt.Sprintf("color=c=0x%x:size=320x180:rate=24:duration=6", sum[:3]),
		"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
}

// filmsNamed are a six-second film under each key.
func filmsNamed(t *testing.T, keys ...string) map[string][]byte {
	t.Helper()
	films := map[string][]byte{}
	for _, key := range keys {
		films[key] = sixSeconds(t, key)
	}
	return films
}

// pipedFilm is a 6 s film whose length can't be read: a Matroska written to a
// pipe.
func pipedFilm(t *testing.T) []byte {
	t.Helper()
	piped, err := exec.Command("ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=6", "-f", "lavfi", "-i", "sine=duration=6",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-f", "matroska", "-").Output()
	if err != nil {
		t.Fatalf("ffmpeg: %v", err)
	}
	return piped
}

// remove takes a film away from where the films are kept.
func (deploy *rig) remove(key string) {
	deploy.t.Helper()
	if err := os.Remove(filepath.Join(deploy.films, key)); err != nil {
		deploy.t.Fatal(err)
	}
}

// rescan scans the films as they are now and waits for them to be read.
func (deploy *rig) rescan() {
	deploy.t.Helper()
	deploy.scan()
	deploy.awaitReading()
}

// started is what an app keeps of a Play answer to count a place by.
type startedAt struct {
	ID          string `json:"id"`
	StartMs     int64  `json:"startMs"`
	FileStartMs int64  `json:"fileStartMs"`
	LengthMs    int64  `json:"lengthMs"`
}

// stopAt plays the title from its beginning, reports positionMs from its first
// moment, and ends the playback. A position of -1 is the film's end.
func (deploy *rig) stopAt(credential, titleID string, positionMs int64) {
	deploy.t.Helper()
	var watching startedAt
	deploy.decode(deploy.play(credential, map[string]any{"titleId": titleID, "startMs": 0, "device": phone()}),
		http.StatusCreated, &watching)
	if positionMs < 0 {
		positionMs = watching.LengthMs
	}
	deploy.reached(credential, watching.ID, watching.FileStartMs+positionMs)
	deploy.end(credential, watching.ID)
}

// scrubbedBack plays the title from its beginning, scrubs into its last 5 %,
// back to positionMs, and ends the playback there.
func (deploy *rig) scrubbedBack(credential, titleID string, positionMs int64) {
	deploy.t.Helper()
	var watching startedAt
	deploy.decode(deploy.play(credential, map[string]any{"titleId": titleID, "startMs": 0, "device": phone()}),
		http.StatusCreated, &watching)
	deploy.reached(credential, watching.ID, watching.FileStartMs+watching.LengthMs-100)
	deploy.reached(credential, watching.ID, watching.FileStartMs+positionMs)
	deploy.end(credential, watching.ID)
}

// continuing is an entry of Continue watching.
type continuing struct {
	Film *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"film"`
	Show *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"show"`
	Episode *struct {
		ID             string  `json:"id"`
		Name           *string `json:"name"`
		SeasonSpecials bool    `json:"seasonSpecials"`
	} `json:"episode"`
	PositionMs int64  `json:"positionMs"`
	LengthMs   *int64 `json:"lengthMs"`
}

// String is the entry as a check names it: the film, or the show and the
// episode's name, and the position.
func (entry continuing) String() string {
	switch {
	case entry.Film != nil:
		return fmt.Sprintf("%s@%d", entry.Film.Name, entry.PositionMs)
	case entry.Show != nil && entry.Episode != nil && entry.Episode.Name != nil:
		return fmt.Sprintf("%s: %s@%d", entry.Show.Name, *entry.Episode.Name, entry.PositionMs)
	}
	return "an entry neither a film nor a named episode"
}

type continuingPage struct {
	Entries []continuing `json:"entries"`
	Next    *string      `json:"next"`
}

// continuePage reads one page of the person's Continue watching.
func (deploy *rig) continuePage(credential string, query url.Values) continuingPage {
	deploy.t.Helper()
	var page continuingPage
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/continue-watching?"+query.Encode(), credential, nil), http.StatusOK, &page)
	return page
}

// wantContinuing fails unless the person's whole Continue watching, in one
// page, is want, in order.
func (deploy *rig) wantContinuing(what, credential string, want ...string) []continuing {
	deploy.t.Helper()
	page := deploy.continuePage(credential, nil)
	got := []string{}
	for _, entry := range page.Entries {
		got = append(got, entry.String())
	}
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) || page.Next != nil {
		deploy.t.Errorf("%s: Continue watching is %q (next %v), want %q", what, got, page.Next, want)
	}
	return page.Entries
}

// showID is the id of the one show the Shows list names name.
func (deploy *rig) showID(name string) string {
	deploy.t.Helper()
	var list struct {
		Shows []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"shows"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/shows?limit=200", deploy.credential, nil), http.StatusOK, &list)
	for _, show := range list.Shows {
		if show.Name == name {
			return show.ID
		}
	}
	deploy.t.Fatalf("the Shows list doesn't name %q", name)
	return ""
}

// episodeIDs are the ids of the show's listed episodes, by their names. Two of
// one name fail the check.
func (deploy *rig) episodeIDs(showName string) map[string]string {
	deploy.t.Helper()
	var details struct {
		Seasons []struct {
			Episodes []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"episodes"`
		} `json:"seasons"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+deploy.showID(showName), deploy.credential, nil), http.StatusOK, &details)
	ids := map[string]string{}
	for _, season := range details.Seasons {
		for _, episode := range season.Episodes {
			if ids[episode.Name] != "" {
				deploy.t.Fatalf("%s has two episodes named %q", showName, episode.Name)
			}
			ids[episode.Name] = episode.ID
		}
	}
	return ids
}

// What a person stopped part-way is listed newest first, a show at its
// episode, the same on each of their devices and never on another person's. A
// page ends where the next starts, and a cursor of another list is refused.
func TestContinueWatchingListsWhatThePersonStoppedPartWayNewestFirstOnEveryDevice(t *testing.T) {
	deploy := started(t, filmsNamed(t, "Amber Cove (2001).mkv", "Birch Hill (2002).mkv",
		"Cedar Lane (2003)/Season 01/Cedar Lane S01E01 - Gate.mkv", "Cedar Lane (2003)/Season 01/Cedar Lane S01E02 - Yard.mkv"))
	mine, other, theirs := deploy.credential, deploy.signIn(), deploy.signInSecondPerson()
	if got := deploy.send(http.MethodGet, "/api/v1/continue-watching", mine, nil); strings.TrimSpace(string(got.body)) != `{"entries":[],"next":null}` {
		t.Errorf("nothing watched yet: %d %s", got.status, got.body)
	}

	deploy.stopAt(mine, deploy.filmID("Amber Cove"), 2000)
	deploy.stopAt(mine, deploy.filmID("Birch Hill"), 3000)
	deploy.stopAt(other, deploy.episodeIDs("Cedar Lane")["Yard"], 4000)
	want := []string{"Cedar Lane: Yard@4000", "Birch Hill@3000", "Amber Cove@2000"}
	deploy.wantContinuing("the device that watched the films", mine, want...)
	deploy.wantContinuing("the device that watched the episode", other, want...)
	deploy.wantContinuing("another person, who watched nothing", theirs)

	deploy.stopAt(theirs, deploy.filmID("Amber Cove"), 4500)
	deploy.wantContinuing("another person, after their own watch", theirs, "Amber Cove@4500")
	deploy.wantContinuing("the first person, after another's watch", mine, want...)

	first := deploy.continuePage(mine, url.Values{"limit": {"2"}})
	if len(first.Entries) != 2 || first.Next == nil {
		t.Fatalf("a page of 2 of 3 entries: %d entries, next %v", len(first.Entries), first.Next)
	}
	second := deploy.continuePage(mine, url.Values{"limit": {"2"}, "from": {*first.Next}})
	var paged []string
	for _, entry := range append(first.Entries, second.Entries...) {
		paged = append(paged, entry.String())
	}
	if !slices.Equal(paged, want) || second.Next != nil {
		t.Errorf("in pages of 2: %q (next %v), want %q", paged, second.Next, want)
	}

	var films struct {
		Next *string `json:"next"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/films?limit=1", mine, nil), http.StatusOK, &films)
	if films.Next == nil {
		t.Fatal("the Films list gave no next page")
	}
	for what, query := range map[string]string{
		"a cursor of the Films list": "from=" + url.QueryEscape(*films.Next),
		"a limit of 0":               "limit=0",
		"a limit of 201":             "limit=201",
		"a limit given twice":        "limit=2&limit=2",
	} {
		wantRefused(t, what, deploy.send(http.MethodGet, "/api/v1/continue-watching?"+query, mine, nil),
			http.StatusBadRequest, "invalid-request", "update-app")
	}
	wantRefused(t, "the Films list given a cursor of Continue watching",
		deploy.send(http.MethodGet, "/api/v1/films?from="+url.QueryEscape(*first.Next), mine, nil),
		http.StatusBadRequest, "invalid-request", "update-app")
	wantRefused(t, "no credential", deploy.send(http.MethodGet, "/api/v1/continue-watching", "", nil),
		http.StatusUnauthorized, "not-signed-in", "sign-in")
}

// A title watched to its end leaves the list, and comes back at the place
// where it is next stopped part-way. A first watch that scrubs into the last
// 5 % and back stays listed where it stopped: a film, and a show at its episode.
func TestATitleStoppedPartWayAfterItsEndIsListedAtThatStop(t *testing.T) {
	deploy := started(t, filmsNamed(t, "Dune Walk (2004).mkv", "Elm Row (2005).mkv",
		"Fern Bay (2006)/Season 01/Fern Bay S01E01 - Tide.mkv", "Fern Bay (2006)/Season 01/Fern Bay S01E02 - Wake.mkv"))
	mine, other := deploy.credential, deploy.signIn()
	dune := deploy.filmID("Dune Walk")

	deploy.stopAt(mine, dune, 2000)
	deploy.stopAt(mine, dune, -1)
	deploy.wantContinuing("watched to its end", other)
	deploy.stopAt(mine, dune, 3000)
	deploy.wantContinuing("watched again part-way", other, "Dune Walk@3000")

	deploy.scrubbedBack(mine, deploy.filmID("Elm Row"), 2500)
	deploy.scrubbedBack(mine, deploy.episodeIDs("Fern Bay")["Tide"], 3500)
	deploy.wantContinuing("scrubbed into the last 5 % and back", other,
		"Fern Bay: Tide@3500", "Elm Row@2500", "Dune Walk@3000")
}

// An entry's position and length are where Play with no start begins and how
// long what it starts is, on the title's own clock, whichever version was
// watched: a place past the end of the version Play starts is that version's
// end. A version of unknown length has none.
func TestAnEntryStartsWhereAndLastsAsLongAsWhatPlayStarts(t *testing.T) {
	films, _, _ := placedFilms(t)
	films["Open Tide (2004).mkv"] = pipedFilm(t)
	// Of these two versions, Play starts the larger picture, which is shorter.
	films["Cap Tide (2004)/Cap Tide (2004) - 360p.mkv"] = made(t, ".mkv", "-f", "lavfi", "-i", "color=c=coral:size=640x360:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	films["Cap Tide (2004)/Cap Tide (2004) - 180p.mkv"] = sixSeconds(t, "Cap Tide (2004) - 180p.mkv")
	// The version Play chooses is listed after the one watched.
	const larger = "Held Tide (2004)/Held Tide (2004) - 360p.mkv"
	later := films[larger]
	delete(films, larger)
	deploy := started(t, films)
	deploy.put(larger, later)
	deploy.rescan()
	mine := deploy.credential
	held, open := deploy.filmID("Held Tide"), deploy.filmID("Open Tide")
	if length := deploy.onlyVersion(open).LengthMs; length != 0 {
		t.Fatalf("the piped film reads a length of %d ms, and this check needs one with none", length)
	}
	short := deploy.versionOfHeight(held, 180)

	var watching startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": held, "versionId": short, "startMs": 0, "device": phone()}),
		http.StatusCreated, &watching)
	deploy.reached(mine, watching.ID, watching.FileStartMs+3000)
	deploy.end(mine, watching.ID)
	deploy.stopAt(mine, open, 2500)
	capped := deploy.filmID("Cap Tide")
	deploy.decode(deploy.play(mine, map[string]any{"titleId": capped, "versionId": deploy.versionOfHeight(capped, 180),
		"startMs": 0, "device": phone()}), http.StatusCreated, &watching)
	deploy.reached(mine, watching.ID, watching.FileStartMs+5000)
	deploy.end(mine, watching.ID)
	var shorter int64
	for _, each := range deploy.versions(capped) {
		if each.Picture != nil && each.Picture.Height == 360 {
			shorter = each.LengthMs
		}
	}
	if shorter == 0 || shorter >= 5000 {
		t.Fatalf("the version Play starts of Cap Tide is %d ms long; this check needs one shorter than the 5000 ms watched", shorter)
	}

	entries := deploy.wantContinuing("after a watch of each", mine,
		fmt.Sprintf("Cap Tide@%d", shorter), "Open Tide@2500", "Held Tide@3000")
	if len(entries) != 3 {
		t.FailNow()
	}
	if entries[1].LengthMs != nil {
		t.Errorf("a version of unknown length: lengthMs %d, want null", *entries[1].LengthMs)
	}
	for _, entry := range entries {
		var plays startedAt
		deploy.decode(deploy.play(mine, map[string]any{"titleId": entry.Film.ID, "device": phone()}), http.StatusCreated, &plays)
		if got := plays.StartMs - plays.FileStartMs; entry.PositionMs != got {
			t.Errorf("%s: positionMs %d, and Play starts %d ms from the first moment", entry.Film.Name, entry.PositionMs, got)
		}
		if entry.LengthMs != nil && *entry.LengthMs != plays.LengthMs {
			t.Errorf("%s: lengthMs %d, and Play starts a version %d ms long", entry.Film.Name, *entry.LengthMs, plays.LengthMs)
		}
	}
}

// An entry lasts as long as the version Play starts: for a device that shows
// HDR, a smaller HDR picture before a larger SDR one, though the two differ in
// length.
func TestAnEntryLastsAsLongAsTheHDRVersionPlayStartsBeforeALargerPicture(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Glow Tide (2004)/Glow Tide (2004) - 720p.mp4": sixChannel(t, ".mp4", "gray", 720),
		"Glow Tide (2004)/Glow Tide (2004) - 360p.mp4": hdr360(t, "olive", 2),
	})
	mine, glow := deploy.credential, deploy.filmID("Glow Tide")
	var hdr, larger int64
	for _, each := range deploy.versions(glow) {
		if each.Picture != nil && each.Picture.Height == 360 {
			hdr = each.LengthMs
		} else {
			larger = each.LengthMs
		}
	}
	if hdr == 0 || hdr == larger {
		t.Fatalf("the HDR version is %d ms long and the larger one %d ms; this check needs two lengths", hdr, larger)
	}

	var watching startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": glow, "startMs": 0, "device": hdrBrowser()}),
		http.StatusCreated, &watching)
	if watching.LengthMs != hdr {
		t.Fatalf("Play starts a version %d ms long, and this check needs the HDR one's %d ms", watching.LengthMs, hdr)
	}
	deploy.reached(mine, watching.ID, watching.FileStartMs+1500)
	deploy.end(mine, watching.ID)

	entries := deploy.wantContinuing("after a watch", mine, "Glow Tide@1500")
	if len(entries) != 1 || entries[0].LengthMs == nil {
		t.Fatal("the entry has no lengthMs, and Play starts a version of known length")
	}
	if got := *entries[0].LengthMs; got != hdr {
		t.Errorf("lengthMs %d, and Play starts the HDR version, %d ms long", got, hdr)
	}
}

// A show is listed at the regular episode after the last one watched to its
// end, into the next season, also once the episodes watched are gone. Specials
// never move it: one stopped part-way is listed on its own.
func TestAShowIsListedAtTheEpisodeAfterTheLastWatchedToItsEnd(t *testing.T) {
	const show = "Harbour Lights (2010)/"
	deploy := started(t, filmsNamed(t,
		show+"Season 01/Harbour Lights S01E01 - Anchor.mkv", show+"Season 01/Harbour Lights S01E02 - Bell.mkv",
		show+"Season 01/Harbour Lights S01E03 - Chain.mkv", show+"Season 01/Harbour Lights S01E04 - Deck.mkv",
		show+"Season 01/Harbour Lights S01E05 - Ebb.mkv", show+"Season 02/Harbour Lights S02E01 - Flag.mkv",
		show+"Specials/Harbour Lights S00E01 - Behind.mkv", show+"Specials/Harbour Lights S00E02 - Gala.mkv"))
	mine, other := deploy.credential, deploy.signIn()
	episodes := deploy.episodeIDs("Harbour Lights")

	deploy.stopAt(mine, episodes["Chain"], -1)
	deploy.wantContinuing("the third episode watched to its end", other, "Harbour Lights: Deck@0")
	var whole struct {
		Entries []map[string]any `json:"entries"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/continue-watching", other, nil), http.StatusOK, &whole)
	if len(whole.Entries) == 1 {
		same(t, "a show's entry", whole.Entries[0], fmt.Sprintf(`{
			"show": {"id": %q, "name": "Harbour Lights", "year": 2010, "poster": null, "widePicture": null},
			"episode": {"id": %q, "number": 4, "lastNumber": null, "name": "Deck", "seasonNumber": 1,
				"seasonSpecials": false, "seasonName": null, "showName": "Harbour Lights", "ready": true, "watched": false,
				"pictureFormats": [{"size": "sd", "hdr": "sdr"}]},
			"positionMs": 0, "lengthMs": %d}`,
			deploy.showID("Harbour Lights"), episodes["Deck"], deploy.onlyVersion(episodes["Deck"]).LengthMs))
	}

	deploy.stopAt(mine, episodes["Behind"], -1)
	deploy.wantContinuing("a special watched to its end", other, "Harbour Lights: Deck@0")
	deploy.stopAt(mine, episodes["Gala"], 2000)
	entries := deploy.wantContinuing("a special stopped part-way", other, "Harbour Lights: Gala@2000", "Harbour Lights: Deck@0")
	if len(entries) == 2 && !entries[0].Episode.SeasonSpecials {
		t.Error("the special's entry doesn't say it is a special")
	}

	for _, gone := range []string{"S01E01 - Anchor", "S01E02 - Bell", "S01E03 - Chain"} {
		deploy.remove(show + "Season 01/Harbour Lights " + gone + ".mkv")
	}
	deploy.rescan()
	if _, listed := deploy.episodeIDs("Harbour Lights")["Chain"]; listed {
		t.Fatal("the episodes taken away are still listed")
	}
	deploy.wantContinuing("the episodes watched taken away", other, "Harbour Lights: Gala@2000", "Harbour Lights: Deck@0")

	deploy.stopAt(mine, episodes["Ebb"], -1)
	deploy.wantContinuing("the season's last watched to its end", other, "Harbour Lights: Flag@0", "Harbour Lights: Gala@2000")
}

// The next episode is numbered above the last number of the one watched to its
// end, at its own place: after a file of two episodes, not the second of them
// again; after one of two episodes of one number, not the other.
func TestTheNextEpisodeIsNumberedAboveTheLastWatched(t *testing.T) {
	const season = "Pier Road (2011)/Season 01/Pier Road "
	const other = "Season 01/Pier Road S01E04 - Knot.mkv"
	films := filmsNamed(t, season+"S01E01-E02 - Twins.mkv", season+"S01E02 - Echo.mkv", season+"S01E03 - Third.mkv",
		season+"S01E04 - Rope.mkv", season+"S01E05 - Fifth.mkv", "Pierroad (2011)/"+other)
	deploy := started(t, films)
	// The other show turns out to be the same one: its episode keeps its
	// numbers beside the one the show has.
	deploy.put("Pier Road (2011) {tmdb-91}/"+other, films["Pierroad (2011)/"+other])
	deploy.remove("Pierroad (2011)/" + other)
	deploy.rescan()
	episodes := deploy.episodeIDs("Pier Road")
	if episodes["Knot"] == "" || episodes["Rope"] == "" {
		t.Fatalf("the fixture's show has no two episodes 4: %v", episodes)
	}

	deploy.stopAt(deploy.credential, episodes["Third"], 2500)
	deploy.stopAt(deploy.credential, episodes["Twins"], -1)
	deploy.wantContinuing("a file of episodes 1 and 2 watched to its end", deploy.credential, "Pier Road: Third@2500")
	deploy.stopAt(deploy.credential, episodes["Knot"], -1)
	deploy.wantContinuing("one of two episodes 4 watched to its end", deploy.credential, "Pier Road: Fifth@0")
}

// A show watched to its last episode leaves the list, and comes back, first, by
// when it arrived, when an episode after that one is listed; not for one filled
// in before it, nor for a special.
func TestACaughtUpShowComesBackWithAnEpisodeAfterTheLastWatched(t *testing.T) {
	const show = "Quay Street (2012)/"
	deploy := started(t, filmsNamed(t, "Dock Yard (2007).mkv", show+"Season 01/Quay Street S01E01 - One.mkv",
		show+"Season 01/Quay Street S01E02 - Two.mkv", show+"Season 01/Quay Street S01E04 - Four.mkv"))
	mine := deploy.credential

	deploy.stopAt(mine, deploy.episodeIDs("Quay Street")["Four"], -1)
	deploy.wantContinuing("the last episode watched to its end", mine)
	deploy.stopAt(mine, deploy.filmID("Dock Yard"), 2000)

	for _, key := range []string{show + "Season 01/Quay Street S01E03 - Three.mkv", show + "Specials/Quay Street S00E01 - Extra.mkv"} {
		deploy.put(key, sixSeconds(t, key))
	}
	deploy.rescan()
	deploy.wantContinuing("an episode filled in before the last watched, and a special", mine, "Dock Yard@2000")

	const five = show + "Season 01/Quay Street S01E05 - Five.mkv"
	deploy.put(five, sixSeconds(t, five))
	deploy.rescan()
	deploy.wantContinuing("an episode after the last watched", mine, "Quay Street: Five@0", "Dock Yard@2000")
}

// A film is listed only while it is: one whose file goes leaves the list and
// comes back with its place when the file does. Two films that become one are
// one entry, at the newer of their places.
func TestAFilmIsListedWhileItIsListedAndTwoJoinedOnce(t *testing.T) {
	films := filmsNamed(t, "Gull Rock (2008).mkv", "Join Tide (2004) {tmdb-55}.mkv", "Hazel Moor (2009).mkv", "Ivy Gate (2010).mkv")
	deploy := started(t, films)
	mine := deploy.credential
	gull, older := deploy.filmID("Gull Rock"), deploy.filmID("Join Tide")
	const newer = "Join.Tide.2004.mkv"
	deploy.put(newer, sixSeconds(t, newer))
	deploy.rescan()
	var newerID string
	var list struct {
		Films []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"films"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/films?sort=name&limit=200", mine, nil), http.StatusOK, &list)
	for _, film := range list.Films {
		if film.Name == "Join Tide" && film.ID != older {
			newerID = film.ID
			break
		}
	}
	if newerID == "" {
		t.Fatal("the second Join Tide was not listed")
	}

	deploy.stopAt(mine, gull, 3000)
	deploy.stopAt(mine, older, 2000)
	deploy.stopAt(mine, newerID, 4000)
	if err := os.Rename(filepath.Join(deploy.films, newer), filepath.Join(deploy.films, "Join.Tide.2004 {tmdb-55}.mkv")); err != nil {
		t.Fatal(err)
	}
	deploy.rescan()
	if got := deploy.count("SELECT count(*) FROM items WHERE id = $1 AND merged_into = $2", newerID, older); got != 1 {
		t.Fatal("the fixture's two films were not joined")
	}
	entries := deploy.wantContinuing("two films joined", mine, "Join Tide@4000", "Gull Rock@3000")
	if len(entries) == 2 && entries[0].Film.ID != older {
		t.Errorf("the joined films are listed as %s, want the title kept, %s", entries[0].Film.ID, older)
	}

	deploy.remove("Gull Rock (2008).mkv")
	deploy.rescan()
	deploy.wantContinuing("a film whose file went", mine, "Join Tide@4000")
	deploy.put("Gull Rock (2008).mkv", films["Gull Rock (2008).mkv"])
	deploy.rescan()
	deploy.wantContinuing("a film whose file came back", mine, "Join Tide@4000", "Gull Rock@3000")
}

// restartedAtStart plays the title from its beginning, watches a while, goes
// back to the very start and stops there.
func (deploy *rig) restartedAtStart(credential, titleID string) {
	deploy.t.Helper()
	var watching startedAt
	deploy.decode(deploy.play(credential, map[string]any{"titleId": titleID, "startMs": 0, "device": phone()}),
		http.StatusCreated, &watching)
	deploy.reached(credential, watching.ID, watching.FileStartMs+3000)
	deploy.reached(credential, watching.ID, watching.FileStartMs)
	deploy.end(credential, watching.ID)
}

// An episode watched to its end and then taken back to its start still counts
// as finished, as of when it was finished: its show stays at the episode after
// it, and a show caught up on comes back when a new episode arrives.
func TestAWatchedEpisodeTakenBackToItsStartStillCountsAsFinished(t *testing.T) {
	const rowan, sorrel = "Rowan Close (2013)/Season 01/Rowan Close ", "Sorrel Lane (2014)/Season 01/Sorrel Lane "
	deploy := started(t, filmsNamed(t, rowan+"S01E01 - Alpha.mkv", rowan+"S01E02 - Beta.mkv",
		rowan+"S01E03 - Gamma.mkv", rowan+"S01E04 - Delta.mkv", sorrel+"S01E01 - One.mkv"))
	mine := deploy.credential
	episodes := deploy.episodeIDs("Rowan Close")

	deploy.stopAt(mine, episodes["Alpha"], -1)
	deploy.restartedAtStart(mine, episodes["Alpha"])
	deploy.wantContinuing("the first episode finished, then taken back to its start", mine, "Rowan Close: Beta@0")

	deploy.stopAt(mine, episodes["Beta"], -1)
	deploy.stopAt(mine, episodes["Gamma"], -1)
	deploy.restartedAtStart(mine, episodes["Gamma"])
	deploy.wantContinuing("the third finished, then taken back to its start", mine, "Rowan Close: Delta@0")

	deploy.stopAt(mine, deploy.episodeIDs("Sorrel Lane")["One"], -1)
	deploy.restartedAtStart(mine, deploy.episodeIDs("Sorrel Lane")["One"])
	deploy.wantContinuing("a show caught up on, its last episode taken back to its start", mine, "Rowan Close: Delta@0")
	const two = sorrel + "S01E02 - Two.mkv"
	deploy.put(two, sixSeconds(t, two))
	deploy.rescan()
	deploy.wantContinuing("a new episode of that show", mine, "Sorrel Lane: Two@0", "Rowan Close: Delta@0")
}

// An episode whose file is gone is never offered: not as the next episode, and
// not where it was stopped part-way. The show is listed at the one after it.
func TestAnEpisodeWhoseFileIsGoneIsNeverOffered(t *testing.T) {
	const tansy, umber = "Tansy Row (2015)/Season 01/Tansy Row ", "Umber Way (2016)/Season 01/Umber Way "
	deploy := started(t, filmsNamed(t, tansy+"S01E01 - Ash.mkv", tansy+"S01E02 - Birch.mkv", tansy+"S01E03 - Cedar.mkv",
		umber+"S01E01 - Dove.mkv", umber+"S01E02 - Egret.mkv", umber+"S01E03 - Finch.mkv"))
	mine := deploy.credential

	deploy.stopAt(mine, deploy.episodeIDs("Tansy Row")["Ash"], -1)
	deploy.stopAt(mine, deploy.episodeIDs("Umber Way")["Egret"], 2000)
	deploy.wantContinuing("before any file goes", mine, "Umber Way: Egret@2000", "Tansy Row: Birch@0")
	deploy.remove(tansy + "S01E02 - Birch.mkv")
	deploy.remove(umber + "S01E02 - Egret.mkv")
	deploy.rescan()
	deploy.wantContinuing("the next episode and the one stopped part-way gone", mine, "Umber Way: Finch@0", "Tansy Row: Cedar@0")
}

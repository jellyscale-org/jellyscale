//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

func (deploy *rig) removeContinuing(credential, titleID string) answer {
	deploy.t.Helper()
	return deploy.send(http.MethodDelete, "/api/v1/continue-watching/"+titleID, credential, nil)
}

func (deploy *rig) showIDOf(name string) string {
	deploy.t.Helper()
	var list struct {
		Shows []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"shows"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/shows?sort=name&limit=200", deploy.credential, nil), http.StatusOK, &list)
	for _, each := range list.Shows {
		if each.Name == name {
			return each.ID
		}
	}
	deploy.t.Fatalf("show %q not listed", name)
	return ""
}

func (deploy *rig) seasonIDOf(showID string) string {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(deploy.t.Context())
	var id string
	if err := conn.QueryRow(deploy.t.Context(), `SELECT id::text FROM items WHERE parent_id = $1::uuid AND kind = 'season' LIMIT 1`, showID).Scan(&id); err != nil {
		deploy.t.Fatalf("season of show %s: %v", showID, err)
	}
	return id
}

func TestRemoveFromContinueWatchingFilmAcrossDevicesAndProfiles(t *testing.T) {
	const show = "Alder Bay (2015)/"
	deploy := started(t, filmsNamed(t,
		"Slate Creek (2004).mkv",
		show+"Season 01/Alder Bay S01E01 - First.mkv",
	))
	deviceOne, deviceTwo := deploy.credential, deploy.signIn()
	otherPerson := deploy.signInSecondPerson()
	filmID := deploy.filmID("Slate Creek")
	seasonID := deploy.seasonIDOf(deploy.showIDOf("Alder Bay"))

	deploy.stopAt(deviceOne, filmID, 2500)
	deploy.stopAt(otherPerson, filmID, 3000)

	deploy.wantContinuing("before removal on device one", deviceOne, "Slate Creek@2500")
	deploy.wantContinuing("before removal on device two", deviceTwo, "Slate Creek@2500")

	got := deploy.removeContinuing(deviceOne, filmID)
	if got.status != http.StatusNoContent {
		t.Fatalf("remove status %d, want 204: %s", got.status, got.body)
	}
	if cc := got.header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if vary := got.header.Get("Vary"); vary != "Authorization, Cookie, Jellyscale-Page-Key" {
		t.Errorf("Vary = %q, want Authorization, Cookie, Jellyscale-Page-Key", vary)
	}

	// Idempotent double delete, unknown UUID, and season UUID all answer 204.
	for name, id := range map[string]string{
		"second delete": filmID,
		"unknown uuid":  "11111111-2222-4333-8444-555555555555",
		"season uuid":   seasonID,
	} {
		if again := deploy.removeContinuing(deviceOne, id); again.status != http.StatusNoContent {
			t.Errorf("%s: status %d, want 204: %s", name, again.status, again.body)
		}
	}
	wantRefused(t, "malformed title id", deploy.removeContinuing(deviceOne, "not-a-uuid"),
		http.StatusBadRequest, "invalid-request", "update-app")

	deploy.wantContinuing("after removal on device one", deviceOne)
	deploy.wantContinuing("after removal on device two", deviceTwo)
	deploy.wantContinuing("other person unaffected", otherPerson, "Slate Creek@3000")

	// Saved place is preserved: playing again resumes from the kept place and
	// advancing brings the film back.
	var resumed startedAt
	deploy.decode(deploy.play(deviceTwo, map[string]any{"titleId": filmID, "device": phone()}), http.StatusCreated, &resumed)
	if gotMs := resumed.StartMs - resumed.FileStartMs; gotMs != 2500 {
		t.Errorf("resume after removal started at %d ms, want kept 2500 ms", gotMs)
	}
	deploy.reached(deviceTwo, resumed.ID, resumed.FileStartMs+4000)
	deploy.end(deviceTwo, resumed.ID)
	deploy.wantContinuing("after replaying removed film", deviceOne, "Slate Creek@4000")
}

func TestRemoveFromContinueWatchingShowsSpecialsAndNewEpisodes(t *testing.T) {
	const show = "Tallow Reach (2016)/"
	deploy := started(t, filmsNamed(t,
		show+"Season 01/Tallow Reach S01E01 - One.mkv",
		show+"Season 01/Tallow Reach S01E02 - Two.mkv",
		show+"Specials/Tallow Reach S00E01 - Special.mkv",
	))
	mine := deploy.credential
	showID := deploy.showIDOf("Tallow Reach")
	episodes := deploy.episodeIDs("Tallow Reach")

	// Part-way regular episode and part-way special.
	deploy.stopAt(mine, episodes["One"], 2000)
	deploy.stopAt(mine, episodes["Special"], 2500)
	deploy.wantContinuing("show and special before removal", mine, "Tallow Reach: Special@2500", "Tallow Reach: One@2000")

	// Removing by a regular episode's id hides the whole show, leaving the special.
	if got := deploy.removeContinuing(mine, episodes["One"]); got.status != http.StatusNoContent {
		t.Fatalf("remove regular episode: status %d, want 204: %s", got.status, got.body)
	}
	deploy.wantContinuing("after removing regular episode", mine, "Tallow Reach: Special@2500")

	// A newly added episode must not bring a removed show back.
	const three = show + "Season 01/Tallow Reach S01E03 - Three.mkv"
	deploy.put(three, sixSeconds(t, three))
	deploy.rescan()
	deploy.wantContinuing("after adding new episode to removed show", mine, "Tallow Reach: Special@2500")

	// Playing a regular episode again resumes from the kept place and returns the show.
	var resumed startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": episodes["One"], "device": phone()}), http.StatusCreated, &resumed)
	if gotMs := resumed.StartMs - resumed.FileStartMs; gotMs != 2000 {
		t.Errorf("resume on removed show's episode started at %d ms, want kept 2000 ms", gotMs)
	}
	deploy.reached(mine, resumed.ID, resumed.FileStartMs+4000)
	deploy.end(mine, resumed.ID)
	deploy.wantContinuing("after playing removed show's episode", mine, "Tallow Reach: One@4000", "Tallow Reach: Special@2500")

	// Finishing episode 1 puts episode 2 as next-episode. Removing by show id hides
	// the whole show while leaving the part-way special visible.
	deploy.stopAt(mine, episodes["One"], -1)
	deploy.wantContinuing("next episode before show removal", mine, "Tallow Reach: Two@0", "Tallow Reach: Special@2500")
	if got := deploy.removeContinuing(mine, showID); got.status != http.StatusNoContent {
		t.Fatalf("remove show: status %d, want 204: %s", got.status, got.body)
	}
	deploy.wantContinuing("after removing show with next episode", mine, "Tallow Reach: Special@2500")

	// Another newly added episode still must not revive the removed show.
	const four = show + "Season 01/Tallow Reach S01E04 - Four.mkv"
	deploy.put(four, sixSeconds(t, four))
	deploy.rescan()
	deploy.wantContinuing("after adding episode four to removed show", mine, "Tallow Reach: Special@2500")

	// Removing the part-way special hides only that special.
	if got := deploy.removeContinuing(mine, episodes["Special"]); got.status != http.StatusNoContent {
		t.Fatalf("remove special: status %d, want 204: %s", got.status, got.body)
	}
	deploy.wantContinuing("after removing special", mine)
}

func TestRemoveFromContinueWatchingSpecialDoesNotHideShow(t *testing.T) {
	const show = "Bramwell Moor (2017)/"
	deploy := started(t, filmsNamed(t,
		show+"Season 01/Bramwell Moor S01E01 - Pilot.mkv",
		show+"Specials/Bramwell Moor S00E01 - Bonus.mkv",
	))
	mine := deploy.credential
	episodes := deploy.episodeIDs("Bramwell Moor")

	deploy.stopAt(mine, episodes["Pilot"], 2000)
	deploy.stopAt(mine, episodes["Bonus"], 3000)
	if got := deploy.removeContinuing(mine, episodes["Bonus"]); got.status != http.StatusNoContent {
		t.Fatalf("remove special: status %d, want 204: %s", got.status, got.body)
	}
	deploy.wantContinuing("after removing only special", mine, "Bramwell Moor: Pilot@2000")
}

func TestRemoveFromContinueWatchingUpperCaseIDs(t *testing.T) {
	const showA = "Kestrel Wharf (2018)/"
	const showB = "Larkspur Lane (2019)/"
	deploy := started(t, filmsNamed(t,
		"Mallow Pond (2005).mkv",
		showA+"Season 01/Kestrel Wharf S01E01 - First.mkv",
		showA+"Specials/Kestrel Wharf S00E01 - Extra.mkv",
		showB+"Season 01/Larkspur Lane S01E01 - Open.mkv",
	))
	mine := deploy.credential
	filmID := deploy.filmID("Mallow Pond")
	epA := deploy.episodeIDs("Kestrel Wharf")
	showBID := deploy.showIDOf("Larkspur Lane")
	epB := deploy.episodeIDs("Larkspur Lane")

	deploy.stopAt(mine, filmID, 2000)
	deploy.stopAt(mine, epA["First"], 2200)
	deploy.stopAt(mine, epA["Extra"], 2400)
	deploy.stopAt(mine, epB["Open"], 2600)

	for name, id := range map[string]string{
		"upper-case film":            strings.ToUpper(filmID),
		"upper-case regular episode": strings.ToUpper(epA["First"]),
		"upper-case special":         strings.ToUpper(epA["Extra"]),
		"upper-case show":            strings.ToUpper(showBID),
	} {
		if got := deploy.removeContinuing(mine, id); got.status != http.StatusNoContent {
			t.Fatalf("%s: status %d, want 204: %s", name, got.status, got.body)
		}
	}
	deploy.wantContinuing("after removing all entries by upper-case ids", mine)
}

func TestRemoveFromContinueWatchingLateReportVsOpenPlayback(t *testing.T) {
	deploy := started(t, filmsNamed(t, "Drift Lane (2006).mkv", "Open Pier (2006).mkv"))
	mine := deploy.credential
	drift, open := deploy.filmID("Drift Lane"), deploy.filmID("Open Pier")

	// Ended playback: a late report arriving after removal carries the time the
	// playback last moved the place and must not revive the entry.
	var ended startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": drift, "startMs": 0, "device": phone()}), http.StatusCreated, &ended)
	deploy.reached(mine, ended.ID, ended.FileStartMs+2000)
	deploy.end(mine, ended.ID)
	if got := deploy.removeContinuing(mine, drift); got.status != http.StatusNoContent {
		t.Fatalf("remove drift: status %d, want 204: %s", got.status, got.body)
	}
	wantRefused(t, "late report after removal", deploy.report(mine, ended.ID, ended.FileStartMs+4000),
		http.StatusGone, "playback-ended", "play-again")
	deploy.wantContinuing("after late report on removed film", mine)

	// Still-open playback: a report that does not move the position stays hidden,
	// while advancing the place after removal returns the entry.
	var live startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": open, "startMs": 0, "device": phone()}), http.StatusCreated, &live)
	deploy.reached(mine, live.ID, live.FileStartMs+2000)
	if got := deploy.removeContinuing(mine, open); got.status != http.StatusNoContent {
		t.Fatalf("remove open: status %d, want 204: %s", got.status, got.body)
	}
	deploy.wantContinuing("after removing open playback", mine)

	deploy.reached(mine, live.ID, live.FileStartMs+2000)
	deploy.wantContinuing("open playback reporting unchanged position", mine)

	deploy.reached(mine, live.ID, live.FileStartMs+4000)
	deploy.wantContinuing("open playback advancing after removal", mine, "Open Pier@4000")
}

func TestRemoveFromContinueWatchingSurvivesTitleJoin(t *testing.T) {
	deploy := started(t, filmsNamed(t, "Merge Quay (2004) {tmdb-88}.mkv"))
	mine := deploy.credential
	olderID := deploy.filmID("Merge Quay")

	const newerFile = "Merge.Quay.2004.mkv"
	deploy.put(newerFile, sixSeconds(t, newerFile))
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
		if film.Name == "Merge Quay" && film.ID != olderID {
			newerID = film.ID
			break
		}
	}
	if newerID == "" {
		t.Fatal("second Merge Quay film was not listed")
	}

	// Hide the newer title after moving both places so neither title moved after
	// the removal; joining newer into older must keep the combined entry hidden
	// while preserving the saved place.
	deploy.stopAt(mine, olderID, 2000)
	deploy.stopAt(mine, newerID, 3500)
	if got := deploy.removeContinuing(mine, newerID); got.status != http.StatusNoContent {
		t.Fatalf("remove newer film: status %d, want 204: %s", got.status, got.body)
	}
	if err := os.Rename(filepath.Join(deploy.films, newerFile), filepath.Join(deploy.films, "Merge.Quay.2004 {tmdb-88}.mkv")); err != nil {
		t.Fatal(err)
	}
	deploy.rescan()
	if got := deploy.count("SELECT count(*) FROM items WHERE id = $1 AND merged_into = $2", newerID, olderID); got != 1 {
		t.Fatal("the fixture's two films were not joined")
	}
	deploy.wantContinuing("after joining hidden newer film into older", mine)

	var resumed startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": olderID, "device": phone()}), http.StatusCreated, &resumed)
	if gotMs := resumed.StartMs - resumed.FileStartMs; gotMs != 3500 {
		t.Errorf("resume after join started at %d ms, want kept 3500 ms", gotMs)
	}
}

func TestRemoveFromContinueWatchingShowSurvivesJoin(t *testing.T) {
	const olderShow = "Harbor Mist (2013)/"
	const newerShow = "Harbor Mist (2014)/"
	deploy := started(t, filmsNamed(t,
		olderShow+"Season 01/Harbor Mist S01E01 - One.mkv",
		newerShow+"Season 01/Harbor Mist S01E02 - Two.mkv",
	))
	mine := deploy.credential
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(t.Context())
	var ep1, ep2, ep1Show, ep2Show string
	if err := conn.QueryRow(t.Context(), `SELECT e.id::text, s.parent_id::text FROM items e JOIN items s ON s.id = e.parent_id WHERE e.kind = 'episode' AND e.name = 'One'`).Scan(&ep1, &ep1Show); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(t.Context(), `SELECT e.id::text, s.parent_id::text FROM items e JOIN items s ON s.id = e.parent_id WHERE e.kind = 'episode' AND e.name = 'Two'`).Scan(&ep2, &ep2Show); err != nil {
		t.Fatal(err)
	}
	if ep1Show == ep2Show {
		t.Fatalf("expected two separate Harbor Mist shows, both episodes belong to %s", ep1Show)
	}

	// Ensure the show created earlier is the keeper so ep2Show merges into ep1Show.
	deploy.stopAt(mine, ep1, 2000)
	deploy.stopAt(mine, ep2, 3000)
	if got := deploy.removeContinuing(mine, ep2Show); got.status != http.StatusNoContent {
		t.Fatalf("remove newer show: status %d, want 204: %s", got.status, got.body)
	}
	// Rename the newer show folder so both share name and year while keeping distinct paths on disk.
	if err := os.Rename(filepath.Join(deploy.films, "Harbor Mist (2014)"), filepath.Join(deploy.films, "Harbor Mist (2013) {tmdb-77}")); err != nil {
		t.Fatalf("rename newer show: %v", err)
	}
	deploy.rescan()
	var mergedTo string
	_ = conn.QueryRow(t.Context(), `SELECT COALESCE(merged_into::text, '') FROM items WHERE id = $1::uuid`, ep2Show).Scan(&mergedTo)
	if mergedTo != ep1Show {
		var alt string
		_ = conn.QueryRow(t.Context(), `SELECT COALESCE(merged_into::text, '') FROM items WHERE id = $1::uuid`, ep1Show).Scan(&alt)
		t.Fatalf("expected show %s merged_into %s, got %q (reverse %q)", ep2Show, ep1Show, mergedTo, alt)
	}
	deploy.wantContinuing("after joining hidden newer show into older", mine)
}

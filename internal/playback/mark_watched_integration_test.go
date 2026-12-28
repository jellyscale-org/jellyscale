//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/place"
	"jellyscale/internal/testenv/servertest"
)

func (deploy *rig) markWatched(credential, titleID string, watched bool) answer {
	deploy.t.Helper()
	return deploy.send(http.MethodPut, "/api/v1/titles/"+titleID+"/watched", credential, map[string]any{"watched": watched})
}

func (deploy *rig) mustMarkWatched(credential, titleID string, watched bool) {
	deploy.t.Helper()
	got := deploy.markWatched(credential, titleID, watched)
	if got.status != http.StatusNoContent {
		deploy.t.Fatalf("markWatched(%s, %v): status %d, want 204: %s", titleID, watched, got.status, got.body)
	}
	if cc := got.header.Get("Cache-Control"); cc != "no-store" {
		deploy.t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if vary := got.header.Get("Vary"); vary != "Authorization, Cookie, Jellyscale-Page-Key" {
		deploy.t.Errorf("Vary = %q, want Authorization, Cookie, Jellyscale-Page-Key", vary)
	}
}

type filmStateAnswer struct {
	ID         string `json:"id"`
	Watched    *bool  `json:"watched"`
	PositionMs int64  `json:"positionMs"`
	LengthMs   *int64 `json:"lengthMs"`
}

func (deploy *rig) filmDetails(credential, titleID string) filmStateAnswer {
	deploy.t.Helper()
	var out filmStateAnswer
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+titleID, credential, nil), http.StatusOK, &out)
	return out
}

func (deploy *rig) filmListWatched(credential, filmID string) bool {
	deploy.t.Helper()
	var page struct {
		Films []struct {
			ID      string `json:"id"`
			Watched *bool  `json:"watched"`
		} `json:"films"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/films?limit=200", credential, nil), http.StatusOK, &page)
	for _, f := range page.Films {
		if f.ID == filmID {
			if f.Watched == nil {
				deploy.t.Fatalf("listFilms omitted watched for %s", filmID)
			}
			return *f.Watched
		}
	}
	deploy.t.Fatalf("film %s not found in listFilms", filmID)
	return false
}

type episodeStateAnswer struct {
	ID         string  `json:"id"`
	Name       *string `json:"name"`
	Watched    *bool   `json:"watched"`
	PositionMs int64   `json:"positionMs"`
	LengthMs   *int64  `json:"lengthMs"`
}

func (deploy *rig) episodeDetails(credential, titleID string) episodeStateAnswer {
	deploy.t.Helper()
	var out episodeStateAnswer
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+titleID, credential, nil), http.StatusOK, &out)
	return out
}

type showStateAnswer struct {
	ID      string `json:"id"`
	Seasons []struct {
		ID       string `json:"id"`
		Number   int    `json:"number"`
		Episodes []struct {
			ID      string  `json:"id"`
			Name    *string `json:"name"`
			Watched *bool   `json:"watched"`
		} `json:"episodes"`
	} `json:"seasons"`
	ContinueEpisode *struct {
		Episode struct {
			ID      string  `json:"id"`
			Name    *string `json:"name"`
			Watched *bool   `json:"watched"`
		} `json:"episode"`
		PositionMs int64  `json:"positionMs"`
		LengthMs   *int64 `json:"lengthMs"`
	} `json:"continueEpisode"`
}

func (deploy *rig) showDetails(credential, showID string) showStateAnswer {
	deploy.t.Helper()
	var out showStateAnswer
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+showID, credential, nil), http.StatusOK, &out)
	return out
}

func (deploy *rig) wantEpisodeWatched(what, credential, showID string, want map[string]bool) {
	deploy.t.Helper()
	details := deploy.showDetails(credential, showID)
	got := map[string]bool{}
	for _, s := range details.Seasons {
		for _, ep := range s.Episodes {
			if ep.Name == nil {
				continue
			}
			if ep.Watched == nil {
				deploy.t.Fatalf("%s: episode %s missing watched field", what, *ep.Name)
			}
			got[*ep.Name] = *ep.Watched
		}
	}
	for name, wantVal := range want {
		if got[name] != wantVal {
			deploy.t.Errorf("%s: episode %s watched = %v, want %v", what, name, got[name], wantVal)
		}
	}
}

func TestMarkWatchedFilmAcrossDevicesProfilesAndUpperCaseUUID(t *testing.T) {
	deploy := started(t, filmsNamed(t,
		"Amber Wharf (2008).mkv",
		"Brine Cove (2011).mkv",
	))
	deviceOne, deviceTwo := deploy.credential, deploy.signIn()
	otherPerson := deploy.signInSecondPerson()
	amberID := deploy.filmID("Amber Wharf")
	brineID := deploy.filmID("Brine Cove")

	// Pre-existing finish via playing reads watched: true, positionMs: 0, lengthMs > 0.
	deploy.stopAt(deviceOne, brineID, -1)
	if d := deploy.filmDetails(deviceOne, brineID); d.Watched == nil || !*d.Watched || d.PositionMs != 0 || d.LengthMs == nil || *d.LengthMs <= 0 {
		t.Fatalf("finished film details = %+v, want watched=true positionMs=0 lengthMs>0", d)
	}
	if !deploy.filmListWatched(deviceOne, brineID) {
		t.Errorf("listFilms reports finished film unwatched")
	}

	// Part-way film: watched=false, positionMs=2500.
	deploy.stopAt(deviceOne, amberID, 2500)
	deploy.stopAt(otherPerson, amberID, 3000)
	if d := deploy.filmDetails(deviceTwo, amberID); d.Watched == nil || *d.Watched || d.PositionMs != 2500 {
		t.Fatalf("part-way film details = %+v, want watched=false positionMs=2500", d)
	}
	if deploy.filmListWatched(deviceTwo, amberID) {
		t.Errorf("listFilms reports part-way film watched")
	}

	// Mark watched with an upper-case UUID; clears position and removes from Continue watching.
	deploy.mustMarkWatched(deviceOne, strings.ToUpper(amberID), true)
	deploy.mustMarkWatched(deviceOne, amberID, true) // idempotent

	for label, cred := range map[string]string{"device one": deviceOne, "device two": deviceTwo} {
		d := deploy.filmDetails(cred, amberID)
		if d.Watched == nil || !*d.Watched || d.PositionMs != 0 {
			t.Errorf("%s after mark watched: %+v, want watched=true positionMs=0", label, d)
		}
		if !deploy.filmListWatched(cred, amberID) {
			t.Errorf("%s listFilms after mark watched: got false, want true", label)
		}
	}
	deploy.wantContinuing("after mark watched", deviceOne)
	deploy.wantContinuing("other person unaffected", otherPerson, "Amber Wharf@3000")

	// Mark unwatched clears both watched and position, and never adds to Continue watching.
	deploy.mustMarkWatched(deviceOne, strings.ToUpper(amberID), false)
	deploy.mustMarkWatched(deviceOne, amberID, false) // idempotent
	if d := deploy.filmDetails(deviceTwo, amberID); d.Watched == nil || *d.Watched || d.PositionMs != 0 {
		t.Errorf("after mark unwatched: %+v, want watched=false positionMs=0", d)
	}
	if deploy.filmListWatched(deviceTwo, amberID) {
		t.Errorf("listFilms after mark unwatched: got true, want false")
	}
	deploy.wantContinuing("after mark unwatched", deviceOne)

	// Mark an unplayed film watched: never adds to Continue watching.
	deploy.mustMarkWatched(deviceOne, amberID, true)
	deploy.wantContinuing("unplayed film marked watched", deviceOne)

	// Refusals: unknown UUID -> title-not-found, malformed UUID -> invalid-request.
	wantRefused(t, "unknown uuid", deploy.markWatched(deviceOne, "11111111-2222-4333-8444-555555555555", true),
		http.StatusNotFound, "title-not-found", "reload")
	wantRefused(t, "malformed uuid", deploy.markWatched(deviceOne, "not-a-uuid", true),
		http.StatusBadRequest, "invalid-request", "update-app")
}

func TestGetTitleKeepsPlaceAndShowContinueEpisodeWhenRemovedFromContinueWatching(t *testing.T) {
	const showA = "North Pier (2019)/"
	const showB = "Kestrel Point (2020)/"
	deploy := started(t, filmsNamed(t,
		"Slate Creek (2004).mkv",
		showA+"Season 01/North Pier S01E01 - One.mkv",
		showA+"Season 01/North Pier S01E02 - Two.mkv",
		showB+"Season 01/Kestrel Point S01E01 - First.mkv",
		showB+"Season 01/Kestrel Point S01E02 - Second.mkv",
	))
	mine := deploy.credential
	filmID := deploy.filmID("Slate Creek")
	showAID := deploy.showIDOf("North Pier")
	epsA := deploy.episodeIDs("North Pier")
	showBID := deploy.showIDOf("Kestrel Point")
	epsB := deploy.episodeIDs("Kestrel Point")

	// Part-way film removed from Continue watching keeps its place on getTitle.
	deploy.stopAt(mine, filmID, 2500)
	deploy.removeContinuing(mine, filmID)
	deploy.wantContinuing("film removed", mine)
	if d := deploy.filmDetails(mine, filmID); d.PositionMs != 2500 || d.Watched == nil || *d.Watched {
		t.Errorf("removed film getTitle = %+v, want positionMs=2500 watched=false", d)
	}

	// Part-way episode removed from Continue watching keeps place and lengthMs on both episode and show getTitle.
	deploy.stopAt(mine, epsA["One"], 2000)
	deploy.removeContinuing(mine, showAID)
	if ep := deploy.episodeDetails(mine, epsA["One"]); ep.PositionMs != 2000 || ep.Watched == nil || *ep.Watched || ep.LengthMs == nil || *ep.LengthMs <= 0 {
		t.Errorf("removed episode getTitle = %+v, want positionMs=2000 watched=false lengthMs>0", ep)
	}
	shA := deploy.showDetails(mine, showAID)
	if shA.ContinueEpisode == nil || shA.ContinueEpisode.Episode.ID != epsA["One"] ||
		shA.ContinueEpisode.PositionMs != 2000 || shA.ContinueEpisode.LengthMs == nil {
		t.Errorf("removed part-way show continueEpisode = %+v, want One@2000 with lengthMs", shA.ContinueEpisode)
	}

	// Finished episode 1, show removed from Continue watching: show getTitle still points to episode 2.
	deploy.stopAt(mine, epsB["First"], -1)
	deploy.removeContinuing(mine, showBID)
	deploy.wantContinuing("all removed", mine)
	if ep := deploy.episodeDetails(mine, epsB["First"]); ep.PositionMs != 0 || ep.Watched == nil || !*ep.Watched {
		t.Errorf("finished episode getTitle = %+v, want positionMs=0 watched=true", ep)
	}
	shB := deploy.showDetails(mine, showBID)
	if shB.ContinueEpisode == nil || shB.ContinueEpisode.Episode.ID != epsB["Second"] ||
		shB.ContinueEpisode.PositionMs != 0 || shB.ContinueEpisode.LengthMs == nil {
		t.Errorf("removed next-episode show continueEpisode = %+v, want Second@0 with lengthMs", shB.ContinueEpisode)
	}
}

func TestMarkWatchedShowSeasonAndSpecialRules(t *testing.T) {
	const show = "Cedar Crossing (2017)/"
	deploy := started(t, filmsNamed(t,
		show+"Season 01/Cedar Crossing S01E01 - One.mkv",
		show+"Season 01/Cedar Crossing S01E02 - Two.mkv",
		show+"Season 02/Cedar Crossing S02E01 - Three.mkv",
		show+"Specials/Cedar Crossing S00E01 - Spec.mkv",
	))
	mine := deploy.credential
	showID := deploy.showIDOf("Cedar Crossing")
	eps := deploy.episodeIDs("Cedar Crossing")
	details := deploy.showDetails(mine, showID)
	seasonIDs := map[int]string{}
	for _, s := range details.Seasons {
		seasonIDs[s.Number] = s.ID
	}

	// Whole show watched: marks regular episodes only, never specials, never adds to CW.
	deploy.mustMarkWatched(mine, showID, true)
	deploy.wantEpisodeWatched("whole show watched", mine, showID, map[string]bool{
		"One": true, "Two": true, "Three": true, "Spec": false,
	})
	deploy.wantContinuing("show marked watched never adds", mine)
	if sd := deploy.showDetails(mine, showID); sd.ContinueEpisode != nil {
		t.Errorf("show marked watched continueEpisode = %+v, want nil", sd.ContinueEpisode)
	}

	// Part-way special is unaffected by whole-show unmark.
	deploy.stopAt(mine, eps["Spec"], 1800)
	deploy.mustMarkWatched(mine, showID, false)
	deploy.wantEpisodeWatched("whole show unwatched", mine, showID, map[string]bool{
		"One": false, "Two": false, "Three": false, "Spec": false,
	})
	deploy.wantContinuing("special survives show unmark", mine, "Cedar Crossing: Spec@1800")

	// Marking Season 1 marks only Season 1's episodes.
	deploy.mustMarkWatched(mine, seasonIDs[1], true)
	deploy.wantEpisodeWatched("season 1 watched", mine, showID, map[string]bool{
		"One": true, "Two": true, "Three": false, "Spec": false,
	})

	// Naming Season 0 (specials) leaves specials untouched, matching show scope.
	deploy.mustMarkWatched(mine, seasonIDs[0], true)
	deploy.wantEpisodeWatched("specials season ignored", mine, showID, map[string]bool{
		"One": true, "Two": true, "Three": false, "Spec": false,
	})
	deploy.wantContinuing("special untouched by season 0 mark", mine, "Cedar Crossing: Spec@1800")

	// Marking an individual special episode directly marks it and clears its part-way position.
	deploy.mustMarkWatched(mine, eps["Spec"], true)
	deploy.wantEpisodeWatched("individual special watched", mine, showID, map[string]bool{
		"One": true, "Two": true, "Three": false, "Spec": true,
	})
	deploy.wantContinuing("special cleared", mine)
	if sp := deploy.episodeDetails(mine, eps["Spec"]); sp.PositionMs != 0 || sp.Watched == nil || !*sp.Watched {
		t.Errorf("special details = %+v, want watched=true positionMs=0", sp)
	}
}

func TestMarkWatchedContinueWatchingTransitions(t *testing.T) {
	const showA = "Larkspur Bay (2018)/"
	const showB = "Ochre Sound (2019)/"
	const showC = "Gale Harbor (2020)/"
	deploy := started(t, filmsNamed(t,
		showA+"Season 01/Larkspur Bay S01E01 - First.mkv",
		showA+"Season 01/Larkspur Bay S01E02 - Second.mkv",
		showA+"Season 01/Larkspur Bay S01E03 - Third.mkv",
		showA+"Season 01/Larkspur Bay S01E04 - Fourth.mkv",
		showB+"Season 01/Ochre Sound S01E01 - Alpha.mkv",
		showB+"Season 01/Ochre Sound S01E02 - Beta.mkv",
		showB+"Season 01/Ochre Sound S01E03 - Gamma.mkv",
		showB+"Season 01/Ochre Sound S01E04 - Delta.mkv",
		showC+"Season 01/Gale Harbor S01E01 - One.mkv",
		showC+"Season 01/Gale Harbor S01E02 - Two.mkv",
		showC+"Season 01/Gale Harbor S01E03 - Three.mkv",
	))
	mine := deploy.credential
	showAID := deploy.showIDOf("Larkspur Bay")
	epsA := deploy.episodeIDs("Larkspur Bay")
	showBID := deploy.showIDOf("Ochre Sound")
	epsB := deploy.episodeIDs("Ochre Sound")
	epsC := deploy.episodeIDs("Gale Harbor")
	showCID := deploy.showIDOf("Gale Harbor")

	// Show A: finish First -> CW is Second. Mark Third watched -> CW stays Second.
	deploy.stopAt(mine, epsA["First"], -1)
	deploy.wantContinuing("after finishing First", mine, "Larkspur Bay: Second@0")
	deploy.mustMarkWatched(mine, epsA["Third"], true)
	deploy.wantContinuing("marking non-named Third keeps Second", mine, "Larkspur Bay: Second@0")

	// Playing keeps deriving next episode as before: finishing Second offers already-marked Third.
	deploy.stopAt(mine, epsA["Second"], -1)
	deploy.wantContinuing("finishing Second still offers marked Third", mine, "Larkspur Bay: Third@0")

	// Unmarking non-last finished episode (First) leaves CW at Third.
	deploy.mustMarkWatched(mine, epsA["First"], false)
	deploy.wantContinuing("unmarking non-last First keeps Third", mine, "Larkspur Bay: Third@0")

	// Unmarking the last finished episode (Second) moves CW back to Second unstarted.
	deploy.mustMarkWatched(mine, epsA["Second"], false)
	deploy.wantContinuing("unmarking last finished Second moves back to Second", mine, "Larkspur Bay: Second@0")

	// Marking Second watched (now covered) advances to first later unwatched regular episode (Fourth, skipping Third).
	deploy.mustMarkWatched(mine, epsA["Second"], true)
	deploy.wantContinuing("marking covered Second skips watched Third to Fourth", mine, "Larkspur Bay: Fourth@0")

	// Marking Fourth watched with no later unwatched episode removes the show from CW.
	deploy.mustMarkWatched(mine, epsA["Fourth"], true)
	deploy.wantContinuing("all watched removes show A", mine)
	if sd := deploy.showDetails(mine, showAID); sd.ContinueEpisode != nil {
		t.Errorf("show A continueEpisode = %+v, want nil", sd.ContinueEpisode)
	}

	// Show B: mark Gamma watched, finish Alpha (CW=Beta), mark Beta watched -> skips Gamma to Delta.
	deploy.mustMarkWatched(mine, epsB["Gamma"], true)
	deploy.stopAt(mine, epsB["Alpha"], -1)
	deploy.wantContinuing("show B after Alpha", mine, "Ochre Sound: Beta@0")
	deploy.mustMarkWatched(mine, epsB["Beta"], true)
	deploy.wantContinuing("show B skips Gamma to Delta", mine, "Ochre Sound: Delta@0")

	// Unmarking whole show B removes it from CW and clears continueEpisode.
	deploy.mustMarkWatched(mine, showBID, false)
	deploy.wantContinuing("show B unmarked whole show", mine)
	if sd := deploy.showDetails(mine, showBID); sd.ContinueEpisode != nil {
		t.Errorf("show B continueEpisode after whole-show unmark = %+v, want nil", sd.ContinueEpisode)
	}

	// Show C: finish One, start Two part-way -> CW is Two@2000. Mark Two watched -> advances to Three@0.
	deploy.stopAt(mine, epsC["One"], -1)
	deploy.stopAt(mine, epsC["Two"], 2000)
	deploy.wantContinuing("show C part-way Two", mine, "Gale Harbor: Two@2000")
	deploy.mustMarkWatched(mine, epsC["Two"], true)
	deploy.wantContinuing("show C marking part-way Two watched advances to Three", mine, "Gale Harbor: Three@0")

	// Stop Three part-way, then unmark Three -> leaves CW, while continueEpisode still names Three@0.
	deploy.stopAt(mine, epsC["Three"], 2000)
	deploy.wantContinuing("show C part-way Three", mine, "Gale Harbor: Three@2000")
	deploy.mustMarkWatched(mine, epsC["Three"], false)
	deploy.wantContinuing("unmarking part-way Three removes show C", mine)
	if ep := deploy.episodeDetails(mine, epsC["Three"]); ep.PositionMs != 0 || ep.Watched == nil || *ep.Watched {
		t.Errorf("Three after unmark = %+v, want positionMs=0 watched=false", ep)
	}
	if sd := deploy.showDetails(mine, showCID); sd.ContinueEpisode == nil ||
		sd.ContinueEpisode.Episode.ID != epsC["Three"] || sd.ContinueEpisode.PositionMs != 0 {
		t.Errorf("show C continueEpisode after unmarking part-way Three = %+v, want Three@0", sd.ContinueEpisode)
	}
}

func TestMarkWatchedUnmarkNeverAddsAndUndoLeavesEntry(t *testing.T) {
	const (
		showA = "Fennel Point (2018)/"
		showB = "Hazel Run (2019)/"
		showC = "Myrtle Quay (2020)/"
		showD = "Sorrel Bank (2021)/"
		showE = "Juniper Reach (2022)/"
		showF = "Birch Reach (2023)/"
	)
	deploy := started(t, filmsNamed(t,
		showA+"Season 01/Fennel Point S01E01 - Alpha.mkv",
		showA+"Season 01/Fennel Point S01E02 - Beta.mkv",
		showB+"Season 01/Hazel Run S01E01 - Alpha.mkv",
		showB+"Season 01/Hazel Run S01E02 - Beta.mkv",
		showC+"Season 01/Myrtle Quay S01E01 - Alpha.mkv",
		showC+"Season 01/Myrtle Quay S01E02 - Beta.mkv",
		showD+"Season 01/Sorrel Bank S01E01 - Alpha.mkv",
		showD+"Season 01/Sorrel Bank S01E02 - Beta.mkv",
		showD+"Season 01/Sorrel Bank S01E03 - Gamma.mkv",
		showE+"Season 01/Juniper Reach S01E01 - Alpha.mkv",
		showE+"Season 01/Juniper Reach S01E02 - Beta.mkv",
		showE+"Season 01/Juniper Reach S01E03 - Gamma.mkv",
		showE+"Season 01/Juniper Reach S01E04 - Delta.mkv",
		showE+"Season 01/Juniper Reach S01E05 - Epsilon.mkv",
		showF+"Season 01/Birch Reach S01E01 - Alpha.mkv",
		showF+"Season 01/Birch Reach S01E02 - Beta.mkv",
		showF+"Season 01/Birch Reach S01E03 - Gamma.mkv",
	))
	mine := deploy.credential
	seasonID := func(showName string) string {
		sd := deploy.showDetails(mine, deploy.showIDOf(showName))
		return sd.Seasons[0].ID
	}

	// Caught-up show: unmarking last episode must not add it back to CW.
	epsA := deploy.episodeIDs("Fennel Point")
	deploy.stopAt(mine, epsA["Alpha"], -1)
	deploy.stopAt(mine, epsA["Beta"], -1)
	deploy.wantContinuing("caught-up show A", mine)
	deploy.mustMarkWatched(mine, epsA["Beta"], false)
	deploy.wantContinuing("unmark last of caught-up show A", mine)

	// Caught-up show: unmarking whole season must not add it back to CW.
	epsB := deploy.episodeIDs("Hazel Run")
	deploy.stopAt(mine, epsB["Alpha"], -1)
	deploy.stopAt(mine, epsB["Beta"], -1)
	deploy.mustMarkWatched(mine, seasonID("Hazel Run"), false)
	deploy.wantContinuing("unmark season of caught-up show B", mine)

	// Finish Alpha, mark season watched (leaves CW), unmark season -> stays out of CW.
	epsC := deploy.episodeIDs("Myrtle Quay")
	deploy.stopAt(mine, epsC["Alpha"], -1)
	deploy.mustMarkWatched(mine, seasonID("Myrtle Quay"), true)
	deploy.wantContinuing("show C after marking season watched", mine)
	deploy.mustMarkWatched(mine, seasonID("Myrtle Quay"), false)
	deploy.wantContinuing("show C after unmarking season", mine)

	// Finish Alpha, mark Beta and Gamma watched (leaves CW), unmark Gamma -> stays out of CW.
	epsD := deploy.episodeIDs("Sorrel Bank")
	deploy.stopAt(mine, epsD["Alpha"], -1)
	deploy.mustMarkWatched(mine, epsD["Beta"], true)
	deploy.mustMarkWatched(mine, epsD["Gamma"], true)
	deploy.wantContinuing("show D after marking rest watched", mine)
	deploy.mustMarkWatched(mine, epsD["Gamma"], false)
	deploy.wantContinuing("show D after unmarking Gamma", mine)

	// Finish Alpha, mark Gamma and Delta, then Beta (advances to Epsilon). Unmarking Gamma leaves Epsilon.
	epsE := deploy.episodeIDs("Juniper Reach")
	deploy.stopAt(mine, epsE["Alpha"], -1)
	deploy.mustMarkWatched(mine, epsE["Gamma"], true)
	deploy.mustMarkWatched(mine, epsE["Delta"], true)
	deploy.mustMarkWatched(mine, epsE["Beta"], true)
	deploy.wantContinuing("show E advanced to Epsilon", mine, "Juniper Reach: Epsilon@0")
	deploy.mustMarkWatched(mine, epsE["Gamma"], false)
	deploy.wantContinuing("show E after unmarking skipped Gamma", mine, "Juniper Reach: Epsilon@0")

	// Undo after marking part-way Beta watched (CW=Gamma) recomputes from remaining
	// watched episodes: with Alpha finished, moves back to Beta@0.
	epsF := deploy.episodeIDs("Birch Reach")
	showFID := deploy.showIDOf("Birch Reach")
	deploy.stopAt(mine, epsF["Alpha"], -1)
	deploy.stopAt(mine, epsF["Beta"], 2000)
	deploy.mustMarkWatched(mine, epsF["Beta"], true)
	deploy.wantContinuing("show F advanced to Gamma", mine, "Birch Reach: Gamma@0", "Juniper Reach: Epsilon@0")
	deploy.mustMarkWatched(mine, epsF["Beta"], false)
	deploy.wantContinuing("show F undo moves back to Beta@0", mine, "Birch Reach: Beta@0", "Juniper Reach: Epsilon@0")
	if sd := deploy.showDetails(mine, showFID); sd.ContinueEpisode == nil ||
		sd.ContinueEpisode.Episode.ID != epsF["Beta"] || sd.ContinueEpisode.PositionMs != 0 {
		t.Errorf("show F continueEpisode after undo = %+v, want Beta@0", sd.ContinueEpisode)
	}
}

func TestMarkWatchedEdgeTransitions(t *testing.T) {
	const (
		showOnlyMark       = "Cairn Cove (2018)/"
		showCaughtUp       = "Dune Sound (2019)/"
		showClearedA       = "Ember Bay (2020)/"
		showClearedB       = "Frost Quay (2021)/"
		showClearedC       = "Grove Reach (2022)/"
		showUnmarkAll      = "Hearth Run (2023)/"
		showMissing        = "Iron Point (2024)/"
		showUndoNone       = "Jetty Bend (2025)/"
		showUnmarkCaughtMk = "Kestrel Bay (2017)/"
		showUnmarkCaughtPl = "Lantern Sound (2016)/"
		showRemarkCaught   = "Marsh Point (2015)/"
		showUnrelated      = "Narrows Bend (2014)/"
	)
	// 6s clip so 2000ms stops are strictly part-way (well below the 95% finish threshold).
	clipData := made(t, ".mkv", "-f", "lavfi", "-i", "color=c=red:size=320x180:rate=24:duration=6",
		"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-disposition:a:0", "default")
	deploy := started(t, map[string][]byte{
		showOnlyMark + "Season 01/Cairn Cove S01E01 - One.mkv":          clipData,
		showOnlyMark + "Season 01/Cairn Cove S01E02 - Two.mkv":          clipData,
		showCaughtUp + "Season 01/Dune Sound S01E01 - One.mkv":          clipData,
		showCaughtUp + "Season 01/Dune Sound S01E02 - Two.mkv":          clipData,
		showClearedA + "Season 01/Ember Bay S01E01 - Alpha.mkv":         clipData,
		showClearedA + "Season 01/Ember Bay S01E02 - Beta.mkv":          clipData,
		showClearedB + "Season 01/Frost Quay S01E01 - Alpha.mkv":        clipData,
		showClearedB + "Season 01/Frost Quay S01E02 - Beta.mkv":         clipData,
		showClearedC + "Season 01/Grove Reach S01E01 - Alpha.mkv":       clipData,
		showClearedC + "Season 01/Grove Reach S01E02 - Beta.mkv":        clipData,
		showUnmarkAll + "Season 01/Hearth Run S01E01 - One.mkv":         clipData,
		showUnmarkAll + "Season 01/Hearth Run S01E02 - Two.mkv":         clipData,
		showMissing + "Season 01/Iron Point S01E01 - One.mkv":           clipData,
		showMissing + "Season 01/Iron Point S01E02 - Two.mkv":           clipData,
		showMissing + "Season 01/Iron Point S01E03 - Three.mkv":         clipData,
		showMissing + "Season 01/Iron Point S01E04 - Four.mkv":          clipData,
		showMissing + "Season 01/Iron Point S01E05 - Five.mkv":          clipData,
		showUndoNone + "Season 01/Jetty Bend S01E01 - One.mkv":          clipData,
		showUndoNone + "Season 01/Jetty Bend S01E02 - Two.mkv":          clipData,
		showUndoNone + "Season 01/Jetty Bend S01E03 - Three.mkv":        clipData,
		showUnmarkCaughtMk + "Season 01/Kestrel Bay S01E01 - One.mkv":   clipData,
		showUnmarkCaughtMk + "Season 01/Kestrel Bay S01E02 - Two.mkv":   clipData,
		showUnmarkCaughtPl + "Season 01/Lantern Sound S01E01 - One.mkv": clipData,
		showUnmarkCaughtPl + "Season 01/Lantern Sound S01E02 - Two.mkv": clipData,
		showRemarkCaught + "Season 01/Marsh Point S01E01 - One.mkv":     clipData,
		showRemarkCaught + "Season 01/Marsh Point S01E02 - Two.mkv":     clipData,
		showUnrelated + "Season 01/Narrows Bend S01E01 - One.mkv":       clipData,
		showUnrelated + "Season 01/Narrows Bend S01E02 - Two.mkv":       clipData,
		showUnrelated + "Season 01/Narrows Bend S01E03 - Three.mkv":     clipData,
		showUnrelated + "Season 01/Narrows Bend S01E04 - Four.mkv":      clipData,
		showUnrelated + "Season 01/Narrows Bend S01E05 - Five.mkv":      clipData,
	})
	mine := deploy.credential

	// A profile with zero places rows that only marks One watched still gets
	// continueEpisode = Two@0 while Continue watching stays empty.
	onlyMarkID := deploy.showIDOf("Cairn Cove")
	onlyMarkEps := deploy.episodeIDs("Cairn Cove")
	deploy.mustMarkWatched(mine, onlyMarkEps["One"], true)
	deploy.wantContinuing("profile with only a mark stays out of CW", mine)
	if sd := deploy.showDetails(mine, onlyMarkID); sd.ContinueEpisode == nil ||
		sd.ContinueEpisode.Episode.ID != onlyMarkEps["Two"] || sd.ContinueEpisode.PositionMs != 0 {
		t.Errorf("mark-only continueEpisode = %+v, want Two@0", sd.ContinueEpisode)
	}

	// Show caught up by marking returns once a new episode arrives.
	caughtEps := deploy.episodeIDs("Dune Sound")
	deploy.stopAt(mine, caughtEps["One"], -1)
	deploy.mustMarkWatched(mine, caughtEps["Two"], true)
	deploy.wantContinuing("caught up by marking", mine)

	// Caught up by playing, mark whole show unwatched, new episode arrives -> stays empty.
	unmarkAllID := deploy.showIDOf("Hearth Run")
	unmarkAllEps := deploy.episodeIDs("Hearth Run")
	deploy.stopAt(mine, unmarkAllEps["One"], -1)
	deploy.stopAt(mine, unmarkAllEps["Two"], -1)
	deploy.mustMarkWatched(mine, unmarkAllID, false)

	// Caught up by marking, then unmark Two -> new episode Three must not skip unwatched Two.
	unmarkCaughtMkEps := deploy.episodeIDs("Kestrel Bay")
	deploy.stopAt(mine, unmarkCaughtMkEps["One"], -1)
	deploy.mustMarkWatched(mine, unmarkCaughtMkEps["Two"], true)
	deploy.mustMarkWatched(mine, unmarkCaughtMkEps["Two"], false)

	// Caught up by playing, then unmark Two -> new episode Three must not skip unwatched Two.
	unmarkCaughtPlEps := deploy.episodeIDs("Lantern Sound")
	deploy.stopAt(mine, unmarkCaughtPlEps["One"], -1)
	deploy.stopAt(mine, unmarkCaughtPlEps["Two"], -1)
	deploy.mustMarkWatched(mine, unmarkCaughtPlEps["Two"], false)

	// Caught up by marking, unmark Two, then re-mark Two watched -> returns once Three arrives.
	remarkCaughtEps := deploy.episodeIDs("Marsh Point")
	deploy.stopAt(mine, remarkCaughtEps["One"], -1)
	deploy.mustMarkWatched(mine, remarkCaughtEps["Two"], true)
	deploy.mustMarkWatched(mine, remarkCaughtEps["Two"], false)
	deploy.mustMarkWatched(mine, remarkCaughtEps["Two"], true)

	// Stop Alpha at 2s, remove show from CW, mark Alpha watched -> continueEpisode must not carry Alpha@2000.
	clearedAID := deploy.showIDOf("Ember Bay")
	clearedAEps := deploy.episodeIDs("Ember Bay")
	deploy.stopAt(mine, clearedAEps["Alpha"], 2000)
	deploy.removeContinuing(mine, clearedAID)
	deploy.mustMarkWatched(mine, clearedAEps["Alpha"], true)
	if sd := deploy.showDetails(mine, clearedAID); sd.ContinueEpisode == nil ||
		sd.ContinueEpisode.Episode.ID != clearedAEps["Beta"] || sd.ContinueEpisode.PositionMs != 0 {
		t.Errorf("removed-then-watched continueEpisode = %+v, want Beta@0", sd.ContinueEpisode)
	}

	// Alpha and Beta part-way, mark Alpha watched, rewind Beta to 0 -> CW must not resurface Alpha@2000.
	clearedBEps := deploy.episodeIDs("Frost Quay")
	deploy.stopAt(mine, clearedBEps["Alpha"], 2000)
	var betaB startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": clearedBEps["Beta"], "startMs": 0, "device": phone()}), http.StatusCreated, &betaB)
	deploy.reached(mine, betaB.ID, betaB.FileStartMs+2000)
	deploy.mustMarkWatched(mine, clearedBEps["Alpha"], true)
	deploy.reached(mine, betaB.ID, betaB.FileStartMs)
	deploy.end(mine, betaB.ID)
	deploy.wantContinuing("rewind Beta must not resurface watched Alpha@2000", mine)

	// Same with Alpha marked unwatched -> CW must not resurface Alpha@2000.
	clearedCEps := deploy.episodeIDs("Grove Reach")
	deploy.stopAt(mine, clearedCEps["Alpha"], 2000)
	var betaC startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": clearedCEps["Beta"], "startMs": 0, "device": phone()}), http.StatusCreated, &betaC)
	deploy.reached(mine, betaC.ID, betaC.FileStartMs+2000)
	deploy.mustMarkWatched(mine, clearedCEps["Alpha"], false)
	deploy.reached(mine, betaC.ID, betaC.FileStartMs)
	deploy.end(mine, betaC.ID)
	deploy.wantContinuing("rewind Beta must not resurface unmarked Alpha@2000", mine)

	// Mark-written CW entry whose episode loses its file skips already-watched Four and offers Five@0.
	missingEps := deploy.episodeIDs("Iron Point")
	deploy.stopAt(mine, missingEps["One"], -1)
	deploy.mustMarkWatched(mine, missingEps["Four"], true)
	deploy.mustMarkWatched(mine, missingEps["Two"], true)
	deploy.wantContinuing("before removing Three", mine, "Iron Point: Three@0")
	threePath := filepath.Join(deploy.films, showMissing, "Season 01", "Iron Point S01E03 - Three.mkv")
	if err := os.Remove(threePath); err != nil {
		t.Fatal(err)
	}
	// Add new episodes for caught-up and unmarked-after-caught-up shows, placing
	// Marsh Point in a second scan so arrival order is strictly deterministic.
	for _, path := range []string{
		filepath.Join(deploy.films, showCaughtUp, "Season 01", "Dune Sound S01E03 - Three.mkv"),
		filepath.Join(deploy.films, showUnmarkAll, "Season 01", "Hearth Run S01E03 - Three.mkv"),
		filepath.Join(deploy.films, showUnmarkCaughtMk, "Season 01", "Kestrel Bay S01E03 - Three.mkv"),
		filepath.Join(deploy.films, showUnmarkCaughtPl, "Season 01", "Lantern Sound S01E03 - Three.mkv"),
	} {
		if err := os.WriteFile(path, clipData, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	deploy.scan()
	if err := os.WriteFile(filepath.Join(deploy.films, showRemarkCaught, "Season 01", "Marsh Point S01E03 - Three.mkv"), clipData, 0o600); err != nil {
		t.Fatal(err)
	}
	deploy.scan()
	deploy.wantContinuing("after scan for new episodes and lost file", mine,
		"Marsh Point: Three@0", "Dune Sound: Three@0", "Iron Point: Five@0")

	// Unmark with no earlier finished episode: stop Two part-way, mark Two watched, unmark Two -> leaves CW and continueEpisode=nil.
	undoID := deploy.showIDOf("Jetty Bend")
	undoEps := deploy.episodeIDs("Jetty Bend")
	deploy.stopAt(mine, undoEps["Two"], 2000)
	deploy.mustMarkWatched(mine, undoEps["Two"], true)
	deploy.wantContinuing("after marking Two watched", mine, "Jetty Bend: Three@0", "Marsh Point: Three@0", "Dune Sound: Three@0", "Iron Point: Five@0")
	deploy.mustMarkWatched(mine, undoEps["Two"], false)
	deploy.wantContinuing("after unmarking Two with nothing else watched", mine, "Marsh Point: Three@0", "Dune Sound: Three@0", "Iron Point: Five@0")
	if sd := deploy.showDetails(mine, undoID); sd.ContinueEpisode != nil {
		t.Errorf("continueEpisode after unmarking Two = %+v, want nil", sd.ContinueEpisode)
	}

	// Unmarking unrelated episodes (Four or One) while entry is Three following Two (with Five watched)
	// leaves the entry at Three@0; unmarking Two moves it back to Two@0.
	unrelatedEps := deploy.episodeIDs("Narrows Bend")
	deploy.stopAt(mine, unrelatedEps["One"], -1)
	deploy.mustMarkWatched(mine, unrelatedEps["Five"], true)
	deploy.mustMarkWatched(mine, unrelatedEps["Two"], true)
	deploy.wantContinuing("unrelated setup at Three", mine, "Narrows Bend: Three@0", "Marsh Point: Three@0", "Dune Sound: Three@0", "Iron Point: Five@0")
	deploy.mustMarkWatched(mine, unrelatedEps["Four"], false)
	deploy.wantContinuing("after unmarking unrelated Four", mine, "Narrows Bend: Three@0", "Marsh Point: Three@0", "Dune Sound: Three@0", "Iron Point: Five@0")
	deploy.mustMarkWatched(mine, unrelatedEps["One"], false)
	deploy.wantContinuing("after unmarking unrelated One", mine, "Narrows Bend: Three@0", "Marsh Point: Three@0", "Dune Sound: Three@0", "Iron Point: Five@0")
	deploy.mustMarkWatched(mine, unrelatedEps["Two"], false)
	deploy.wantContinuing("after unmarking followed Two", mine, "Narrows Bend: Two@0", "Marsh Point: Three@0", "Dune Sound: Three@0", "Iron Point: Five@0")
}

func TestLateFinishOnNeverMovedUnmarkedEpisodeStaysEmpty(t *testing.T) {
	const show = "Kelp Point (2020)/"
	deploy := started(t, filmsNamed(t,
		show+"Season 01/Kelp Point S01E01 - One.mkv",
		show+"Season 01/Kelp Point S01E02 - Two.mkv",
	))
	mine := deploy.credential
	showID := deploy.showIDOf("Kelp Point")
	eps := deploy.episodeIDs("Kelp Point")

	// Play One without moving, end it, mark it unwatched, then deliver a late
	// finishing report carrying its moved_at. Removing the mark check in
	// place.Record writes a finish row and fails this test.
	var neverMoved startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": eps["One"], "startMs": 0, "device": phone()}), http.StatusCreated, &neverMoved)
	deploy.end(mine, neverMoved.ID)

	var profileID string
	var movedAt time.Time
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(t.Context())
	if err := conn.QueryRow(t.Context(), `SELECT profile_id::text, moved_at FROM playbacks WHERE id = $1::uuid`, neverMoved.ID).Scan(&profileID, &movedAt); err != nil {
		t.Fatal(err)
	}
	deploy.mustMarkWatched(mine, eps["One"], false)
	if got := deploy.report(mine, neverMoved.ID, neverMoved.FileStartMs+neverMoved.LengthMs); got.status != http.StatusGone {
		t.Fatalf("late finish HTTP status = %d, want 410: %s", got.status, got.body)
	}
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := place.Record(t.Context(), tx, place.Move{
		ProfileID:  profileID,
		TitleID:    eps["One"],
		PositionMs: neverMoved.LengthMs,
		LengthMs:   neverMoved.LengthMs,
		At:         movedAt,
	}); err != nil {
		tx.Rollback(t.Context()) //nolint:errcheck
		t.Fatalf("place.Record late finish: %v", err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	deploy.wantContinuing("after late finish on never-moved unmarked episode", mine)
	if sd := deploy.showDetails(mine, showID); sd.ContinueEpisode != nil {
		t.Errorf("continueEpisode = %+v, want nil", sd.ContinueEpisode)
	}
}

func TestLateEndedReportCannotOverwriteMarkWhileOpenPlaybackCan(t *testing.T) {
	const show = "Alder Reach (2015)/"
	deploy := started(t, filmsNamed(t,
		"Harbor End (2004).mkv",
		"Salt Point (2006).mkv",
		"Tide Line (2009).mkv",
		show+"Season 01/Alder Reach S01E01 - Anchor.mkv",
		show+"Season 01/Alder Reach S01E02 - Beacon.mkv",
	))
	mine := deploy.credential
	harborID := deploy.filmID("Harbor End")
	saltID := deploy.filmID("Salt Point")
	tideID := deploy.filmID("Tide Line")
	eps := deploy.episodeIDs("Alder Reach")

	// 1. Ended playback + late report cannot overwrite a watched mark.
	var ended startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": harborID, "startMs": 0, "device": phone()}), http.StatusCreated, &ended)
	deploy.reached(mine, ended.ID, ended.FileStartMs+2000)
	deploy.end(mine, ended.ID)
	deploy.mustMarkWatched(mine, harborID, true)
	// Send late part-way report after playback ended.
	if got := deploy.report(mine, ended.ID, ended.FileStartMs+4000); got.status != http.StatusGone {
		t.Fatalf("late report status = %d, want 410: %s", got.status, got.body)
	}
	if d := deploy.filmDetails(mine, harborID); d.Watched == nil || !*d.Watched || d.PositionMs != 0 {
		t.Errorf("after late part-way report on ended playback: %+v, want watched=true positionMs=0", d)
	}
	deploy.wantContinuing("after late report on watched film", mine)

	// 2. Ended playback + late near-end finish report cannot overwrite an unwatched mark,
	// both over HTTP and directly inside place.Record carrying the ended playback's moved_at.
	var endedFinish startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": saltID, "startMs": 0, "device": phone()}), http.StatusCreated, &endedFinish)
	deploy.reached(mine, endedFinish.ID, endedFinish.FileStartMs+1500)
	deploy.end(mine, endedFinish.ID)
	var profileID string
	var oldMovedAt time.Time
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(t.Context())
	if err := conn.QueryRow(t.Context(), `SELECT profile_id::text, moved_at FROM playbacks WHERE id = $1::uuid`, endedFinish.ID).Scan(&profileID, &oldMovedAt); err != nil {
		t.Fatal(err)
	}
	deploy.mustMarkWatched(mine, saltID, false)
	if got := deploy.report(mine, endedFinish.ID, endedFinish.FileStartMs+endedFinish.LengthMs); got.status != http.StatusGone {
		t.Fatalf("late finish report status = %d, want 410: %s", got.status, got.body)
	}
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := place.Record(t.Context(), tx, place.Move{
		ProfileID:  profileID,
		TitleID:    strings.ToUpper(saltID),
		PositionMs: endedFinish.LengthMs,
		LengthMs:   endedFinish.LengthMs,
		At:         oldMovedAt,
	}); err != nil {
		tx.Rollback(t.Context()) //nolint:errcheck
		t.Fatalf("place.Record late finish: %v", err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := deploy.filmDetails(mine, saltID); d.Watched == nil || *d.Watched || d.PositionMs != 0 {
		t.Errorf("after late finish report on ended playback: %+v, want watched=false positionMs=0", d)
	}

	// 2b. Late finishing report on an unmarked show episode (both via place.Record
	// and simulating an older pod writing directly to places) must not revive the show in CW.
	var endedEp startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": eps["Anchor"], "startMs": 0, "device": phone()}), http.StatusCreated, &endedEp)
	deploy.reached(mine, endedEp.ID, endedEp.FileStartMs+1500)
	deploy.end(mine, endedEp.ID)
	var epMovedAt time.Time
	if err := conn.QueryRow(t.Context(), `SELECT moved_at FROM playbacks WHERE id = $1::uuid`, endedEp.ID).Scan(&epMovedAt); err != nil {
		t.Fatal(err)
	}
	deploy.mustMarkWatched(mine, eps["Anchor"], false)
	deploy.wantContinuing("after unmarking show episode", mine)
	epTx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := place.Record(t.Context(), epTx, place.Move{
		ProfileID:  profileID,
		TitleID:    eps["Anchor"],
		PositionMs: endedEp.LengthMs,
		LengthMs:   endedEp.LengthMs,
		At:         epMovedAt,
	}); err != nil {
		epTx.Rollback(t.Context()) //nolint:errcheck
		t.Fatalf("place.Record late episode finish: %v", err)
	}
	if err := epTx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	deploy.wantContinuing("after late episode finish via place.Record", mine)
	if _, err := conn.Exec(t.Context(), `UPDATE places SET position_ms = 0, played_at = moved_at
		WHERE profile_id = $1::uuid AND title_id = $2::uuid`, profileID, eps["Anchor"]); err != nil {
		t.Fatal(err)
	}
	deploy.wantContinuing("after simulated old-pod finish write on unmarked episode", mine)

	// 3. Still-open playback that keeps playing updates position while keeping watched=true
	// until explicitly marked unwatched.
	var open startedAt
	deploy.decode(deploy.play(mine, map[string]any{"titleId": tideID, "startMs": 0, "device": phone()}), http.StatusCreated, &open)
	deploy.reached(mine, open.ID, open.FileStartMs+1500)
	deploy.mustMarkWatched(mine, tideID, true)
	// Keep playing on the open playback.
	deploy.reached(mine, open.ID, open.FileStartMs+4000)
	if d := deploy.filmDetails(mine, tideID); d.PositionMs != 4000 || d.Watched == nil || !*d.Watched {
		t.Errorf("after open playback kept playing over watched mark: %+v, want positionMs=4000 watched=true", d)
	}
	deploy.wantContinuing("open playback back in CW", mine, "Tide Line@4000")

	// Mark unwatched while open, then finish playing on the open playback -> watched=true.
	deploy.mustMarkWatched(mine, tideID, false)
	deploy.reached(mine, open.ID, open.FileStartMs+open.LengthMs)
	deploy.end(mine, open.ID)
	if d := deploy.filmDetails(mine, tideID); d.PositionMs != 0 || d.Watched == nil || !*d.Watched {
		t.Errorf("after open playback finished over unwatched mark: %+v, want positionMs=0 watched=true", d)
	}
}

func TestMarkWatchedMultiHopJoinedTitles(t *testing.T) {
	deploy := started(t, filmsNamed(t,
		"Old Cut (2001).mkv",
		"Mid Cut (2001).mkv",
		"Kept Cut (2001).mkv",
	))
	mine := deploy.credential
	oldID := deploy.filmID("Old Cut")
	midID := deploy.filmID("Mid Cut")
	keptID := deploy.filmID("Kept Cut")

	deploy.stopAt(mine, oldID, 2500)
	// Build a two-hop join chain: old -> mid -> kept.
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(t.Context())
	if _, err := conn.Exec(t.Context(), `UPDATE items SET merged_into = $2::uuid WHERE id = $1::uuid`, oldID, midID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), `UPDATE items SET merged_into = $2::uuid WHERE id = $1::uuid`, midID, keptID); err != nil {
		t.Fatal(err)
	}

	// Marking any node in the chain marks all of them as one title.
	deploy.mustMarkWatched(mine, midID, true)
	for name, id := range map[string]string{"old": oldID, "mid": midID, "kept": keptID} {
		if d := deploy.filmDetails(mine, id); d.Watched == nil || !*d.Watched || d.PositionMs != 0 {
			t.Errorf("%s after mark watched = %+v, want watched=true positionMs=0", name, d)
		}
	}
	deploy.wantContinuing("joined title marked watched", mine)

	// Unmarking via the oldest node clears the whole chain.
	deploy.mustMarkWatched(mine, oldID, false)
	for name, id := range map[string]string{"old": oldID, "mid": midID, "kept": keptID} {
		if d := deploy.filmDetails(mine, id); d.Watched == nil || *d.Watched || d.PositionMs != 0 {
			t.Errorf("%s after mark unwatched = %+v, want watched=false positionMs=0", name, d)
		}
	}
}

func TestMarkWatchedCaughtUpAndUnwatchedGuards(t *testing.T) {
	const (
		showUnmarkEarlier = "Opal Reach (2018)/"
		showRemarkAlready = "Pine Cove (2019)/"
		showRemovedPart   = "Quartz Bay (2020)/"
		showUnmarkNever   = "Reed Point (2021)/"
		showWholeRemark   = "Shell Sound (2022)/"
	)
	clipData := made(t, ".mkv", "-f", "lavfi", "-i", "color=c=red:size=320x180:rate=24:duration=6",
		"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-disposition:a:0", "default")
	deploy := started(t, map[string][]byte{
		showUnmarkEarlier + "Season 01/Opal Reach S01E01 - One.mkv":  clipData,
		showUnmarkEarlier + "Season 01/Opal Reach S01E02 - Two.mkv":  clipData,
		showRemarkAlready + "Season 01/Pine Cove S01E01 - One.mkv":   clipData,
		showRemarkAlready + "Season 01/Pine Cove S01E02 - Two.mkv":   clipData,
		showRemarkAlready + "Season 01/Pine Cove S01E03 - Three.mkv": clipData,
		showRemovedPart + "Season 01/Quartz Bay S01E01 - One.mkv":    clipData,
		showRemovedPart + "Season 01/Quartz Bay S01E02 - Two.mkv":    clipData,
		showRemovedPart + "Season 01/Quartz Bay S01E03 - Three.mkv":  clipData,
		showRemovedPart + "Season 01/Quartz Bay S01E04 - Four.mkv":   clipData,
		showUnmarkNever + "Season 01/Reed Point S01E01 - One.mkv":    clipData,
		showUnmarkNever + "Season 01/Reed Point S01E02 - Two.mkv":    clipData,
		showUnmarkNever + "Season 01/Reed Point S01E03 - Three.mkv":  clipData,
		showWholeRemark + "Season 01/Shell Sound S01E01 - One.mkv":   clipData,
		showWholeRemark + "Season 01/Shell Sound S01E02 - Two.mkv":   clipData,
	})
	mine := deploy.credential

	// Finish One and Two, unmark earlier One, then Three arrives -> Three is still offered.
	earlierEps := deploy.episodeIDs("Opal Reach")
	deploy.stopAt(mine, earlierEps["One"], -1)
	deploy.stopAt(mine, earlierEps["Two"], -1)
	deploy.mustMarkWatched(mine, earlierEps["One"], false)

	// Finish One and Three, mark already-watched One watched, then Four arrives -> Four is still offered.
	alreadyEps := deploy.episodeIDs("Pine Cove")
	deploy.stopAt(mine, alreadyEps["One"], -1)
	deploy.stopAt(mine, alreadyEps["Three"], -1)
	deploy.mustMarkWatched(mine, alreadyEps["One"], true)

	// Finish One, stop Two part-way, remove from CW, mark Four watched -> continueEpisode stays Two@2000.
	removedID := deploy.showIDOf("Quartz Bay")
	removedEps := deploy.episodeIDs("Quartz Bay")
	deploy.stopAt(mine, removedEps["One"], -1)
	deploy.stopAt(mine, removedEps["Two"], 2000)
	deploy.removeContinuing(mine, removedID)
	deploy.mustMarkWatched(mine, removedEps["Four"], true)
	if sd := deploy.showDetails(mine, removedID); sd.ContinueEpisode == nil ||
		sd.ContinueEpisode.Episode.ID != removedEps["Two"] || sd.ContinueEpisode.PositionMs != 2000 {
		t.Errorf("removed show continueEpisode after marking Four watched = %+v, want Two@2000", sd.ContinueEpisode)
	}

	// Whole-show unmark followed by whole-show re-mark watched returns once a new episode arrives.
	wholeID := deploy.showIDOf("Shell Sound")
	wholeEps := deploy.episodeIDs("Shell Sound")
	deploy.stopAt(mine, wholeEps["One"], -1)
	deploy.stopAt(mine, wholeEps["Two"], -1)
	deploy.mustMarkWatched(mine, wholeID, false)
	deploy.mustMarkWatched(mine, wholeID, true)

	// Finish Two (One never watched), unmark Two (moves to Two@0), unmark never-watched One -> stays Two@0.
	neverEps := deploy.episodeIDs("Reed Point")
	deploy.stopAt(mine, neverEps["Two"], -1)
	deploy.mustMarkWatched(mine, neverEps["Two"], false)
	deploy.wantContinuing("after unmarking finished Two", mine, "Reed Point: Two@0")
	deploy.mustMarkWatched(mine, neverEps["One"], false)
	deploy.wantContinuing("after unmarking never-watched One", mine, "Reed Point: Two@0")

	// Add new episodes in separate scans so Continue watching order is deterministic.
	if err := os.WriteFile(filepath.Join(deploy.films, showUnmarkEarlier, "Season 01", "Opal Reach S01E03 - Three.mkv"), clipData, 0o600); err != nil {
		t.Fatal(err)
	}
	deploy.scan()
	if err := os.WriteFile(filepath.Join(deploy.films, showRemarkAlready, "Season 01", "Pine Cove S01E04 - Four.mkv"), clipData, 0o600); err != nil {
		t.Fatal(err)
	}
	deploy.scan()
	if err := os.WriteFile(filepath.Join(deploy.films, showWholeRemark, "Season 01", "Shell Sound S01E03 - Three.mkv"), clipData, 0o600); err != nil {
		t.Fatal(err)
	}
	deploy.scan()
	deploy.wantContinuing("new episodes after non-anchor marks and whole-show re-mark", mine,
		"Shell Sound: Three@0", "Pine Cove: Four@0", "Opal Reach: Three@0", "Reed Point: Two@0")
}

func TestMarkWatchedSupersededCaughtUpAnchor(t *testing.T) {
	const (
		showSuperseded = "Tidewater Bend (2023)/"
		showMarkOnly   = "Upland Cove (2024)/"
	)
	clipData := made(t, ".mkv", "-f", "lavfi", "-i", "color=c=red:size=320x180:rate=24:duration=6",
		"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-disposition:a:0", "default")
	deploy := started(t, map[string][]byte{
		showSuperseded + "Season 01/Tidewater Bend S01E01 - One.mkv": clipData,
		showSuperseded + "Season 01/Tidewater Bend S01E02 - Two.mkv": clipData,
		showMarkOnly + "Season 01/Upland Cove S01E01 - One.mkv":      clipData,
		showMarkOnly + "Season 01/Upland Cove S01E02 - Two.mkv":      clipData,
	})
	mine := deploy.credential
	seasonOneOf := func(name string) string {
		sd := deploy.showDetails(mine, deploy.showIDOf(name))
		return sd.Seasons[0].ID
	}

	// Mark season 1 watched (stores caught-up anchor at S01E02).
	deploy.mustMarkWatched(mine, seasonOneOf("Tidewater Bend"), true)

	// Mark Upland Cove season 1 watched with zero plays for it.
	markOnlyID := deploy.showIDOf("Upland Cove")
	deploy.mustMarkWatched(mine, seasonOneOf("Upland Cove"), true)

	// Season 2 episodes 1 and 2 arrive for Tidewater Bend; play both to the end,
	// superseding the season 1 caught-up override.
	for _, name := range []string{
		"Tidewater Bend S02E01 - First.mkv",
		"Tidewater Bend S02E02 - Second.mkv",
	} {
		path := filepath.Join(deploy.films, showSuperseded, "Season 02", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, clipData, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	deploy.rescan()
	supersededEps := deploy.episodeIDs("Tidewater Bend")
	deploy.stopAt(mine, supersededEps["First"], -1)
	deploy.stopAt(mine, supersededEps["Second"], -1)

	// Unmark season 1 of both shows: Tidewater Bend's anchor was superseded by
	// playing season 2, while Upland Cove was never played at all.
	deploy.mustMarkWatched(mine, seasonOneOf("Tidewater Bend"), false)
	deploy.mustMarkWatched(mine, seasonOneOf("Upland Cove"), false)

	// Add Tidewater Bend S02E03 and Upland Cove S01E03, then scan.
	if err := os.WriteFile(filepath.Join(deploy.films, showSuperseded, "Season 02", "Tidewater Bend S02E03 - Third.mkv"), clipData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deploy.films, showMarkOnly, "Season 01", "Upland Cove S01E03 - Three.mkv"), clipData, 0o600); err != nil {
		t.Fatal(err)
	}
	deploy.scan()

	deploy.wantContinuing("superseded anchor stays active while mark-only stays off", mine, "Tidewater Bend: Third@0")
	if sd := deploy.showDetails(mine, markOnlyID); sd.ContinueEpisode != nil {
		t.Errorf("mark-only show continueEpisode after unmarking season 1 = %+v, want nil", sd.ContinueEpisode)
	}
}

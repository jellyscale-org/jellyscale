//go:build integration

package playback_test

import (
	"maps"
	"net/http"
	"reflect"
	"testing"
)

// A title in Continue watching has the poster and the wide picture the Films or
// Shows list gives it, and null where the list has none: a show's at a regular
// episode and at a special.
func TestContinueWatchingGivesEachTitleThePicturesItsListDoes(t *testing.T) {
	const show, bare = "Kelp Street (2015)/", "Moss Yard (2016)/Season 01/Moss Yard S01E01 - Door.mkv"
	films := filmsNamed(t, "Opal Reach (2013).mkv", "Reed Bank (2014).mkv", bare,
		show+"Season 01/Kelp Street S01E01 - Lamp.mkv", show+"Specials/Kelp Street S00E01 - Reel.mkv")
	picture := made(t, ".jpg", "-f", "lavfi", "-i", "color=c=teal:size=20x30", "-frames:v", "1")
	films["Opal Reach (2013).jpg"], films[show+"poster.jpg"] = picture, picture
	background := made(t, ".jpg", "-f", "lavfi", "-i", "color=c=navy:size=64x36", "-frames:v", "1")
	films["Opal Reach (2013)-fanart.jpg"], films[show+"fanart.jpg"] = background, background
	deploy := started(t, films)
	mine := deploy.credential
	kelp := deploy.episodeIDs("Kelp Street")
	for _, titleID := range []string{deploy.filmID("Opal Reach"), deploy.filmID("Reed Bank"),
		kelp["Lamp"], kelp["Reel"], deploy.episodeIDs("Moss Yard")["Door"]} {
		deploy.stopAt(mine, titleID, 2000)
	}

	listed, wide := map[string]any{}, map[string]any{}
	for _, kind := range []string{"films", "shows"} {
		var list map[string]any
		deploy.decode(deploy.send(http.MethodGet, "/api/v1/"+kind, mine, nil), http.StatusOK, &list)
		for _, each := range list[kind].([]any) {
			title := each.(map[string]any)
			listed[title["name"].(string)] = title["poster"]
			wide[title["name"].(string)] = title["widePicture"]
		}
	}
	if listed["Opal Reach"] == nil || listed["Kelp Street"] == nil || listed["Reed Bank"] != nil || listed["Moss Yard"] != nil {
		t.Fatalf("the fixture's posters are not as this check needs: %v", listed)
	}

	if wide["Opal Reach"] == nil || wide["Kelp Street"] == nil || wide["Reed Bank"] != nil || wide["Moss Yard"] != nil {
		t.Fatalf("the fixture's wide pictures are not as this check needs: %v", wide)
	}

	var continued struct {
		Entries []struct {
			Film, Show, Episode map[string]any
		} `json:"entries"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/continue-watching", mine, nil), http.StatusOK, &continued)
	got, want := map[string]any{}, map[string]any{
		"Opal Reach": listed["Opal Reach"], "Reed Bank": nil, "Moss Yard: Door": nil,
		"Kelp Street: Lamp": listed["Kelp Street"], "Kelp Street: Reel": listed["Kelp Street"],
	}
	for _, entry := range continued.Entries {
		title := entry.Film
		if title == nil {
			title = entry.Show
		}
		if name := title["name"].(string); !reflect.DeepEqual(title["widePicture"], wide[name]) {
			t.Errorf("Continue watching gives %s the wide picture %v, want %v", name, title["widePicture"], wide[name])
		}
		if entry.Film != nil {
			got[entry.Film["name"].(string)] = entry.Film["poster"]
			continue
		}
		got[entry.Show["name"].(string)+": "+entry.Episode["name"].(string)] = entry.Show["poster"]
	}
	if !maps.Equal(got, want) {
		t.Errorf("Continue watching gives the posters %v, want %v", got, want)
	}
}

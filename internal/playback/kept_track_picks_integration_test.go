//go:build integration

package playback_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

// A profile's kept track picks are facts for clients only: Play never applies
// them automatically, an explicit Play pick still wins, and a choice that the
// chosen version cannot play is neither substituted nor erased.
func TestKeptTrackPicksAreNotAppliedAutomaticallyAndExplicitPlayPickWins(t *testing.T) {
	films := map[string][]byte{
		"Two Choices (2004)/Two Choices (2004) - 360p.mkv": languageTagged(t),
		"Two Choices (2004)/Two Choices (2004) - 180p.mkv": clip(t, ".mkv", "blue", 180),
	}
	deploy := started(t, films)
	titleID := deploy.filmID("Two Choices")
	versions := deploy.versions(titleID)
	if len(versions) != 2 {
		t.Fatalf("the title has %d versions, want 2", len(versions))
	}
	var rich, sparse version
	for _, each := range versions {
		switch len(each.Tracks) {
		case 4:
			rich = each
		case 1:
			sparse = each
		}
	}
	if rich.ID == "" || sparse.ID == "" {
		t.Fatalf("the fixture lacks one version with every track and one with a single track: %+v", versions)
	}
	var englishDefault, frenchAudio, englishSubtitle, frenchSubtitle, sparseAudio string
	for _, track := range rich.Tracks {
		switch {
		case track.Kind == "audio" && track.Default:
			englishDefault = track.ID
		case track.Kind == "audio" && track.Language == "fra":
			frenchAudio = track.ID
		case track.Kind == "subtitle" && track.Language == "eng":
			englishSubtitle = track.ID
		case track.Kind == "subtitle" && track.Language == "fra":
			frenchSubtitle = track.ID
		}
	}
	sparseAudio = sparse.Tracks[0].ID
	if englishDefault == "" || frenchAudio == "" || englishSubtitle == "" || frenchSubtitle == "" || sparseAudio == "" {
		t.Fatalf("the fixture's tracks are incomplete: %+v", rich.Tracks)
	}

	path := "/api/v1/titles/" + titleID + "/track-picks"
	wantPicks := func(what string, wantAudio, wantSubtitle any) {
		t.Helper()
		got := deploy.send(http.MethodGet, path, deploy.credential, nil)
		if got.status != http.StatusOK {
			t.Fatalf("%s: GET %s answered %d, want 200: %s", what, path, got.status, got.body)
		}
		decodePicks(t, what, got.body, wantAudio, wantSubtitle)
	}
	wantPicks("before any pick", nil, nil)
	stored := deploy.send(http.MethodPut, path, deploy.credential, map[string]any{
		"audioTrackId": frenchAudio, "subtitleTrackId": englishSubtitle,
		"unknown": "ignored",
	})
	if stored.status != http.StatusOK {
		t.Fatalf("storing picks: %d %s, want 200", stored.status, stored.body)
	}
	decodePicks(t, "the stored pair", stored.body, frenchAudio, englishSubtitle)
	wantPicks("reading the stored pair", frenchAudio, englishSubtitle)

	type played struct {
		SelectedAudioTrackID    string `json:"selectedAudioTrackId"`
		SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
	}
	play := func(versionID string, fields map[string]any) played {
		t.Helper()
		request := map[string]any{"titleId": titleID, "versionId": versionID, "device": phone()}
		for name, value := range fields {
			request[name] = value
		}
		var got played
		deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
		return got
	}

	if plain := play(rich.ID, nil); plain.SelectedAudioTrackID != "" || plain.SelectedSubtitleTrackID != "" {
		t.Fatalf("Play with no pick applied the kept pair automatically: %+v", plain)
	}
	explicit := play(rich.ID, map[string]any{"audioTrackId": englishDefault, "subtitleTrackId": frenchSubtitle})
	if explicit.SelectedAudioTrackID != englishDefault || explicit.SelectedSubtitleTrackID != frenchSubtitle {
		t.Fatalf("the explicit per-Play picks did not win: %+v", explicit)
	}
	if unplayable := play(sparse.ID, nil); unplayable.SelectedAudioTrackID != "" || unplayable.SelectedSubtitleTrackID != "" {
		t.Fatalf("Play on a version without the kept tracks substituted a pick: %+v", unplayable)
	}
	request := map[string]any{"titleId": titleID, "versionId": sparse.ID, "device": phone(),
		"audioTrackId": frenchAudio, "subtitleTrackId": englishSubtitle}
	wantRefused(t, "explicitly asking for a kept track the chosen version lacks",
		deploy.play(deploy.credential, request), http.StatusNotFound, "track-not-found", "reload")
	if chosen := play(sparse.ID, map[string]any{"audioTrackId": sparseAudio}); chosen.SelectedAudioTrackID != sparseAudio {
		t.Fatalf("the explicit pick on the chosen version did not win: %+v", chosen)
	}
	wantPicks("after plays that could not use the kept pair", frenchAudio, englishSubtitle)
}

func decodePicks(t *testing.T, what string, body []byte, wantAudio, wantSubtitle any) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("%s: malformed picks answer %s: %v", what, body, err)
	}
	if len(got) != 2 || got["audioTrackId"] != wantAudio || got["subtitleTrackId"] != wantSubtitle {
		t.Fatalf("%s: picks are %v, want audioTrackId %v and subtitleTrackId %v", what, got, wantAudio, wantSubtitle)
	}
}

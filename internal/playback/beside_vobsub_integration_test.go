//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"jellyscale/internal/db"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// vobSubPair is a VobSub index and its pictures that name languages, the first
// the fixture's en and the rest in the order given, each with the comment and cue
// lines a ripper writes after its id line.
func vobSubPair(more ...string) (index, pictures []byte) {
	index, pictures = testenv.VobSub(720, 480, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20})
	for at, id := range more {
		index = fmt.Appendf(index, "\nid: %s, index: %d\n# alt: language %d\ntimestamp: 00:00:00:200, filepos: 000000000\n", id, at+1, at+1)
	}
	return index, pictures
}

// Every language of a VobSub pair beside a film is a track of its own: the title
// lists it in the order of the index, whatever its code, and however many times a
// language comes; a language the index leaves out is the file name's, if that
// names one. Play gives each a place in its answer, none in the file. A picture
// track beside the film can't be picked yet, whichever of the pair it is.
func TestEveryLanguageOfAVobSubPairBesideAFilmIsListedAndAnswered(t *testing.T) {
	films := map[string][]byte{}
	pair := func(film, named string, more ...string) {
		index, pictures := vobSubPair(more...)
		films[film+" (2004).mkv"] = clip(t, ".mkv", "navy", 180)
		films[film+" (2004)"+named+".idx"] = index
		films[film+" (2004)"+named+".sub"] = pictures
	}
	pair("Deep Tide", "", "fr", "--", "en", "de")
	pair("Odd Tide", "", "", "unknown", "de") // An id line with no language, and one that isn't a code.
	pair("Named Tide", ".fr", "--", "de")
	index, _ := vobSubPair("fr") // An index without its pictures.
	films["Lone Tide (2004).mkv"] = clip(t, ".mkv", "navy", 180)
	films["Lone Tide (2004).idx"] = index
	deploy := started(t, films)

	for _, test := range []struct {
		film      string
		languages []string
	}{
		{"Deep Tide", []string{"eng", "fra", "", "eng", "deu"}},
		{"Odd Tide", []string{"eng", "", "", "deu"}},
		{"Named Tide", []string{"eng", "fra", "deu"}},
		{"Lone Tide", nil},
	} {
		t.Run(test.film, func(t *testing.T) {
			deploy := *deploy
			deploy.t = t
			titleID := deploy.filmID(test.film)

			var ids, languages []string
			for _, track := range deploy.onlyVersion(titleID).Tracks {
				if !track.Beside {
					continue
				}
				if track.Kind != "subtitle" {
					t.Fatalf("a file beside the film lists %+v, want only the pair's subtitle tracks", track)
				}
				ids = append(ids, track.ID)
				languages = append(languages, track.Language)
			}
			if !slices.Equal(languages, test.languages) {
				t.Errorf("the title lists the languages %q, want %q", languages, test.languages)
			}
			if unique := slices.Compact(slices.Sorted(slices.Values(ids))); len(unique) != len(ids) {
				t.Errorf("the track ids %v are not each their own", ids)
			}

			var got struct {
				ID        string
				Subtitles []answeredTrack
			}
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": phone()}), http.StatusCreated, &got)
			defer deploy.end(deploy.credential, got.ID)
			if len(got.Subtitles) != len(ids) {
				t.Fatalf("Play lists %d subtitles, the title %d: %+v", len(got.Subtitles), len(ids), got.Subtitles)
			}
			for at, each := range got.Subtitles {
				if each.TrackID != ids[at] || each.Delivery != "unavailable" || each.Link != "" || each.FileOrder != nil || each.Reason == nil || *each.Reason != "player-cannot-show" {
					t.Errorf("subtitle %d of Play is %+v, want %s unavailable, player-cannot-show, with no place in the file", at, each, ids[at])
				}
			}
			for at, id := range ids {
				wantRefused(t, fmt.Sprintf("picking language %d of the pair", at), deploy.play(deploy.credential,
					map[string]any{"titleId": titleID, "subtitleTrackId": id, "device": phone()}), http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
			}
			if len(ids) > 0 {
				servertest.WaitUntil(t, "beside VobSub refusal trace records", func() bool {
					return deploy.count("SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid AND reason = 'track-unavailable'", titleID) == len(ids)
				})
				host, port := servertest.PostgresAddress(t)
				ctx := context.Background()
				pool, err := db.Open(ctx, db.Settings{
					Host: host, Port: port, Name: deploy.db.Name, User: deploy.db.User, Password: deploy.db.Password, TLS: "disable",
				})
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				found, _, err := playbacks.Trace(ctx, pool, test.film, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if len(found) != 1 {
					t.Fatalf("trace found %d failures, want 1 grouped beside refusal: %+v", len(found), found)
				}
				if found[0].Cause != "a sound or picture subtitle file beside the film cannot be delivered yet" || found[0].Fix != "" {
					t.Errorf("got cause=%q fix=%q, want beside non-text cause with empty fix", found[0].Cause, found[0].Fix)
				}
				var inputs map[string]any
				if err := json.Unmarshal([]byte(found[0].Inputs), &inputs); err != nil {
					t.Fatalf("inputs %q not JSON: %v", found[0].Inputs, err)
				}
				subID, _ := inputs["subtitleTrackId"].(string)
				if !slices.Contains(ids, subID) {
					t.Errorf("inputs = %v, want subtitleTrackId in %v", inputs, ids)
				}
			}
		})
	}
}

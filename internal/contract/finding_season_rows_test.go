package contract

import (
	"encoding/json"
	"reflect"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
)

// A season's entry for an episode gives the still link and description its own
// details give, with its length, and omits what is not known. A continue
// episode repeats none of them.
func TestASeasonEntryGivesWhatTheEpisodesDetailsGive(t *testing.T) {
	full := finding.Episode{ID: "full", LengthMs: pointer(int64(2700000)), Enrichment: collection.Enrichment{
		Facts: collection.Facts{Description: pointer("The tide turns."), Rating: pointer(7.0)},
		Still: collection.PictureFile{Location: "made", Key: "metadata/stills/full/sha.png", Version: "sha", Immutable: true},
	}}
	season := finding.Season{ID: "season", Number: 1, Episodes: []finding.Episode{full, {ID: "bare"}}}

	encoded := func(details finding.Details) map[string]any {
		t.Helper()
		body, err := json.Marshal(detailsAnswer(details, nil))
		if err != nil {
			t.Fatal(err)
		}
		var answer map[string]any
		if err := json.Unmarshal(body, &answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	alone := encoded(finding.Details{Episode: &finding.EpisodeDetails{Episode: full}})
	if alone["still"] == nil || alone["description"] != "The tide turns." || alone["lengthMs"] != 2700000.0 {
		t.Fatalf("the episode's own details are %v", alone)
	}

	ofSeason := encoded(finding.Details{Season: &finding.SeasonDetails{Season: season}})
	show := encoded(finding.Details{Show: &finding.Show{Seasons: []finding.Season{season},
		ContinueEpisode: &finding.ShowContinueEpisode{Episode: full, LengthMs: full.LengthMs}}})
	for what, episodes := range map[string]any{"season": ofSeason["episodes"], "show": show["seasons"].([]any)[0].(map[string]any)["episodes"]} {
		rows := episodes.([]any)
		entry, bare := rows[0].(map[string]any), rows[1].(map[string]any)
		want := map[string]any{"still": alone["still"], "description": alone["description"], "lengthMs": alone["lengthMs"]}
		got := map[string]any{"still": entry["still"], "description": entry["description"], "lengthMs": entry["lengthMs"]}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the %s's entry gives %v, want %v", what, got, want)
		}
		for _, field := range []string{"still", "description", "lengthMs"} {
			if _, present := bare[field]; present {
				t.Errorf("the %s's entry for an episode with nothing known carries %s", what, field)
			}
		}
		if _, present := entry["rating"]; present {
			t.Errorf("the %s's entry carries facts a row does not show: %v", what, entry)
		}
	}
	continued := show["continueEpisode"].(map[string]any)["episode"].(map[string]any)
	for _, field := range []string{"still", "description", "lengthMs"} {
		if _, present := continued[field]; present {
			t.Errorf("the continue episode repeats %s: %v", field, continued)
		}
	}
}

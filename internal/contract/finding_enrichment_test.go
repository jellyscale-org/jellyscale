package contract

import (
	"encoding/json"
	"io/fs"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
)

func pointer[T any](value T) *T { return &value }

// The getTitle examples show facts and a still when present, and omit them in
// the old-shaped examples when absent.
func TestGetTitleExamplesShowPresentAndAbsentEnrichment(t *testing.T) {
	data, err := fs.ReadFile(fragments, "v1/finding.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct {
				Content map[string]struct {
					Examples map[string]struct {
						Value map[string]any `json:"value"`
					} `json:"examples"`
				} `json:"content"`
			} `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	examples := document.Paths["/api/{version}/titles/{titleId}"]["get"].Responses["200"].
		Content["application/json"].Examples
	film := examples["film"].Value
	for _, field := range []string{"description", "genres", "director", "cast", "rating", "studio"} {
		if _, present := film[field]; !present {
			t.Errorf("getTitle's film example omits present %s", field)
		}
	}
	if _, present := film["still"]; present {
		t.Error("getTitle's film example has a still; films have none")
	}
	for _, field := range []string{"description", "genres", "director", "cast", "rating", "studio", "still"} {
		if _, present := examples["filmWithoutFacts"].Value[field]; present {
			t.Errorf("getTitle's filmWithoutFacts example carries %s", field)
		}
	}
	show := examples["show"].Value
	for _, field := range []string{"description", "genres", "creator", "cast", "rating", "studio"} {
		if _, present := show[field]; !present {
			t.Errorf("getTitle's show example omits present %s", field)
		}
	}
	for _, field := range []string{"director", "still"} {
		if _, present := show[field]; present {
			t.Errorf("getTitle's show example carries %s", field)
		}
	}
	for _, field := range []string{"description", "genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := examples["showWithoutFacts"].Value[field]; present {
			t.Errorf("getTitle's showWithoutFacts example carries %s", field)
		}
	}
	episode := examples["episode"].Value
	for _, field := range []string{"description", "genres", "director", "cast", "rating", "studio", "still"} {
		if _, present := episode[field]; !present {
			t.Errorf("getTitle's episode example omits present %s", field)
		}
	}
	still, _ := episode["still"].(string)
	if !strings.HasPrefix(still, "/api/stream/v1/pictures/") || !strings.Contains(still, "/still/") {
		t.Errorf("episode example still = %q, want a stream picture path of kind still", still)
	}
	for _, field := range []string{"description", "genres", "director", "cast", "rating", "studio", "still"} {
		if _, present := examples["episodeWithoutFacts"].Value[field]; present {
			t.Errorf("getTitle's episodeWithoutFacts example carries %s", field)
		}
	}
}

// The response shaper adds facts and a still only when the title has them.
func TestGetTitleAnswersEnrichmentWhenPresent(t *testing.T) {
	rating := 7.8
	facts := collection.Facts{
		Description: pointer("A synopsis."),
		Genres:      []string{"Drama"},
		Director:    pointer("Director A"),
		Creator:     pointer("Creator A"),
		Cast:        []string{"Performer A"},
		Rating:      &rating,
		Studio:      pointer("Studio One"),
	}
	still := collection.PictureFile{Location: "made", Key: "metadata/stills/e/sha.png", Version: "still-version"}
	filmID, showID, episodeID := "5eb97db7-0e14-4f7e-a883-38f7173f875f", "0d8c3a52-7b1e-4a4c-9c2f-6f1b2a9d4e11", "9a1c2e4f-6b7d-4c88-9d3e-2f4a6b8c0d12"
	filmAnswer := JSONOf(t, detailsAnswer(finding.Details{Film: &finding.Film{
		Entry: finding.Entry{ID: filmID, Name: "The Quiet Coast"}, Enrichment: collection.Enrichment{Facts: facts},
	}}, nil))
	if filmAnswer["description"] != "A synopsis." || filmAnswer["rating"] != 7.8 {
		t.Errorf("enriched film answer = %v", filmAnswer)
	}
	for _, field := range []string{"creator", "still"} {
		if _, present := filmAnswer[field]; present {
			t.Errorf("a film answer carries %s", field)
		}
	}
	plainFilm := JSONOf(t, detailsAnswer(finding.Details{Film: &finding.Film{Entry: finding.Entry{ID: filmID, Name: "Old Film"}}}, nil))
	for _, field := range []string{"description", "genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := plainFilm[field]; present {
			t.Errorf("an unenriched film answer carries %s: %v", field, plainFilm)
		}
	}

	showAnswer := JSONOf(t, detailsAnswer(finding.Details{Show: &finding.Show{
		Entry:      finding.Entry{ID: showID, Name: "The Harbour"},
		Seasons:    []finding.Season{},
		Enrichment: collection.Enrichment{Facts: facts, Still: still},
	}}, nil))
	if showAnswer["description"] != "A synopsis." || showAnswer["creator"] != "Creator A" || showAnswer["rating"] != 7.8 || showAnswer["studio"] != "Studio One" {
		t.Errorf("enriched show answer = %v", showAnswer)
	}
	if showAnswer["genres"] == nil || showAnswer["cast"] == nil {
		t.Errorf("show answer lacks facts: %v", showAnswer)
	}
	for _, field := range []string{"director", "still"} {
		if _, present := showAnswer[field]; present {
			t.Errorf("a show answer carries %s", field)
		}
	}
	plainShow := JSONOf(t, detailsAnswer(finding.Details{Show: &finding.Show{
		Entry: finding.Entry{ID: showID, Name: "Plain Show"}, Seasons: []finding.Season{},
	}}, nil))
	for _, field := range []string{"description", "genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := plainShow[field]; present {
			t.Errorf("an unenriched show answer carries %s: %v", field, plainShow)
		}
	}

	episodeAnswer := JSONOf(t, detailsAnswer(finding.Details{Episode: &finding.EpisodeDetails{
		Episode: finding.Episode{ID: episodeID, ShowName: "The Harbour",
			Enrichment: collection.Enrichment{Facts: facts, Still: still}},
	}}, nil))
	wantStill := "/api/stream/v1/pictures/" + episodeID + "/still/" + still.Digest()
	if episodeAnswer["still"] != wantStill {
		t.Errorf("episode still link = %v, want %q", episodeAnswer["still"], wantStill)
	}
	if episodeAnswer["genres"] == nil || episodeAnswer["cast"] == nil {
		t.Errorf("episode answer lacks facts: %v", episodeAnswer)
	}
	if _, present := episodeAnswer["creator"]; present {
		t.Error("an episode answer carries creator")
	}
	plainEpisode := JSONOf(t, detailsAnswer(finding.Details{Episode: &finding.EpisodeDetails{
		Episode: finding.Episode{ID: episodeID, ShowName: "The Harbour"},
	}}, nil))
	for _, field := range []string{"description", "genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := plainEpisode[field]; present {
			t.Errorf("an unenriched episode answer carries %s: %v", field, plainEpisode)
		}
	}
}

// A subset of facts is published as only those fields: no null or placeholder
// stands in for a fact TMDB did not give.
func TestGetTitleOmitsAbsentFactsInAPartialSubset(t *testing.T) {
	facts := collection.Facts{Description: pointer("Only a synopsis.")}
	answer := JSONOf(t, detailsAnswer(finding.Details{Film: &finding.Film{
		Entry:      finding.Entry{ID: "5eb97db7-0e14-4f7e-a883-38f7173f875f", Name: "Quiet Coast"},
		Enrichment: collection.Enrichment{Facts: facts},
	}}, nil))
	if answer["description"] != "Only a synopsis." {
		t.Errorf("partial description = %v", answer["description"])
	}
	for _, field := range []string{"genres", "director", "cast", "rating", "studio", "still"} {
		if _, present := answer[field]; present {
			t.Errorf("a partial film answer carries absent %s: %v", field, answer)
		}
	}
	show := JSONOf(t, detailsAnswer(finding.Details{Show: &finding.Show{
		Entry:      finding.Entry{ID: "0d8c3a52-7b1e-4a4c-9c2f-6f1b2a9d4e11", Name: "The Harbour"},
		Seasons:    []finding.Season{},
		Enrichment: collection.Enrichment{Facts: facts},
	}}, nil))
	if show["description"] != "Only a synopsis." {
		t.Errorf("partial show description = %v", show["description"])
	}
	for _, field := range []string{"genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := show[field]; present {
			t.Errorf("a partial show answer carries absent %s: %v", field, show)
		}
	}
	episode := JSONOf(t, detailsAnswer(finding.Details{Episode: &finding.EpisodeDetails{
		Episode: finding.Episode{ID: "9a1c2e4f-6b7d-4c88-9d3e-2f4a6b8c0d12", ShowName: "The Harbour",
			Enrichment: collection.Enrichment{Facts: facts}},
	}}, nil))
	if episode["description"] != "Only a synopsis." {
		t.Errorf("partial episode description = %v", episode["description"])
	}
	for _, field := range []string{"genres", "director", "cast", "rating", "studio", "still"} {
		if _, present := episode[field]; present {
			t.Errorf("a partial episode answer carries absent %s: %v", field, episode)
		}
	}
}

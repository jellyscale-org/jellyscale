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

// The enrichment facts and still are optional additions on FilmDetails,
// ShowDetails and EpisodeDetails: an older client's required list is unchanged
// and an example shows both present and absent fields.
func TestEnrichmentFieldsAreAdditiveInTheContract(t *testing.T) {
	data, err := fs.ReadFile(fragments, "v1/finding.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Description string `json:"description"`
					Items       any    `json:"items"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name   string `json:"name"`
				Schema struct {
					Enum []string `json:"enum"`
				} `json:"schema"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	bySchema := map[string][]string{
		"FilmDetails":    {"description", "genres", "director", "cast", "rating", "studio"},
		"ShowDetails":    {"description", "genres", "creator", "cast", "rating", "studio"},
		"EpisodeDetails": {"description", "genres", "director", "cast", "rating", "studio"},
	}
	for _, schemaName := range []string{"FilmDetails", "ShowDetails", "EpisodeDetails"} {
		schema, found := document.Components.Schemas[schemaName]
		if !found {
			t.Fatalf("finding fragment has no %s", schemaName)
		}
		for _, field := range bySchema[schemaName] {
			if _, present := schema.Properties[field]; !present {
				t.Errorf("%s does not publish %s", schemaName, field)
			}
			for _, required := range schema.Required {
				if required == field {
					t.Errorf("%s requires %s; an old client would refuse it", schemaName, field)
				}
			}
			description := schema.Properties[field].Description
			if !strings.Contains(description, "omitted when absent") {
				t.Errorf("%s.%s does not say an absent fact is omitted: %q", schemaName, field, description)
			}
		}
		_, hasCreator := schema.Properties["creator"]
		_, hasDirector := schema.Properties["director"]
		if schemaName == "ShowDetails" {
			if hasDirector {
				t.Error("ShowDetails publishes director; shows use creator")
			}
		} else if hasCreator {
			t.Errorf("%s publishes creator; only shows have one", schemaName)
		}
		_, hasStill := schema.Properties["still"]
		if schemaName == "EpisodeDetails" {
			if !hasStill {
				t.Error("EpisodeDetails does not publish still")
			}
			for _, required := range schema.Required {
				if required == "still" {
					t.Error("EpisodeDetails requires still; an old client would refuse it")
				}
			}
			if !strings.Contains(schema.Properties["still"].Description, "without a sign-in") {
				t.Errorf("EpisodeDetails.still does not say it loads without a sign-in: %q", schema.Properties["still"].Description)
			}
		} else if hasStill {
			t.Errorf("%s publishes still; only episodes have one", schemaName)
		}
	}

	var kinds []string
	for _, parameter := range document.Paths["/api/stream/{version}/pictures/{titleId}/{kind}/{pictureVersion}"]["get"].Parameters {
		if parameter.Name == "kind" {
			kinds = parameter.Schema.Enum
		}
	}
	if len(kinds) != 2 || kinds[0] != "wide" || kinds[1] != "still" {
		t.Errorf("getPicture kind enum = %v, want [wide still]", kinds)
	}
}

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
	}}))
	if filmAnswer["description"] != "A synopsis." || filmAnswer["rating"] != 7.8 {
		t.Errorf("enriched film answer = %v", filmAnswer)
	}
	for _, field := range []string{"creator", "still"} {
		if _, present := filmAnswer[field]; present {
			t.Errorf("a film answer carries %s", field)
		}
	}
	plainFilm := JSONOf(t, detailsAnswer(finding.Details{Film: &finding.Film{Entry: finding.Entry{ID: filmID, Name: "Old Film"}}}))
	for _, field := range []string{"description", "genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := plainFilm[field]; present {
			t.Errorf("an unenriched film answer carries %s: %v", field, plainFilm)
		}
	}

	showAnswer := JSONOf(t, detailsAnswer(finding.Details{Show: &finding.Show{
		Entry:      finding.Entry{ID: showID, Name: "The Harbour"},
		Seasons:    []finding.Season{},
		Enrichment: collection.Enrichment{Facts: facts, Still: still},
	}}))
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
	}}))
	for _, field := range []string{"description", "genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := plainShow[field]; present {
			t.Errorf("an unenriched show answer carries %s: %v", field, plainShow)
		}
	}

	episodeAnswer := JSONOf(t, detailsAnswer(finding.Details{Episode: &finding.EpisodeDetails{
		Episode:    finding.Episode{ID: episodeID, ShowName: "The Harbour"},
		Enrichment: collection.Enrichment{Facts: facts, Still: still},
	}}))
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
	}}))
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
	}}))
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
	}}))
	if show["description"] != "Only a synopsis." {
		t.Errorf("partial show description = %v", show["description"])
	}
	for _, field := range []string{"genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := show[field]; present {
			t.Errorf("a partial show answer carries absent %s: %v", field, show)
		}
	}
	episode := JSONOf(t, detailsAnswer(finding.Details{Episode: &finding.EpisodeDetails{
		Episode:    finding.Episode{ID: "9a1c2e4f-6b7d-4c88-9d3e-2f4a6b8c0d12", ShowName: "The Harbour"},
		Enrichment: collection.Enrichment{Facts: facts},
	}}))
	if episode["description"] != "Only a synopsis." {
		t.Errorf("partial episode description = %v", episode["description"])
	}
	for _, field := range []string{"genres", "director", "cast", "rating", "studio", "still"} {
		if _, present := episode[field]; present {
			t.Errorf("a partial episode answer carries absent %s: %v", field, episode)
		}
	}
}

// An old client that knows none of the added optional fields still decodes a
// film and an episode answer whole.
func TestOldClientDecodeIgnoresAdditiveEnrichmentFields(t *testing.T) {
	type oldDetails struct {
		Kind     string            `json:"kind"`
		ID       string            `json:"id"`
		Name     string            `json:"name"`
		ShowName string            `json:"showName"`
		Ready    bool              `json:"ready"`
		Versions []json.RawMessage `json:"versions"`
	}
	rating := 7.8
	facts := collection.Facts{
		Description: pointer("A synopsis."), Genres: []string{"Drama"}, Director: pointer("Director A"),
		Cast: []string{"Performer A"}, Rating: &rating, Studio: pointer("Studio One"),
	}
	encoded, err := json.Marshal(detailsAnswer(finding.Details{Episode: &finding.EpisodeDetails{
		Episode:    finding.Episode{ID: "9a1c2e4f-6b7d-4c88-9d3e-2f4a6b8c0d12", ShowName: "The Harbour", Ready: true},
		Enrichment: collection.Enrichment{Facts: facts, Still: collection.PictureFile{Location: "made", Key: "metadata/stills/e/sha.png", Version: "sha"}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	var old oldDetails
	if err := json.Unmarshal(encoded, &old); err != nil {
		t.Fatalf("an old client could not decode the enriched episode: %v", err)
	}
	if old.Kind != "episode" || old.ID != "9a1c2e4f-6b7d-4c88-9d3e-2f4a6b8c0d12" || old.ShowName != "The Harbour" || !old.Ready || old.Versions == nil {
		t.Errorf("the old client decoded %+v", old)
	}

	type oldShowDetails struct {
		Kind    string            `json:"kind"`
		ID      string            `json:"id"`
		Name    string            `json:"name"`
		Seasons []json.RawMessage `json:"seasons"`
	}
	facts.Creator = pointer("Creator A")
	showEncoded, err := json.Marshal(detailsAnswer(finding.Details{Show: &finding.Show{
		Entry:      finding.Entry{ID: "0d8c3a52-7b1e-4a4c-9c2f-6f1b2a9d4e11", Name: "The Harbour"},
		Seasons:    []finding.Season{},
		Enrichment: collection.Enrichment{Facts: facts},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	var oldShow oldShowDetails
	if err := json.Unmarshal(showEncoded, &oldShow); err != nil {
		t.Fatalf("an old client could not decode the enriched show: %v", err)
	}
	if oldShow.Kind != "show" || oldShow.ID != "0d8c3a52-7b1e-4a4c-9c2f-6f1b2a9d4e11" || oldShow.Name != "The Harbour" || oldShow.Seasons == nil {
		t.Errorf("the old client decoded show %+v", oldShow)
	}
}

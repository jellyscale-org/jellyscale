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

// The enrichment facts and still are optional additions on FilmDetails and
// EpisodeDetails: an older client's required list is unchanged and an example
// shows both present and absent fields.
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
	facts := []string{"description", "genres", "director", "cast", "rating", "studio"}
	for _, schemaName := range []string{"FilmDetails", "EpisodeDetails"} {
		schema, found := document.Components.Schemas[schemaName]
		if !found {
			t.Fatalf("finding fragment has no %s", schemaName)
		}
		for _, field := range facts {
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
			t.Error("FilmDetails publishes still; only episodes have one")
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
		Cast:        []string{"Performer A"},
		Rating:      &rating,
		Studio:      pointer("Studio One"),
	}
	still := collection.PictureFile{Location: "made", Key: "metadata/stills/e/sha.png", Version: "still-version"}
	filmID, episodeID := "5eb97db7-0e14-4f7e-a883-38f7173f875f", "9a1c2e4f-6b7d-4c88-9d3e-2f4a6b8c0d12"
	filmAnswer := JSONOf(t, detailsAnswer(finding.Details{Film: &finding.Film{
		Entry: finding.Entry{ID: filmID, Name: "The Quiet Coast"}, Enrichment: collection.Enrichment{Facts: facts},
	}}))
	if filmAnswer["description"] != "A synopsis." || filmAnswer["rating"] != 7.8 {
		t.Errorf("enriched film answer = %v", filmAnswer)
	}
	if _, present := filmAnswer["still"]; present {
		t.Error("a film answer carries a still")
	}
	plainFilm := JSONOf(t, detailsAnswer(finding.Details{Film: &finding.Film{Entry: finding.Entry{ID: filmID, Name: "Old Film"}}}))
	for _, field := range []string{"description", "genres", "director", "cast", "rating", "studio", "still"} {
		if _, present := plainFilm[field]; present {
			t.Errorf("an unenriched film answer carries %s: %v", field, plainFilm)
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
	plainEpisode := JSONOf(t, detailsAnswer(finding.Details{Episode: &finding.EpisodeDetails{
		Episode: finding.Episode{ID: episodeID, ShowName: "The Harbour"},
	}}))
	for _, field := range []string{"description", "genres", "director", "cast", "rating", "studio", "still"} {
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
}

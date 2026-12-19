package contract

import (
	"encoding/json"
	"io/fs"
	"slices"
	"testing"

	"jellyscale/internal/collection"
)

// The Track schema publishes derived and derivedFrom without requiring them, and
// a track the server lists today carries neither, so an answer is unchanged and
// a client built against the older fragment still accepts it.
func TestDerivedTrackFieldsAreOptionalAndAbsentOnListedTracks(t *testing.T) {
	data, err := fs.ReadFile(fragments, "v1/finding.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string       `json:"required"`
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	track, found := document.Components.Schemas["Track"]
	if !found {
		t.Fatal("the finding fragment has no Track schema")
	}
	fields := []string{"derived", "derivedFrom"}
	for _, name := range fields {
		if _, found := track.Properties[name]; !found {
			t.Errorf("getTitle's Track schema does not publish %s", name)
		}
		if slices.Contains(track.Required, name) {
			t.Errorf("getTitle requires %s; an old client could not ignore it", name)
		}
	}

	for name, listed := range map[string]collection.Track{
		"audio":            {Kind: "audio", Codec: "aac"},
		"text subtitle":    {Kind: "subtitle", Codec: "subrip", Text: true},
		"picture subtitle": {Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true},
	} {
		answer := JSONOf(t, trackOf(listed))
		for _, field := range fields {
			if value, found := answer[field]; found {
				t.Errorf("a listed %s track carries %s: %v", name, field, value)
			}
		}
	}
}

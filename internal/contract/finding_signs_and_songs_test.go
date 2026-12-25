package contract

import (
	"encoding/json"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
)

func TestSignsAndSongsFieldIsOptionalInTheContract(t *testing.T) {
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
				} `json:"properties"`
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
	if slices.Contains(track.Required, "signsAndSongs") {
		t.Errorf("getTitle requires signsAndSongs; an old client could not ignore it")
	}
	prop, ok := track.Properties["signsAndSongs"]
	if !ok {
		t.Fatal("getTitle's Track schema does not publish signsAndSongs")
	}
	for _, phrase := range []string{"Present and true", "Absent on every other track"} {
		if !strings.Contains(prop.Description, phrase) {
			t.Errorf("the signsAndSongs description omits %q: %q", phrase, prop.Description)
		}
	}
}

func TestSignsAndSongsOnGetTitleTracks(t *testing.T) {
	cases := []struct {
		name  string
		track collection.Track
		want  bool
	}{
		{"signs and songs subtitle", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "Signs & Songs"}, true},
		{"signs slash songs subtitle", collection.Track{Kind: "subtitle", Codec: "ass", Text: true, Title: "Signs/Songs"}, true},
		{"signs only subtitle", collection.Track{Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Title: "Signs only"}, true},
		{"songs and signs subtitle", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "Songs & Signs"}, true},
		{"signs subtitle", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "Signs"}, true},
		{"songs subtitle", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "Songs"}, true},
		{"forced slash signs subtitle", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "Forced / Signs"}, true},
		{"plain subtitle", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "English"}, false},
		{"dialogue and signs compound", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "Dialogue & Signs"}, false},
		{"full plus signs compound", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "Full + Signs"}, false},
		{"full with signs compound", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "Full (with Signs)"}, false},
		{"non-forced subtitle", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "English (Non-Forced)"}, false},
		{"negated no signs", collection.Track{Kind: "subtitle", Codec: "subrip", Text: true, Title: "English (No Signs)"}, false},
		{"audio titled signs and songs", collection.Track{Kind: "audio", Codec: "aac", Channels: 2, Title: "Signs & Songs"}, false},
	}

	tracks := make([]collection.Track, len(cases))
	for i, tc := range cases {
		tracks[i] = tc.track
	}
	details := finding.Details{Film: &finding.Film{
		Ready:    true,
		Versions: []collection.Version{{ID: "version", State: "read", Tracks: tracks}},
	}}
	answer := JSONOf(t, detailsAnswer(details))
	versions, _ := answer["versions"].([]any)
	version, _ := versions[0].(map[string]any)
	gotTracks, _ := version["tracks"].([]any)
	if len(gotTracks) != len(cases) {
		t.Fatalf("got %d tracks, want %d", len(gotTracks), len(cases))
	}
	for i, tc := range cases {
		got, _ := gotTracks[i].(map[string]any)
		value, present := got["signsAndSongs"]
		if tc.want {
			if !present || value != true {
				t.Errorf("%s (%q): signsAndSongs = %v (present=%v), want true", tc.name, tc.track.Title, value, present)
			}
		} else if present {
			t.Errorf("%s (%q): signsAndSongs = %v, want absent", tc.name, tc.track.Title, value)
		}
	}
}

package contract

import (
	"encoding/json"
	"io/fs"
	"reflect"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/media"
)

// A track says whether its sound is the film's original only when its version
// does, and then says who says so. A dub is an answer: false is published, not
// left out as a zero value is.
func TestATrackAnswersWhetherItsSoundIsOriginalOnlyWhenTheVersionSays(t *testing.T) {
	for _, each := range []struct {
		name   string
		track  collection.Track
		said   bool
		value  bool
		source string
	}{
		{"original by the file", collection.Track{Kind: "audio", Original: media.Ptr(true), OriginalSource: "file"}, true, true, "file"},
		{"not original by the file", collection.Track{Kind: "audio", Original: media.Ptr(false), OriginalSource: "file"}, true, false, "file"},
		{"original by the provider", collection.Track{Kind: "audio", Original: media.Ptr(true), OriginalSource: "provider"}, true, true, "provider"},
		{"not original by the provider", collection.Track{Kind: "audio", Original: media.Ptr(false), OriginalSource: "provider"}, true, false, "provider"},
		{"nothing says", collection.Track{Kind: "audio", Codec: "aac"}, false, false, ""},
		{"a subtitle track", collection.Track{Kind: "subtitle", Codec: "subrip"}, false, false, ""},
	} {
		t.Run(each.name, func(t *testing.T) {
			answer := JSONOf(t, trackOf(each.track))
			original, hasOriginal := answer["original"]
			source, hasSource := answer["originalSource"]
			if hasOriginal != each.said || hasSource != each.said {
				t.Fatalf("original present %v and its source present %v, want both %v: %v", hasOriginal, hasSource, each.said, answer)
			}
			if each.said && (original != each.value || source != each.source) {
				t.Errorf("the track says original %v from %v, want %v from %s", original, source, each.value, each.source)
			}
		})
	}
}

// The answer reaches the client in getTitle's film answer, for each version's
// tracks.
func TestGetTitleAnswersWhichSoundIsOriginal(t *testing.T) {
	details := finding.Details{Film: &finding.Film{
		Ready: true,
		Versions: []collection.Version{{ID: "version", State: "read", Tracks: []collection.Track{
			{Kind: "audio", Codec: "aac", Original: media.Ptr(true), OriginalSource: "file"},
			{Kind: "audio", Codec: "aac", Original: media.Ptr(false), OriginalSource: "file"},
			{Kind: "audio", Codec: "aac"},
		}}},
	}}
	versions, _ := JSONOf(t, detailsAnswer(details))["versions"].([]any)
	if len(versions) != 1 {
		t.Fatalf("getTitle answered %d versions, want 1", len(versions))
	}
	var got []map[string]any
	tracks, _ := versions[0].(map[string]any)["tracks"].([]any)
	for _, found := range tracks {
		track, _ := found.(map[string]any)
		said := map[string]any{}
		for _, name := range []string{"original", "originalSource"} {
			if value, present := track[name]; present {
				said[name] = value
			}
		}
		got = append(got, said)
	}
	want := []map[string]any{{"original": true, "originalSource": "file"}, {"original": false, "originalSource": "file"}, {}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("getTitle's tracks say %v, want %v", got, want)
	}
}

// The published Track schema publishes both fields and requires neither, so a
// client built against the older fragment still accepts an answer.
func TestTrackOriginalFactsAreOptionalInTheContract(t *testing.T) {
	data, err := fs.ReadFile(fragments, "v1/finding.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Type any `json:"type"`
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
	for name, kind := range map[string]string{"original": "boolean", "originalSource": "string"} {
		if slices.Contains(track.Required, name) {
			t.Errorf("getTitle requires %s; an old client could not ignore it", name)
		}
		if got := track.Properties[name].Type; got != kind {
			t.Errorf("the Track schema publishes %s as %v, want %q", name, got, kind)
		}
	}
}

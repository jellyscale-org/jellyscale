package contract

import (
	"reflect"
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
	versions, _ := JSONOf(t, detailsAnswer(details, nil))["versions"].([]any)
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

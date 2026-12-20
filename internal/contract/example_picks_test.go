package contract

import (
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// An answer example that confirms a track pick gives the app a way to play it.
// One that confirms a pick it cannot deliver stops the start, so a client built
// from the examples never takes a confirmed pick for one it may leave unplayed.
func TestJoinRefusesAnExampleThatConfirmsAPickItCannotDeliver(t *testing.T) {
	published := fragmentsForTest(t)
	data, err := fs.ReadFile(fragments, "v1/playback.json")
	if err != nil {
		t.Fatal(err)
	}
	published["v1/playback.json"] = &fstest.MapFile{Data: data}
	if _, err := join(published); err != nil {
		t.Fatalf("the published fragments do not join: %v", err)
	}

	for _, broken := range []struct {
		name, example, list string
		change              func(track map[string]any)
	}{
		{"a confirmed subtitle listed unavailable", "hls", "subtitles", func(track map[string]any) {
			track["delivery"], track["reason"] = "unavailable", "not-yet"
			delete(track, "link")
		}},
		{"a confirmed WebVTT subtitle without its link", "re-encoded", "subtitles", func(track map[string]any) { delete(track, "link") }},
		{"a confirmed in-file sound without its place", "file", "audio", func(track map[string]any) { track["fileOrder"] = nil }},
	} {
		t.Run(broken.name, func(t *testing.T) {
			_, err := join(withAnswerExample(t, published, broken.example, broken.list, broken.change))
			if err == nil || !strings.Contains(err.Error(), "startPlayback") {
				t.Fatalf("join returned %v, want a refusal naming startPlayback", err)
			}
		})
	}
}

// A subtitle delivered as bitmap cues plays from its link, as a WebVTT one does, so
// an answer that confirms one gives the link and an answer that leaves it out is refused.
func TestAConfirmedBitmapCueSubtitleNeedsItsLink(t *testing.T) {
	answer := func(link string) map[string]any {
		track := map[string]any{"trackId": "film.2", "delivery": "bitmap-cues", "fileOrder": nil, "reason": nil}
		if link != "" {
			track["link"] = link
		}
		return map[string]any{"selectedSubtitleTrackId": "film.2", "subtitles": []any{track}}
	}
	if err := checkPicks(answer("/api/stream/v1/playbacks/link/subtitles/film.2/bitmap/manifest.json")); err != nil {
		t.Errorf("a confirmed bitmap-cues subtitle with its link was refused: %v", err)
	}
	if err := checkPicks(answer("")); err == nil {
		t.Error("a confirmed bitmap-cues subtitle without its link passed")
	}
}

// withAnswerExample is the published fragments with the first track of list in
// startPlayback's answer example changed.
func withAnswerExample(t *testing.T, published fstest.MapFS, example, list string, change func(map[string]any)) fstest.MapFS {
	t.Helper()
	const name = "v1/playback.json"
	source := cloneFragments(t, published)
	var document map[string]any
	if err := json.Unmarshal(source[name].Data, &document); err != nil {
		t.Fatal(err)
	}
	path := []string{"paths", "/api/{version}/playbacks", "post", "responses", "201", "content", "application/json", "examples", example, "value"}
	node := document
	for _, key := range path {
		next, ok := node[key].(map[string]any)
		if !ok {
			t.Fatalf("the published startPlayback answer has no %s", strings.Join(path, "."))
		}
		node = next
	}
	tracks, _ := node[list].([]any)
	if len(tracks) == 0 {
		t.Fatalf("the %s example lists no %s", example, list)
	}
	change(tracks[0].(map[string]any))
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	source[name] = &fstest.MapFile{Data: data}
	return source
}

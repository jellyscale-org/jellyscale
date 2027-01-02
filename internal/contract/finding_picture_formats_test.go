package contract

import (
	"encoding/json"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
)

// A film or episode in a list names each size and range it is held in, names
// what Dolby Vision shows without it, and says nothing where nothing is known.
func TestACardNamesThePictureFormatsItIsHeldIn(t *testing.T) {
	formats := []finding.PictureFormat{
		{Size: "4k", HDR: "hdr10", OverServerLimit: true},
		{Size: "1080p", HDR: "dolby-vision", WithoutDolbyVision: "none"},
	}
	const want = `[{"size":"4k","hdr":"hdr10","overServerLimit":true},{"size":"1080p","hdr":"dolby-vision","withoutDolbyVision":"none"}]`
	season := finding.Season{ID: "season", Number: 1, Episodes: []finding.Episode{{ID: "held", PictureFormats: formats}, {ID: "unknown"}}}

	read := func(answer any) string {
		t.Helper()
		body, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		var card struct {
			PictureFormats json.RawMessage `json:"pictureFormats"`
		}
		if err := json.Unmarshal(body, &card); err != nil {
			t.Fatal(err)
		}
		return string(card.PictureFormats)
	}
	episodes := detailsAnswer(finding.Details{Season: &finding.SeasonDetails{Season: season}}, nil).(seasonDetails).Episodes
	for what, got := range map[string]string{
		"a film":           read(filmOf(finding.Entry{ID: "film", PictureFormats: formats})),
		"a season's entry": read(episodes[0]),
		"an episode":       read(episodeOf(season.Episodes[0])),
	} {
		if got != want {
			t.Errorf("%s gives %s, want %s", what, got, want)
		}
	}
	for what, got := range map[string]string{
		"a film":     read(filmOf(finding.Entry{ID: "film"})),
		"an episode": read(episodes[1]),
		"a show":     read(showOf(finding.Entry{ID: "show", PictureFormats: formats})),
	} {
		if got != "" {
			t.Errorf("%s gives %s, want no field", what, got)
		}
	}

	// A title's version over the server's limit says so; another says nothing.
	versions, _ := JSONOf(t, detailsAnswer(finding.Details{Film: &finding.Film{Versions: []collection.Version{
		{ID: "large", State: "read", OverServerLimit: true}, {ID: "fits", State: "read"},
	}}}, nil))["versions"].([]any)
	if len(versions) != 2 {
		t.Fatalf("versions = %v", versions)
	}
	for place, want := range []any{true, nil} {
		version, _ := versions[place].(map[string]any)
		if got := version["overServerLimit"]; got != want {
			t.Errorf("version %d says overServerLimit %v, want %v", place, got, want)
		}
	}
}

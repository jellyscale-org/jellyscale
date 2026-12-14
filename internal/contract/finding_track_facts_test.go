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

// The exact strings ffprobe 9.1 reports as a stream's profile, confirmed on
// real files (see JEL-112). A track's title is never used to guess a fact.
func TestTrackProfileAndAtmosFacts(t *testing.T) {
	for _, each := range []struct {
		name, kind, codec, profile string
		wantProfile                bool
		wantAtmos                  string // "true" or "absent"; false is never a claim.
	}{
		{"truehd atmos", "audio", "truehd", "Dolby TrueHD + Dolby Atmos", true, "true"},
		{"eac3 joc atmos", "audio", "eac3", "Dolby Digital Plus + Dolby Atmos", true, "true"},
		{"dts hd ma", "audio", "dts", "DTS-HD MA", true, "absent"},
		{"dts x", "audio", "dts", "DTS-HD MA + DTS:X", true, "absent"},
		{"dts core", "audio", "dts", "DTS-ES", true, "absent"},
		{"unknown eac3 profile", "audio", "eac3", "A profile ffmpeg does not name yet", true, "absent"},
		{"plain truehd", "audio", "truehd", "", false, "absent"},
		{"plain eac3", "audio", "eac3", "", false, "absent"},
		{"aac profile", "audio", "aac", "LC", true, "absent"},
		{"no codec", "audio", "", "", false, "absent"},
	} {
		t.Run(each.name, func(t *testing.T) {
			answer := JSONOf(t, trackOf(collection.Track{Kind: each.kind, Codec: each.codec, Profile: each.profile}))
			profile, hasProfile := answer["profile"]
			if hasProfile != each.wantProfile {
				t.Fatalf("profile %q present=%v, want %v", each.profile, hasProfile, each.wantProfile)
			}
			if each.wantProfile && profile != each.profile {
				t.Fatalf("profile is %v, want %q", profile, each.profile)
			}
			atmos, hasAtmos := answer["atmos"]
			got := "absent"
			if hasAtmos {
				got = "false"
				if atmos == true {
					got = "true"
				}
			}
			if got != each.wantAtmos {
				t.Fatalf("atmos for %q is %s, want %s", each.profile, got, each.wantAtmos)
			}
		})
	}

	t.Run("a track title is not a fact", func(t *testing.T) {
		answer := JSONOf(t, trackOf(collection.Track{Kind: "audio", Codec: "aac", Title: "English Atmos"}))
		if _, found := answer["profile"]; found {
			t.Fatalf("a title named a profile: %v", answer)
		}
		if _, found := answer["atmos"]; found {
			t.Fatalf("a title named Atmos: %v", answer)
		}
	})

	t.Run("a subtitle's profile is not an audio fact", func(t *testing.T) {
		answer := JSONOf(t, trackOf(collection.Track{Kind: "subtitle", Profile: "Dolby TrueHD + Dolby Atmos"}))
		if _, found := answer["profile"]; found {
			t.Fatalf("a subtitle carried a profile: %v", answer)
		}
		if _, found := answer["atmos"]; found {
			t.Fatalf("a subtitle carried Atmos: %v", answer)
		}
	})
}

// The published Track schema allows the two new fields but requires neither,
// so a client built against the older fragment still accepts an answer.
func TestTrackProfileAndAtmosAreOptionalInTheContract(t *testing.T) {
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
	for _, name := range []string{"profile", "atmos"} {
		if slices.Contains(track.Required, name) {
			t.Errorf("getTitle requires %s; an old client could not ignore it", name)
		}
		if _, found := track.Properties[name]; !found {
			t.Errorf("getTitle's Track schema does not publish %s", name)
		}
	}
	description := track.Properties["atmos"].Description
	for _, phrase := range []string{"Present and true", "Absent means not known to carry Atmos"} {
		if !strings.Contains(description, phrase) {
			t.Errorf("the atmos description omits %q: %q", phrase, description)
		}
	}
	if description := track.Properties["profile"].Description; !strings.Contains(description, "Reported exactly as ffprobe names") ||
		!strings.Contains(description, "changing them is a contract change") {
		t.Errorf("the profile description omits exactness or contract change: %q", description)
	}
}

// The fields reach the client in getTitle's answer, not only in a helper.
func TestGetTitleAnswersTrackProfileAndAtmos(t *testing.T) {
	details := finding.Details{Film: &finding.Film{
		Ready: true,
		Versions: []collection.Version{{ID: "version", State: "read", Tracks: []collection.Track{
			{Kind: "audio", Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos"},
		}}},
	}}
	answer := JSONOf(t, detailsAnswer(details))
	versions, _ := answer["versions"].([]any)
	if len(versions) != 1 {
		t.Fatalf("getTitle answered %d versions, want 1", len(versions))
	}
	version, _ := versions[0].(map[string]any)
	tracks, _ := version["tracks"].([]any)
	if len(tracks) != 1 {
		t.Fatalf("getTitle answered %d tracks, want 1", len(tracks))
	}
	track, _ := tracks[0].(map[string]any)
	if track["profile"] != "Dolby TrueHD + Dolby Atmos" || track["atmos"] != true {
		t.Fatalf("getTitle's track facts are %v", track)
	}
}

func JSONOf(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]any
	if err := json.Unmarshal(data, &answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

// The published getTitle example carries one of each track the client needs
// to recognise: TrueHD Atmos, E-AC-3 JOC, DTS-HD MA and a plain track with
// neither fact.
func TestGetTitleExampleShowsTrackFacts(t *testing.T) {
	data, err := fs.ReadFile(fragments, "v1/finding.json")
	if err != nil {
		t.Fatal(err)
	}
	published := string(data)
	for _, want := range []struct {
		text  string
		count int
	}{
		{`"atmos": true`, 4},
		{`"profile": "Dolby TrueHD + Dolby Atmos"`, 2},
		{`"profile": "Dolby Digital Plus + Dolby Atmos"`, 2},
		{`"profile": "DTS-HD MA"`, 2},
		{`"codec": "aac"`, 2},
	} {
		if count := strings.Count(published, want.text); count < want.count {
			t.Errorf("the getTitle examples show %s %d times, want at least %d", want.text, count, want.count)
		}
	}
}

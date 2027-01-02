package playback

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/people"
)

// The tracks that answer a kept one, best first: the very track, else those of
// its language and purpose.
func TestKeptTracksAreMatchedByLanguageAndPurpose(t *testing.T) {
	sound := func(id, language, title string) collection.Track {
		return collection.Track{ID: id, Kind: "audio", Language: language, Title: title}
	}
	subtitle := func(id, language string) collection.Track {
		return collection.Track{ID: id, Kind: "subtitle", Language: language, Text: true}
	}
	described := sound("described", "eng", "")
	described.AudioDescription = true
	picture, deaf, forced := subtitle("picture", "eng"), subtitle("deaf", "eng"), subtitle("forced", "eng")
	picture.Text, picture.Image, deaf.HearingImpaired, forced.Forced = false, true, true, true
	remarks := subtitle("remarks", "eng")
	remarks.Commentary = true
	lines := func(id, title string) collection.Track {
		track := subtitle(id, "eng")
		track.Title, track.Commentary = title, true
		return track
	}
	version := collection.Version{ID: "version", Tracks: []collection.Track{
		sound("abroad", "por-BR", ""), sound("portuguese", "por", ""), sound("english", "eng", ""), described,
		sound("director", "eng", "Commentary by the director"), sound("cast", "eng", "Commentary by the cast\nTake two"),
		picture, deaf, subtitle("plain", "eng"), forced, remarks,
		lines("director's lines", "Commentary by the director"), lines("cast's lines", "Commentary by the cast"),
	}}
	commentary := people.KeptTrack{ID: "elsewhere", Language: "eng", Title: "Commentary by the cast\nTake one", Commentary: true}
	for name, each := range map[string]struct {
		kind string
		kept people.KeptTrack
		film bool
		want []string
	}{
		"the very track":                                {"audio", people.KeptTrack{ID: "abroad", Language: "por"}, false, []string{"abroad", "portuguese"}},
		"an exact language first":                       {"audio", people.KeptTrack{ID: "elsewhere", Language: "por"}, false, []string{"portuguese", "abroad"}},
		"no commentary or description for a main sound": {"audio", people.KeptTrack{ID: "elsewhere", Language: "eng"}, false, []string{"english"}},
		"a description":                                 {"audio", people.KeptTrack{ID: "elsewhere", Language: "eng", AudioDescription: true}, false, []string{"described"}},
		"the commentary of the same title":              {"audio", commentary, false, []string{"cast", "director"}},
		"the first commentary":                          {"audio", people.KeptTrack{ID: "elsewhere", Language: "eng", Commentary: true}, false, []string{"director", "cast"}},
		"no commentary for a film":                      {"audio", commentary, true, nil},
		"nothing of another language":                   {"audio", people.KeptTrack{ID: "elsewhere", Language: "fra"}, false, nil},
		"only the very track, unread":                   {"audio", people.KeptTrack{ID: "english"}, false, []string{"english"}},
		"nothing for an unread one not here":            {"audio", people.KeptTrack{ID: "elsewhere"}, false, nil},
		"text before pictures":                          {"subtitle", people.KeptTrack{ID: "elsewhere", Language: "eng"}, false, []string{"plain", "picture", "deaf"}},
		"for the deaf":                                  {"subtitle", people.KeptTrack{ID: "elsewhere", Language: "eng", HearingImpaired: true}, false, []string{"deaf", "plain", "picture"}},
		"forced alone":                                  {"subtitle", people.KeptTrack{ID: "elsewhere", Language: "eng", Forced: true}, false, []string{"forced"}},
		"the commentary subtitle of the same title":     {"subtitle", commentary, false, []string{"cast's lines", "remarks", "director's lines"}},
		"a subtitle id is not a sound":                  {"audio", people.KeptTrack{ID: "plain"}, false, nil},
	} {
		if got := keptTracks(Device{}, version, each.kind, each.kept, each.film); !slices.Equal(got, each.want) {
			t.Errorf("%s: %q, want %q", name, got, each.want)
		}
	}
}

// A kept Off reaches the preparation of the next episode, from the request and
// from the stored plan, so the saved language prepares nothing nobody will see.
func TestAKeptOffPreparesNoSubtitleForTheNextEpisode(t *testing.T) {
	who := Who{ProfileID: uuid.NewString()}
	asking := Request{TitleID: uuid.NewString()}.asking(who, titleKept{picks: people.TrackPicks{SubtitlesOff: true}})
	got := nextEpisodeRequestOf(who, asking, candidate{version: collection.Version{ID: uuid.NewString()}})
	if !got.subtitlesDecided || got.subtitlesWanted {
		t.Errorf("from the request: decided %v wanted %v", got.subtitlesDecided, got.subtitlesWanted)
	}
	plan, err := json.Marshal(Plan{Escalation: escalationContextOf(asking)})
	if err != nil {
		t.Fatal(err)
	}
	got = nextEpisodeRequestFromPlan(who.ProfileID, asking.TitleID, uuid.NewString(), plan, "")
	if !got.subtitlesDecided || got.subtitlesWanted {
		t.Errorf("from the plan: decided %v wanted %v", got.subtitlesDecided, got.subtitlesWanted)
	}
}

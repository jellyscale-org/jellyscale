package contract

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// fixtureCase is one row of cases.json: a request an app makes, the answer file
// that request gets, and what the app then fetches and draws.
type fixtureCase struct {
	Name   string `json:"name"`
	Answer string `json:"answer"`
	Sends  struct {
		Device *struct {
			Subtitles *struct {
				ExternalText   []string `json:"externalText"`
				ExternalBitmap []string `json:"externalBitmap"`
			} `json:"subtitles"`
		} `json:"device"`
		SubtitleTrackID string `json:"subtitleTrackId"`
	} `json:"sends"`
	UnselectedLinks bool     `json:"unselectedLinks"`
	Fetch           []string `json:"fetch"`
	ShippedFetch    []string `json:"shippedFetch"`
	Bitmap          string   `json:"bitmap"`
	Clock           []struct {
		Player     string `json:"player"`
		PositionMs int64  `json:"positionMs"`
		CueClockMs int64  `json:"cueClockMs"`
	} `json:"clock"`
	// ClockBasis says what a clock row that names a player stands on.
	ClockBasis string `json:"clockBasis"`
	Note       string `json:"note"`
}

func subtitleCases(t *testing.T) []fixtureCase {
	t.Helper()
	var index struct {
		Cases []fixtureCase `json:"cases"`
	}
	readFixture(t, "cases.json", &index)
	if len(index.Cases) == 0 {
		t.Fatal("cases.json lists no case")
	}
	return index.Cases
}

// Each answer file is what the server's own answer type writes, so a client
// built from it reads what a server will send: no field is missing, misspelt or
// null where the type omits it.
func TestSubtitleAnswersAreWhatTheServerWrites(t *testing.T) {
	for _, c := range subtitleCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			var answer playAnswer
			readFixture(t, c.Answer, &answer)
			written, err := json.Marshal(answer)
			if err != nil {
				t.Fatal(err)
			}
			var fromFile, fromType any
			if err := json.Unmarshal(fixtureFile(t, c.Answer), &fromFile); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(written, &fromType); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(fromFile, fromType) {
				t.Errorf("%s differs from what the answer type writes:\n type: %s", c.Answer, written)
			}
			if err := checkPicks(fromFile); err != nil {
				t.Error(err)
			}
		})
	}
}

// The gate: an app that sent no device.subtitles is answered as it always was, a
// link only on the track it picked and only as WebVTT, and one that listed
// bitmap-cues-png gets a picture track as bitmap cues at its own manifest. Only
// the picked track is ever WebVTT, so an app built before bitmap cues, which
// fetches every WebVTT link it is given, fetches the picked track's and nothing
// else. The offers (undeclared-none and offers-no-pick) are that rule with
// nothing picked.
func TestSubtitleAnswersFollowTheGate(t *testing.T) {
	for _, c := range subtitleCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			var answer playAnswer
			readFixture(t, c.Answer, &answer)
			declared := c.Sends.Device != nil && c.Sends.Device.Subtitles != nil
			selected := answer.SelectedSubtitleTrackID
			if c.Sends.SubtitleTrackID != selected {
				t.Errorf("the app asks for track %q and the answer confirms %q", c.Sends.SubtitleTrackID, selected)
			}
			if (answer.Delivery == "hls") != (answer.StreamStartMs != nil) {
				t.Errorf("delivery %s with streamStartMs %v: only hls has one", answer.Delivery, answer.StreamStartMs)
			}

			var fetched, shipped []string
			unselectedLinked := false
			for _, track := range answer.Subtitles {
				cues := track.Delivery == "bitmap-cues"
				if cues && (!declared || !slices.Contains(c.Sends.Device.Subtitles.ExternalBitmap, "bitmap-cues-png")) {
					t.Errorf("track %s is bitmap-cues for an app that did not list bitmap-cues-png", track.TrackID)
				}
				if cues && !strings.HasSuffix(track.Link, "/subtitles/"+track.TrackID+"/bitmap/manifest.json") {
					t.Errorf("track %s is bitmap-cues at %q", track.TrackID, track.Link)
				}
				webvtt := track.Delivery == "webvtt"
				if webvtt && track.TrackID != selected {
					t.Errorf("track %s is webvtt without being picked: an app built before bitmap cues would fetch it", track.TrackID)
				}
				if webvtt && !strings.HasSuffix(track.Link, "/subtitles/selected.vtt") {
					t.Errorf("the WebVTT track %s is at %q", track.TrackID, track.Link)
				}
				if (track.Link != "") != (cues || webvtt) {
					t.Errorf("track %s is %s with link %q: a link goes with webvtt and bitmap-cues only", track.TrackID, track.Delivery, track.Link)
				}
				// A track the player does not pick from the file has no place in it.
				placed := track.FileOrder != nil
				if placed && (answer.Delivery == "hls" || webvtt || cues) || !placed && answer.Delivery == "file" && track.Delivery == "in-file" {
					t.Errorf("track %s is %s in a %s answer, and has a fileOrder: %v", track.TrackID, track.Delivery, answer.Delivery, placed)
				}
				switch {
				case track.Link == "":
				case track.TrackID == selected:
					fetched = append(fetched, track.Link)
				default:
					unselectedLinked = true
				}
				if webvtt {
					shipped = append(shipped, track.Link)
				}
			}
			if !slices.Equal(fetched, c.Fetch) {
				t.Errorf("cases.json has the app fetch %v; the answer links the selected track at %v", c.Fetch, fetched)
			}
			// An app built before bitmap cues reads the picked track alone, and its
			// link only as WebVTT: all else in the answer is what it must ignore.
			if !slices.Equal(shipped, c.ShippedFetch) {
				t.Errorf("cases.json has an app that knows only WebVTT fetch %v; the answer gives it %v", c.ShippedFetch, shipped)
			}
			if unselectedLinked != c.UnselectedLinks || (unselectedLinked && !declared) {
				t.Errorf("unselectedLinks = %v, the answer links an unselected track: %v, the app declared: %v", c.UnselectedLinks, unselectedLinked, declared)
			}

			if c.Bitmap != "" {
				var manifest bitmapManifest
				readFixture(t, c.Bitmap+"/manifest.json", &manifest)
				if want := int((answer.LengthMs + manifest.WindowMs - 1) / manifest.WindowMs); manifest.WindowCount != want {
					t.Errorf("a film of %d ms has %d windows of %d ms, the manifest says %d", answer.LengthMs, want, manifest.WindowMs, manifest.WindowCount)
				}
				if last := manifest.Cues[len(manifest.Cues)-1]; last.EndMs > answer.LengthMs {
					t.Errorf("the last cue ends at %d ms, after the film's %d", last.EndMs, answer.LengthMs)
				}
			}
			for _, row := range c.Clock {
				if got := cueClockMs(t, answer, row.Player, row.PositionMs); got != row.CueClockMs {
					t.Errorf("%s position %d ms is %d ms on the cue clock, cases.json says %d", row.Player, row.PositionMs, got, row.CueClockMs)
				}
				if row.Player != "" && c.ClockBasis == "" {
					t.Errorf("the %s row names a player but the case does not say what it was checked on", row.Player)
				}
			}
		})
	}
}

// cueClockMs puts a player's position on the clock a manifest's times are on:
// zero at fileStartMs on the version's clock. An HLS player counts from the
// stream's start; a player of the file counts the file's own clock, as Chromium
// does, or from zero, as Firefox does.
func cueClockMs(t *testing.T, answer playAnswer, player string, positionMs int64) int64 {
	t.Helper()
	switch {
	case answer.Delivery == "hls" && player == "":
		return positionMs + *answer.StreamStartMs - answer.FileStartMs
	case answer.Delivery == "file" && player == "opens-at-fileStartMs":
		return positionMs - answer.FileStartMs
	case answer.Delivery == "file" && player == "opens-at-0":
		return positionMs
	}
	t.Fatalf("player %q of a %s delivery is not one cases.json names", player, answer.Delivery)
	return 0
}

// servedBitmapOperations is the contract as it joins once a server serves the
// bitmap operations: the published fragments, the bundle's operations beside
// them, a handler for each, and the declaration listed in startPlayback's
// optional fields.
func servedBitmapOperations(t *testing.T) (*joined, map[string]any) {
	t.Helper()
	source := fstest.MapFS{}
	names, err := fs.Glob(fragments, "v1/*.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		data, err := fs.ReadFile(fragments, name)
		if err != nil {
			t.Fatal(err)
		}
		source[name] = &fstest.MapFile{Data: data}
	}
	source["v1/bitmap.json"] = &fstest.MapFile{Data: fixtureFile(t, "bitmap-operations.json")}
	withStartPlaybackField(t, source, "device.subtitles")
	for _, id := range []string{"getPlaybackBitmapManifest", "getPlaybackBitmapWindow"} {
		register(id, func(*Server, http.ResponseWriter, *http.Request, map[string]string) {})
		t.Cleanup(func() { delete(handlers, id) })
	}
	served, err := join(source)
	if err != nil {
		t.Fatalf("the bitmap operations do not join once served: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(served.document, &document); err != nil {
		t.Fatal(err)
	}
	return served, document
}

// at is the value under the keys, each an object's.
func at(t *testing.T, value any, keys ...string) any {
	t.Helper()
	for _, key := range keys {
		object, _ := value.(map[string]any)
		next, found := object[key]
		if !found {
			t.Fatalf("no %q under %v", key, keys)
		}
		value = next
	}
	return value
}

// The two operations answer the paths an app is given, and only those: each is
// a stream operation a playback link opens, and no other operation matches.
func TestBitmapOperationsJoinAndRouteOnceServed(t *testing.T) {
	served, _ := servedBitmapOperations(t)
	const playback = "/api/stream/v1/playbacks/q3J8vX0bF2kT9mN4wZ7cH1sL6pR5yE8uA0dG3jK2nB4/subtitles/b6c1d9a2-4e8f-4a37-9b25-7c0d1e2f3a45.4/bitmap/"
	for _, want := range []struct{ id, path, window string }{
		{"getPlaybackBitmapManifest", playback + "manifest.json", ""},
		{"getPlaybackBitmapWindow", playback + "windows/12.pack", "12"},
	} {
		var matched []route
		var params map[string]string
		for _, item := range served.routes {
			if found, ok := matchPath(item.path, want.path); ok {
				matched, params = append(matched, item), found
			}
		}
		if len(matched) != 1 || matched[0].operation.OperationID != want.id {
			t.Errorf("%s matches %v, want only %s", want.path, matched, want.id)
			continue
		}
		if operation := matched[0].operation; !strings.EqualFold(matched[0].method, "get") || operation.WhoMayCall != "playback-link" || operation.ServedBy != "stream" {
			t.Errorf("%s is %s by %q, served by %q; want a GET a playback link opens, served by stream", want.id, matched[0].method, operation.WhoMayCall, operation.ServedBy)
		}
		if params["trackId"] != "b6c1d9a2-4e8f-4a37-9b25-7c0d1e2f3a45.4" || params["window"] != want.window {
			t.Errorf("%s reads %v from %s", want.id, params, want.path)
		}
	}
	if !slices.Contains(served.optionalFields["startPlayback"], "device.subtitles") {
		t.Errorf("startPlayback's optional fields are %v, want device.subtitles among them", served.optionalFields["startPlayback"])
	}
}

// The examples in the operations are the fixture files, so an app reading the
// contract and an app reading the bundle see the same manifests.
func TestBitmapOperationExamplesAreTheFixtureManifests(t *testing.T) {
	_, document := servedBitmapOperations(t)
	const manifest = "/api/stream/{version}/playbacks/{link}/subtitles/{trackId}/bitmap/manifest.json"
	for example, file := range map[string]string{"complete": "bitmap/sd/manifest.json", "progressive": "bitmap/sd/manifest-progressive.json"} {
		got := at(t, document, "paths", manifest, "get", "responses", "200", "content", "application/json", "examples", example, "value")
		var want any
		if err := json.Unmarshal(fixtureFile(t, file), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the %s example is not %s", example, file)
		}
	}
}

// An app decides to send the declaration from the identity answer. The bundle's
// example of it names only the optional fields and operations the gate concerns,
// and each is one the joined contract has.
func TestIdentityExampleIsWhatAServingServerPublishes(t *testing.T) {
	served, _ := servedBitmapOperations(t)
	var identity struct {
		Service  string `json:"service"`
		Release  string `json:"release"`
		Versions []struct {
			Version        string              `json:"version"`
			Operations     []string            `json:"operations"`
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	readFixture(t, "identity-gate-open.json", &identity)
	if identity.Service != "jellyscale" || identity.Release == "" {
		t.Errorf("identity example is service %q release %q, want jellyscale and a release", identity.Service, identity.Release)
	}
	if len(identity.Versions) != 1 || identity.Versions[0].Version != "v1" {
		t.Fatalf("identity example versions = %+v, want v1 alone", identity.Versions)
	}
	version := identity.Versions[0]
	if !slices.Contains(version.OptionalFields["startPlayback"], "device.subtitles") {
		t.Errorf("startPlayback's optional fields %v do not list device.subtitles", version.OptionalFields["startPlayback"])
	}
	for _, field := range version.OptionalFields["startPlayback"] {
		if !slices.Contains(served.optionalFields["startPlayback"], field) {
			t.Errorf("identity example lists %s, which startPlayback does not take", field)
		}
	}
	for _, id := range []string{"getPlaybackBitmapManifest", "getPlaybackBitmapWindow"} {
		if !slices.Contains(version.Operations, id) {
			t.Errorf("identity example does not list %s", id)
		}
	}
	for _, id := range version.Operations {
		if !slices.Contains(served.operations, id) {
			t.Errorf("identity example lists %s, which the contract does not have", id)
		}
	}
}

// A refusal file is the answer the contract publishes for its reason: the status
// and action the reason has, listed for the operation, with a Retry-After where
// the wait will pass.
func TestRefusalFixturesMatchThePublishedReasons(t *testing.T) {
	served, document := servedBitmapOperations(t)
	entries, err := os.ReadDir(subtitleFixtures)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "refusal-") {
			continue
		}
		checked++
		t.Run(entry.Name(), func(t *testing.T) {
			var refusal struct {
				Operation string            `json:"operation"`
				Request   string            `json:"request"`
				Status    int               `json:"status"`
				Headers   map[string]string `json:"headers"`
				Body      struct {
					Service string `json:"service"`
					Reason  string `json:"reason"`
					Action  string `json:"action"`
				} `json:"body"`
				App string `json:"app"`
			}
			readFixture(t, entry.Name(), &refusal)

			published, known := served.reasons[refusal.Body.Reason]
			if !known || refusal.Status != published.Status || refusal.Body.Action != published.Action || refusal.Body.Service != "jellyscale" {
				t.Errorf("%+v is not what the contract publishes for %s: %+v", refusal.Body, refusal.Body.Reason, published)
			}
			if (refusal.Status == http.StatusServiceUnavailable) != (refusal.Headers["Retry-After"] == "1") || len(refusal.Headers) > 1 {
				t.Errorf("headers %v: a 503 here is sent with Retry-After: 1 and nothing else is sent", refusal.Headers)
			}

			var item route
			for _, each := range served.routes {
				if each.operation.OperationID == refusal.Operation {
					item = each
				}
			}
			method, path, _ := strings.Cut(refusal.Request, " ")
			if _, ok := matchPath(item.path, path); !ok || !strings.EqualFold(method, item.method) {
				t.Errorf("request %q is not one %s answers (%s %s)", refusal.Request, refusal.Operation, item.method, item.path)
			}
			if !slices.Contains(at(t, document, "paths", item.path, item.method, "x-refusals").([]any), any(refusal.Body.Reason)) {
				t.Errorf("%s does not list %s among its refusals", refusal.Operation, refusal.Body.Reason)
			}
		})
	}
	if checked == 0 {
		t.Fatal("the bundle holds no refusal file")
	}
}

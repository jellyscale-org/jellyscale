//go:build integration

package playback_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

func (deploy *rig) titleWithQuery(titleID, rawQuery string) (answer, map[string]any) {
	deploy.t.Helper()
	path := "/api/v1/titles/" + titleID
	if rawQuery != "" {
		path += "?" + rawQuery
	}
	got := deploy.send(http.MethodGet, path, deploy.credential, nil)
	if got.status != http.StatusOK {
		deploy.t.Fatalf("GET %s: %d %s, want 200", path, got.status, got.body)
	}
	var body map[string]any
	if err := json.Unmarshal(got.body, &body); err != nil {
		deploy.t.Fatalf("GET %s: %v: %s", path, err, got.body)
	}
	return got, body
}

func versionIn(t *testing.T, details map[string]any, versionID string) map[string]any {
	t.Helper()
	versions, _ := details["versions"].([]any)
	for _, each := range versions {
		version, _ := each.(map[string]any)
		if version["id"] == versionID {
			return version
		}
	}
	t.Fatalf("getTitle has no version %s: %v", versionID, details)
	return nil
}

func sideEffectCounts(deploy *rig) map[string]int {
	deploy.t.Helper()
	return map[string]int{
		"playbacks":           deploy.count(`SELECT count(*) FROM playbacks`),
		"transcode_jobs":      deploy.count(`SELECT count(*) FROM transcode_jobs`),
		"prepared_renditions": deploy.count(`SELECT count(*) FROM prepared_renditions`),
		"playback_failures":   deploy.count(`SELECT count(*) FROM playback_failures`),
		"places":              deploy.count(`SELECT count(*) FROM places`),
		"devices":             deploy.count(`SELECT count(*) FROM devices`),
	}
}

// getTitle's optional device query answers per version from the declared
// device statement, creates no playback, reservation, job, failure record or
// place, and leaves Play authoritative.
func TestPlayableHereAnswersPerVersionAndCreatesNoWork(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Twin Signal (2004) - 720p.mkv": clip(t, ".mkv", "teal", 720),
		"Twin Signal (2004) - 480p.mp4": clip(t, ".mp4", "blue", 480),
	})
	deploy.worker.Terminate()
	titleID := deploy.filmID("Twin Signal")
	mkvID := deploy.versionOfHeight(titleID, 720)
	mp4ID := deploy.versionOfHeight(titleID, 480)
	before := sideEffectCounts(deploy)

	// Without a device query the answer is unchanged and omits playableHere.
	got, plain := deploy.titleWithQuery(titleID, "")
	if string(got.body) == "" {
		t.Fatal("no getTitle body")
	}
	for _, id := range []string{mkvID, mp4ID} {
		if _, present := versionIn(t, plain, id)["playableHere"]; present {
			t.Errorf("version %s carries playableHere without a device query", id)
		}
	}

	// A file-only player with only MP4 and H.264/AAC plays the MP4 version and
	// cannot play the Matroska version.
	safari := map[string]any{
		"delivery": []string{"file"},
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": true, "subtitles": []string{}},
		"video":    phone()["video"],
		"audio":    phone()["audio"],
	}
	query := "device=" + url.QueryEscape(asJSON(t, safari))
	_, answer := deploy.titleWithQuery(titleID, query)
	same(t, "Matroska on an MP4-only player", versionIn(t, answer, mkvID)["playableHere"],
		`{"playable":false,"reason":"device-cannot-play","action":"choose-another"}`)
	same(t, "MP4 on an MP4-only player", versionIn(t, answer, mp4ID)["playableHere"],
		`{"playable":true}`)

	// A player that lists both containers and takes HLS can play both.
	_, capable := deploy.titleWithQuery(titleID, "device="+url.QueryEscape(asJSON(t, phone())))
	same(t, "Matroska on a capable player", versionIn(t, capable, mkvID)["playableHere"], `{"playable":true}`)
	same(t, "MP4 on a capable player", versionIn(t, capable, mp4ID)["playableHere"], `{"playable":true}`)

	// An HLS-only player converts the Matroska version's file to its own
	// picture with the rest converted, so it is playable.
	hlsOnly := map[string]any{
		"delivery": []string{"hls"},
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": true, "subtitles": []string{}},
		"video":    phone()["video"],
		"audio":    phone()["audio"],
	}
	_, hlsAnswer := deploy.titleWithQuery(titleID, "device="+url.QueryEscape(asJSON(t, hlsOnly)))
	same(t, "Matroska on an HLS-only player", versionIn(t, hlsAnswer, mkvID)["playableHere"], `{"playable":true}`)

	// Malformed, repeated and non-object device values are ignored, never
	// refusing getTitle and never producing playable or cannot-play.
	for _, raw := range []string{
		"device=%25zz",
		"device=%7B",
		"device=null",
		"device=%5B%5D",
		"device=%22file%22",
		"device=%7B%22delivery%22%3A%22file%22%7D",
		query + "&device=" + url.QueryEscape(asJSON(t, safari)),
	} {
		_, body := deploy.titleWithQuery(titleID, raw)
		for _, id := range []string{mkvID, mp4ID} {
			if _, present := versionIn(t, body, id)["playableHere"]; present {
				t.Errorf("query %q produced playableHere for version %s", raw, id)
			}
		}
	}

	after := sideEffectCounts(deploy)
	for table, want := range before {
		if got := after[table]; got != want {
			t.Errorf("getTitle with device query changed %s count from %d to %d", table, want, got)
		}
	}

	// A playable answer is not a promise: Play decides again and its refusal
	// stands.
	wantRefused(t, "Play under a cap too small to hold the film",
		deploy.play(deploy.credential, map[string]any{"titleId": titleID, "versionId": mp4ID, "device": safari, "maxBitrate": 1}),
		http.StatusUnprocessableEntity, "data-cap-not-met", "choose-another")
}

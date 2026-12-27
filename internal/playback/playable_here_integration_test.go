//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection/collectiontest"
	"jellyscale/internal/testenv/servertest"
)

const (
	firefoxBrowser = "Mozilla/5.0 (X11; Linux x86_64; rv:159.0) Gecko/20100101 Firefox/159.0"
	chromeBrowser  = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/140.0.0.0 Safari/537.36"
)

type playabilityEntry struct {
	ID           string         `json:"id"`
	PlayableHere map[string]any `json:"playableHere"`
}

type playabilityAnswer struct {
	Versions []playabilityEntry `json:"versions"`
}

func (answer playabilityAnswer) entry(t *testing.T, versionID string) map[string]any {
	t.Helper()
	for _, version := range answer.Versions {
		if version.ID == versionID {
			return version.PlayableHere
		}
	}
	t.Fatalf("playability answer has no version %s: %+v", versionID, answer)
	return nil
}

func (answer playabilityAnswer) order() []string {
	ids := make([]string, 0, len(answer.Versions))
	for _, version := range answer.Versions {
		ids = append(ids, version.ID)
	}
	return ids
}

func originalRenditionJSON(delivery, codec string, width, height int) string {
	return fmt.Sprintf(`{"id":"original","delivery":%q,"picture":{"sent":"as-it-is","codec":%q,"width":%d,"height":%d,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation"}}`,
		delivery, codec, width, height)
}

func reencodedRenditionJSON(width, height, filmWidth, filmHeight int) string {
	return fmt.Sprintf(`{"id":"re-encoded-%dx%d","delivery":"hls","picture":{"sent":"re-encoded","codec":"h264","width":%d,"height":%d,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation","filmCodec":"h264","filmWidth":%d,"filmHeight":%d}}`,
		width, height, width, height, filmWidth, filmHeight)
}

func playableRenditionsJSON(renditions ...string) string {
	return `{"playable":true,"renditions":[` + strings.Join(renditions, ",") + `]}`
}

func versionIDs(versions []version) []string {
	ids := make([]string, 0, len(versions))
	for _, each := range versions {
		ids = append(ids, each.ID)
	}
	return ids
}

// postRaw sends a JSON body to a path as the signed-in device.
func (deploy *rig) postRaw(path, body string) answer {
	deploy.t.Helper()
	request, err := http.NewRequest(http.MethodPost, deploy.base+path, strings.NewReader(body))
	if err != nil {
		deploy.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+deploy.credential)
	return do(deploy.t, request)
}

// playabilityAs asks the title's playability as a player naming itself userAgent.
func (deploy *rig) playabilityAs(userAgent, titleID string, device map[string]any) playabilityAnswer {
	deploy.t.Helper()
	request, err := http.NewRequest(http.MethodPost, deploy.base+"/api/v1/titles/"+titleID+"/playability",
		strings.NewReader(asJSON(deploy.t, map[string]any{"device": device})))
	if err != nil {
		deploy.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+deploy.credential)
	if userAgent != "" {
		request.Header.Set("User-Agent", userAgent)
	}
	got := do(deploy.t, request)
	if got.status != http.StatusOK {
		deploy.t.Fatalf("getTitlePlayability for %s: %d %s, want 200", titleID, got.status, got.body)
	}
	if cache := got.header.Get("Cache-Control"); !strings.Contains(cache, "no-store") {
		deploy.t.Errorf("getTitlePlayability Cache-Control = %q, want no-store", cache)
	}
	vary := strings.ToLower(strings.Join(got.header.Values("Vary"), ", "))
	for _, want := range []string{"authorization", "cookie", "jellyscale-page-key"} {
		if !strings.Contains(vary, want) {
			deploy.t.Errorf("getTitlePlayability Vary = %q, want %q", got.header.Values("Vary"), want)
		}
	}
	var answer playabilityAnswer
	if err := json.Unmarshal(got.body, &answer); err != nil {
		deploy.t.Fatalf("getTitlePlayability answer %s: %v", got.body, err)
	}
	return answer
}

func (deploy *rig) playability(titleID string, device map[string]any) playabilityAnswer {
	deploy.t.Helper()
	return deploy.playabilityAs("", titleID, device)
}

func (deploy *rig) seasonID(showName string) string {
	deploy.t.Helper()
	var details struct {
		Seasons []struct {
			ID string `json:"id"`
		} `json:"seasons"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+deploy.showID(showName), deploy.credential, nil), http.StatusOK, &details)
	if len(details.Seasons) != 1 {
		deploy.t.Fatalf("%s has %d seasons, want 1", showName, len(details.Seasons))
	}
	return details.Seasons[0].ID
}

// text reads one text value from the installation's database.
func (deploy *rig) text(query string, args ...any) string {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	var value string
	if err := conn.QueryRow(context.Background(), query, args...).Scan(&value); err != nil {
		deploy.t.Fatalf("%s: %v", query, err)
	}
	return value
}

func sideEffectCounts(deploy *rig) map[string]int {
	deploy.t.Helper()
	return map[string]int{
		"playbacks":           deploy.count(`SELECT count(*) FROM playbacks`),
		"transcode_jobs":      deploy.count(`SELECT count(*) FROM transcode_jobs`),
		"transcode_viewers":   deploy.count(`SELECT count(*) FROM transcode_viewers`),
		"subtitle_jobs":       deploy.count(`SELECT count(*) FROM subtitle_jobs`),
		"prepared_renditions": deploy.count(`SELECT count(*) FROM prepared_renditions`),
		"playback_failures":   deploy.count(`SELECT count(*) FROM playback_failures`),
		"places":              deploy.count(`SELECT count(*) FROM places`),
		"devices":             deploy.count(`SELECT count(*) FROM devices`),
	}
}

func (deploy *rig) devicesSnapshot() string {
	deploy.t.Helper()
	return deploy.text(`SELECT COALESCE(jsonb_agg(to_jsonb(d) ORDER BY d.id)::text, '[]') FROM devices d`)
}

func assertNoSideEffects(t *testing.T, what string, before, after map[string]int) {
	t.Helper()
	for table, want := range before {
		if got := after[table]; got != want {
			t.Errorf("%s changed %s count from %d to %d", what, table, want, got)
		}
	}
}

func mp4OnlyBrowser() map[string]any {
	device := phone()
	return map[string]any{
		"delivery": []string{"file"},
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}},
		"video":    device["video"],
		"audio":    device["audio"],
	}
}

// Playability answers per ready version and creates no playback, reservation,
// job, subtitle job, rendition, failure record, place or device change, with
// the worker live and with it gone. Versions that are not ready, being checked
// or only held are omitted, and Play remains the authority for 201 and 422.
func TestPlayabilityAnswersPerVersionAndCreatesNoWork(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Twin Signal (2004)/Twin Signal (2004) - 720p.mkv":           clip(t, ".mkv", "teal", 720),
		"Twin Signal (2004)/Twin Signal (2004) - 480p.mp4":           clip(t, ".mp4", "blue", 480),
		"Solo Signal (2004).mkv":                                     clip(t, ".mkv", "green", 360),
		"Unready Tide (2004).mkv":                                    clip(t, ".mkv", "red", 360),
		"Checking Tide (2004).mkv":                                   clip(t, ".mkv", "yellow", 360),
		"Held Tide (2004).mkv":                                       clip(t, ".mkv", "maroon", 360),
		"Harbour (2012)/Season 01/Harbour (2012) S01E01 - Pilot.mkv": clip(t, ".mkv", "navy", 480),
	})
	titleID := deploy.filmID("Twin Signal")
	mkvID := deploy.versionOfHeight(titleID, 720)
	mp4ID := deploy.versionOfHeight(titleID, 480)
	safari := mp4OnlyBrowser()
	cannot := `{"playable":false,"reason":"device-cannot-play","action":"choose-another"}`

	// getTitle stays as it was: no playableHere with or without a stray query.
	for _, path := range []string{"/api/v1/titles/" + titleID, "/api/v1/titles/" + titleID + "?device=%7B%7D"} {
		got := deploy.send(http.MethodGet, path, deploy.credential, nil)
		if got.status != http.StatusOK {
			t.Fatalf("GET %s: %d %s, want 200", path, got.status, got.body)
		}
		var details struct {
			Versions []map[string]any `json:"versions"`
		}
		if err := json.Unmarshal(got.body, &details); err != nil {
			t.Fatalf("GET %s: %v: %s", path, err, got.body)
		}
		for _, version := range details.Versions {
			if _, present := version["playableHere"]; present {
				t.Errorf("GET %s carries playableHere: %v", path, version)
			}
		}
	}
	if got := deploy.send(http.MethodGet, "/api/v1/titles/"+titleID+"/playability", deploy.credential, nil); got.status != http.StatusNotFound {
		t.Errorf("GET playability: %d %s, want 404 not-offered", got.status, got.body)
	}

	// With a live worker and idle capacity, none of these asks makes work.
	liveBefore := sideEffectCounts(deploy)
	liveDevices := deploy.devicesSnapshot()

	answer := deploy.playability(titleID, safari)
	wantOrder := versionIDs(deploy.versions(titleID))
	if got := answer.order(); !slices.Equal(got, wantOrder) {
		t.Errorf("answer versions = %v, want getTitle order %v", got, wantOrder)
	}
	same(t, "Matroska on an MP4-only player", answer.entry(t, mkvID), cannot)
	same(t, "MP4 on an MP4-only player", answer.entry(t, mp4ID), playableRenditionsJSON(originalRenditionJSON("file", "h264", 852, 480)))

	capable := deploy.playability(titleID, phone())
	same(t, "Matroska on a capable player", capable.entry(t, mkvID), playableRenditionsJSON(originalRenditionJSON("file", "h264", 1280, 720)))
	same(t, "MP4 on a capable player", capable.entry(t, mp4ID), playableRenditionsJSON(originalRenditionJSON("file", "h264", 852, 480)))

	hlsOnly := with(safari, "delivery", []string{"hls"})
	hlsAnswer := deploy.playability(titleID, hlsOnly)
	same(t, "Matroska on an HLS-only player", hlsAnswer.entry(t, mkvID), playableRenditionsJSON(
		originalRenditionJSON("hls", "h264", 1280, 720),
		reencodedRenditionJSON(960, 540, 1280, 720),
		reencodedRenditionJSON(640, 360, 1280, 720),
		reencodedRenditionJSON(426, 238, 1280, 720)))

	showID := deploy.showID("Harbour")
	seasonID := deploy.seasonID("Harbour")
	episodeID := deploy.episodeIDs("Harbour")["Pilot"]
	if got := deploy.playability(showID, safari); len(got.Versions) != 0 {
		t.Errorf("show playability = %+v, want empty versions", got)
	}
	if got := deploy.playability(seasonID, safari); len(got.Versions) != 0 {
		t.Errorf("season playability = %+v, want empty versions", got)
	}
	episodeAnswer := deploy.playability(episodeID, phone())
	if got, want := episodeAnswer.order(), versionIDs(deploy.versions(episodeID)); !slices.Equal(got, want) {
		t.Errorf("episode answer versions = %v, want %v", got, want)
	}
	same(t, "episode on a capable player", episodeAnswer.entry(t, versionIDs(deploy.versions(episodeID))[0]), playableRenditionsJSON(originalRenditionJSON("file", "h264", 852, 480)))

	// A realistic browser statement with a long cannotPlay list travels in the
	// JSON body, while a body past 64 KiB and a body without device are refused.
	cannotPlay := make([]map[string]any, 0, 150)
	for index := range 150 {
		cannotPlay = append(cannotPlay, map[string]any{
			"versionId": fmt.Sprintf("5eb97db7-0e14-4f7e-a883-%012d", index),
			"trackId":   nil,
		})
	}
	realisticBody := asJSON(t, map[string]any{"device": with(safari, "cannotPlay", cannotPlay)})
	if len(realisticBody) <= 8<<10 || len(realisticBody) >= 64<<10 {
		t.Fatalf("realistic playability body is %d bytes, want between 8 KiB and 64 KiB", len(realisticBody))
	}
	realistic := deploy.postRaw("/api/v1/titles/"+titleID+"/playability", realisticBody)
	if realistic.status != http.StatusOK {
		t.Fatalf("realistic playability body: %d %s, want 200", realistic.status, realistic.body)
	}
	oversized := `{"device":` + asJSON(t, safari) + `,"pad":"` + strings.Repeat("a", 64<<10) + `"}`
	wantRefused(t, "oversized playability body", deploy.postRaw("/api/v1/titles/"+titleID+"/playability", oversized),
		http.StatusBadRequest, "invalid-request", "update-app")
	wantRefused(t, "playability body without device", deploy.postRaw("/api/v1/titles/"+titleID+"/playability", `{}`),
		http.StatusBadRequest, "invalid-request", "update-app")

	liveAfter := sideEffectCounts(deploy)
	assertNoSideEffects(t, "live-worker playability", liveBefore, liveAfter)
	if got := deploy.devicesSnapshot(); got != liveDevices {
		t.Errorf("live-worker playability changed device columns: %s\nwant %s", got, liveDevices)
	}

	// With no worker running, the states set below stay as set and asking
	// capability creates nothing either.
	deploy.worker.Terminate()
	collectiontest.Unread(t, deploy.db.Name, "Unready Tide (2004).mkv")
	collectiontest.BeingChecked(t, deploy.db.Name, "Checking Tide (2004).mkv")
	deploy.sql(`UPDATE media_sources SET state = 'held' WHERE store_key = $1`, "Held Tide (2004).mkv")

	downBefore := sideEffectCounts(deploy)
	downDevices := deploy.devicesSnapshot()

	downAnswer := deploy.playability(titleID, safari)
	same(t, "worker-down Matroska answer", downAnswer.entry(t, mkvID), cannot)
	same(t, "worker-down MP4 answer", downAnswer.entry(t, mp4ID), playableRenditionsJSON(originalRenditionJSON("file", "h264", 852, 480)))

	unreadyID := deploy.filmID("Unready Tide")
	if got := deploy.versions(unreadyID); len(got) != 1 || got[0].State == "read" {
		t.Fatalf("unready fixture versions = %+v, want one waiting version", got)
	}
	if got := deploy.playability(unreadyID, phone()); len(got.Versions) != 0 {
		t.Errorf("unready version playability = %+v, want it omitted", got)
	}
	checkingID := deploy.filmID("Checking Tide")
	if got := deploy.playability(checkingID, phone()); len(got.Versions) != 0 {
		t.Errorf("checking copy playability = %+v, want it omitted", got)
	}
	heldID := deploy.filmID("Held Tide")
	if got := deploy.versions(heldID); len(got) != 1 {
		t.Fatalf("held fixture versions = %+v, want one listed version", got)
	}
	if got := deploy.playability(heldID, phone()); len(got.Versions) != 0 {
		t.Errorf("held copy playability = %+v, want it omitted", got)
	}

	downAfter := sideEffectCounts(deploy)
	assertNoSideEffects(t, "worker-down playability", downBefore, downAfter)
	if got := deploy.devicesSnapshot(); got != downDevices {
		t.Errorf("worker-down playability changed device columns: %s\nwant %s", got, downDevices)
	}

	// Play remains authoritative: the version answered playable starts
	// directly, and the one answered cannot-play is refused 422.
	var played struct {
		ID        string `json:"id"`
		VersionID string `json:"versionId"`
		Delivery  string `json:"delivery"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "versionId": mp4ID, "device": safari}),
		http.StatusCreated, &played)
	if played.ID == "" || played.VersionID != mp4ID || played.Delivery != "file" {
		t.Errorf("Play of the playable MP4 = %+v, want a direct file playback of %s", played, mp4ID)
	}
	soloID := deploy.filmID("Solo Signal")
	wantRefused(t, "Play of a version answered cannot-play",
		deploy.play(deploy.credential, map[string]any{"titleId": soloID, "device": safari}),
		http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
}

// The playability operation reads the User-Agent as Play does: Firefox's
// late-start and late-picture MP4/MOV files are refused by both, while the
// same device naming itself Chrome plays them as they are.
func TestPlayabilityMatchesPlayForFirefoxMisreads(t *testing.T) {
	lateStart := made(t, ".mp4", "-f", "lavfi", "-i", "color=c=olive:size=320x180:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "aac", "-output_ts_offset", "2")
	latePicture := made(t, ".mp4", "-f", "lavfi", "-i", "sine=duration=4",
		"-itsoffset", "0.5", "-f", "lavfi", "-i", "color=c=purple:size=320x180:rate=24:duration=3",
		"-map", "1:v", "-map", "0:a", "-fps_mode", "vfr", "-c:v", "libvpx-vp9", "-deadline", "realtime", "-c:a", "aac")
	deploy := started(t, map[string][]byte{
		"Late Start (2004).mp4":   lateStart,
		"Late Picture (2004).mp4": latePicture,
	})
	cannot := `{"playable":false,"reason":"device-cannot-play","action":"choose-another"}`

	lateStartID := deploy.filmID("Late Start")
	lateStartVersion := deploy.onlyVersion(lateStartID).ID
	fileOnly := mp4OnlyBrowser()

	answer := deploy.playabilityAs(firefoxBrowser, lateStartID, fileOnly)
	if len(answer.Versions) != 1 || answer.Versions[0].ID != lateStartVersion {
		t.Fatalf("Firefox late-start answer = %+v, want one entry for %s", answer, lateStartVersion)
	}
	same(t, "Firefox late-start MP4 playability", answer.entry(t, lateStartVersion), cannot)
	wantRefused(t, "Play of the late-start MP4 in Firefox",
		deploy.playAs(firefoxBrowser, map[string]any{"titleId": lateStartID, "device": fileOnly}),
		http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")

	chromeAnswer := deploy.playabilityAs(chromeBrowser, lateStartID, fileOnly)
	same(t, "Chrome late-start MP4 playability", chromeAnswer.entry(t, lateStartVersion), playableRenditionsJSON(originalRenditionJSON("file", "h264", 320, 180)))
	var played struct {
		ID       string `json:"id"`
		Delivery string `json:"delivery"`
	}
	deploy.decode(deploy.playAs(chromeBrowser, map[string]any{"titleId": lateStartID, "device": fileOnly}),
		http.StatusCreated, &played)
	if played.ID == "" || played.Delivery != "file" {
		t.Errorf("Chrome Play of the late-start MP4 = %+v, want a direct file playback", played)
	}

	vp9 := map[string]any{
		"delivery": []string{"file", "hls"},
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}},
		"video": []map[string]any{
			{"codec": "vp9", "profiles": []string{"profile-0"}, "maxLevel": 62,
				"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
				"ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{}},
		},
		"audio": []map[string]any{{"codec": "aac", "maxChannels": 2}},
	}
	latePictureID := deploy.filmID("Late Picture")
	latePictureVersion := deploy.onlyVersion(latePictureID).ID

	vp9Answer := deploy.playabilityAs(firefoxBrowser, latePictureID, vp9)
	if len(vp9Answer.Versions) != 1 || vp9Answer.Versions[0].ID != latePictureVersion {
		t.Fatalf("Firefox late-picture answer = %+v, want one entry for %s", vp9Answer, latePictureVersion)
	}
	same(t, "Firefox late-picture VP9 MP4 playability", vp9Answer.entry(t, latePictureVersion), cannot)
	wantRefused(t, "Play of the late-picture VP9 MP4 in Firefox",
		deploy.playAs(firefoxBrowser, map[string]any{"titleId": latePictureID, "device": vp9}),
		http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")

	chromeVP9 := deploy.playabilityAs(chromeBrowser, latePictureID, vp9)
	same(t, "Chrome late-picture VP9 MP4 playability", chromeVP9.entry(t, latePictureVersion), playableRenditionsJSON(originalRenditionJSON("file", "vp9", 320, 180)))
}

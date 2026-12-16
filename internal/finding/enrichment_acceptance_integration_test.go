//go:build integration

package finding_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/testenv/servertest"
)

func viewerDeployment(t *testing.T) *deployment {
	t.Helper()
	deploy := newDeployment(t)
	deploy.putContent("Quiet Coast (1961).mkv", clip(t, "teal"))
	deploy.putContent("Quiet Coast (1961).jpg", picture(t, 60))
	deploy.serve()
	deploy.signIn()
	deploy.scan()
	deploy.awaitReading()
	return deploy
}

func testPlayer() map[string]any {
	return map[string]any{
		"delivery": []string{"file"},
		"file":     map[string]any{"containers": []string{"mkv", "mp4"}, "choosesAudio": true, "subtitles": []string{"subrip"}},
		"video": []map[string]any{
			{"codec": "h264", "profiles": []string{"constrained-baseline", "baseline", "main", "high", "high-4:4:4-predictive"}, "maxLevel": 52,
				"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{}},
		},
		"audio": []map[string]any{{"codec": "aac", "maxChannels": 8}},
	}
}

func postJSON(t *testing.T, base, credential, path string, body any) answer {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+path, bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	if credential != "" {
		request.Header.Set("Authorization", "Bearer "+credential)
	}
	response, err := appClient.Do(request)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return answer{status: response.StatusCode, header: response.Header, body: content}
}

func getWithHeaders(t *testing.T, base, path string, headers map[string]string) answer {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := appClient.Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return answer{status: response.StatusCode, header: response.Header, body: content}
}

// viewerPathsAnswer proves browse, getTitle and Play answer and make no
// provider calls while enrichment is off, rejected, failed or timed out.
func viewerPathsAnswer(t *testing.T, deploy *deployment, fake *fakeTMDB, filmID, wantDescription string) {
	t.Helper()
	before := fake.count()
	films := deploy.all("films", "name", "asc", 0)
	if len(films) != 1 || films[0]["id"] != filmID || films[0]["name"] != "Quiet Coast" {
		t.Errorf("browse answer = %v, want the local film", films)
	}
	details := deploy.details(filmID)
	if details["name"] != "Quiet Coast" {
		t.Errorf("getTitle name = %v", details["name"])
	}
	if wantDescription != "" && details["description"] != wantDescription {
		t.Errorf("getTitle description = %v, want %q", details["description"], wantDescription)
	}
	if wantDescription == "" {
		for _, field := range []string{"description", "genres", "director", "cast", "rating", "studio", "still"} {
			if _, present := details[field]; present {
				t.Errorf("enrichment-off getTitle carries %s: %v", field, details)
			}
		}
	}
	playability := postJSON(t, deploy.base, deploy.credential, "/api/v1/titles/"+filmID+"/playability", map[string]any{
		"device": testPlayer(),
	})
	if playability.status != http.StatusOK {
		t.Fatalf("getTitlePlayability: %d %s, want 200", playability.status, playability.body)
	}
	var playable struct {
		Versions []struct {
			PlayableHere struct {
				Playable bool `json:"playable"`
			} `json:"playableHere"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(playability.body, &playable); err != nil || len(playable.Versions) != 1 || !playable.Versions[0].PlayableHere.Playable {
		t.Errorf("getTitlePlayability answer = %s, %v; want one playable version", playability.body, err)
	}
	play := postJSON(t, deploy.base, deploy.credential, "/api/v1/playbacks", map[string]any{
		"titleId": filmID, "device": testPlayer(),
	})
	if play.status != http.StatusCreated {
		t.Fatalf("Play status = %d, body %s, want 201", play.status, play.body)
	}
	var started struct {
		ID   string `json:"id"`
		Link string `json:"link"`
	}
	if err := json.Unmarshal(play.body, &started); err != nil || started.ID == "" || !strings.HasPrefix(started.Link, "/api/stream/v1/playbacks/") {
		t.Errorf("Play answer = %s, %v", play.body, err)
	}
	if after := fake.count(); after != before {
		t.Errorf("browse/getTitle/Play made %d provider calls, want 0", after-before)
	}
}

func TestTMDBEnrichmentOffInvalidRejectedFailedAndTimedOutViewerPaths(t *testing.T) {
	t.Run("no key stays disabled and makes no calls", func(t *testing.T) {
		deploy := viewerDeployment(t)
		fake := newFakeTMDB(t)
		clock := newFakeClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
		var logs bytes.Buffer
		pool := testPool(t, deploy)
		enricher, stop := startEnricher(t, pool, deploy, fake, clock, "", &logs)
		filmID := deploy.titleID("films", "Quiet Coast", "")
		viewerPathsAnswer(t, deploy, fake, filmID, "")
		if fake.count() != 0 {
			t.Errorf("no-key enrichment made %d provider calls", fake.count())
		}
		registry := prometheus.NewPedanticRegistry()
		if err := registry.Register(enricher); err != nil {
			t.Fatal(err)
		}
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		disabled := 0.0
		for _, family := range families {
			if family.GetName() != "jellyscale_metadata_enrichment_state" {
				continue
			}
			for _, metric := range family.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "state" && label.GetValue() == "disabled" {
						disabled = metric.GetGauge().GetValue()
					}
				}
			}
		}
		if disabled != 1 {
			t.Errorf("disabled metric = %v, want 1", disabled)
		}
		stop()
	})

	for _, scenario := range []struct {
		name    string
		mode    string
		key     string
		timeout time.Duration
		failure string
		state   string
	}{
		{"invalid key 401 is unavailable", "reject", "not-a-valid-key", 5 * time.Second, "provider-rejected", "unavailable"},
		{"provider failure 503 is unavailable", "fail", "valid-key", 5 * time.Second, "provider-failed", "unavailable"},
		{"forced timeout is unavailable", "timeout", "valid-key", 40 * time.Millisecond, "timeout", "unavailable"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			deploy := viewerDeployment(t)
			fake := newFakeTMDB(t)
			fake.setMode(scenario.mode)
			clock := newFakeClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
			var logs bytes.Buffer
			pool := testPool(t, deploy)
			enricher, stop := startEnricherWithTimeout(t, pool, deploy, fake, clock, scenario.key, &logs, scenario.timeout)
			servertest.WaitUntil(t, "the recorded "+scenario.failure+" failure", func() bool {
				return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM title_enrichment
					WHERE failure_count > 0 AND last_failure = $1`, scenario.failure) > 0
			})
			servertest.WaitUntil(t, "the "+scenario.state+" enrichment state", func() bool {
				return metricState(t, enricher, scenario.state) == 1
			})
			if fake.count() == 0 {
				t.Error("the provider was never tried before checking viewer paths")
			}
			filmID := deploy.titleID("films", "Quiet Coast", "")
			viewerPathsAnswer(t, deploy, fake, filmID, "")
			stop()
		})
	}
}

// An enriched answer with only some provider fields publishes only those
// facts and no placeholder, while viewer paths still make no provider calls.
func TestTMDBEnrichmentPartialFactsAreOmitted(t *testing.T) {
	deploy := viewerDeployment(t)
	fake := newFakeTMDB(t)
	fake.setMode("partial")
	clock := newFakeClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	var logs bytes.Buffer
	pool := testPool(t, deploy)
	enricher, stop := startEnricher(t, pool, deploy, fake, clock, "valid-key", &logs)
	servertest.WaitUntil(t, "the partial film enrichment", func() bool {
		return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM title_enrichment
			WHERE facts->>'description' = 'Only a synopsis.'`) == 1
	})
	filmID := deploy.titleID("films", "Quiet Coast", "")
	details := deploy.details(filmID)
	if details["description"] != "Only a synopsis." {
		t.Errorf("partial film description = %v", details["description"])
	}
	for _, field := range []string{"genres", "director", "cast", "rating", "studio", "still"} {
		if _, present := details[field]; present {
			t.Errorf("a partial enriched film carries absent %s: %v", field, details)
		}
	}
	viewerPathsAnswer(t, deploy, fake, filmID, "Only a synopsis.")
	if state := metricState(t, enricher, "enabled"); state != 1 {
		t.Errorf("enabled metric after partial enrichment = %v, want 1", state)
	}
	stop()
}

// The public still route ignores page-key and cookie credentials, and the api
// role does not serve it.
func TestStillRouteIgnoresPageKeyAndIsNotOfferedByAPI(t *testing.T) {
	deploy := started(t)
	fake := newFakeTMDB(t)
	deploy.putContent("Harbour (2012)/Season 01/Harbour (2012) - S01E01.mkv", clip(t, "blue"))
	deploy.scan()
	stream := deploy.startStream()
	clock := newFakeClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	var logs bytes.Buffer
	pool := testPool(t, deploy)
	_, stop := startEnricher(t, pool, deploy, fake, clock, "valid-key", &logs)
	episodeID := showEpisodeID(t, deploy, deploy.titleID("shows", "Harbour", ""))
	servertest.WaitUntil(t, "the enriched episode still", func() bool {
		return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM title_enrichment
			WHERE item_id = $1::uuid AND still_key IS NOT NULL`, episodeID) == 1
	})
	stillLink, _ := deploy.details(episodeID)["still"].(string)
	if stillLink == "" {
		t.Fatal("the episode has no still link")
	}
	got := getWithHeaders(t, stream, stillLink, map[string]string{
		"Authorization": "Bearer not-a-credential", "Cookie": "jellyscale_page=not-a-key; jellyscale=not-a-session",
		"Jellyscale-Page-Key": "not-a-page-key",
	})
	if got.status != http.StatusOK || !bytes.Equal(got.body, fake.stillOne) {
		t.Errorf("public still with credentials = status %d, %d bytes", got.status, len(got.body))
	}
	refused := getAt(t, deploy.base, "", stillLink)
	if refused.status != http.StatusNotFound || !strings.Contains(string(refused.body), "not-offered") {
		t.Errorf("api role picture route = status %d body %s, want 404 not-offered", refused.status, refused.body)
	}
	stop()
}

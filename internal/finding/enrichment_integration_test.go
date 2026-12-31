//go:build integration

package finding_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

type fakeClock struct {
	nanos atomic.Int64
}

func newFakeClock(at time.Time) *fakeClock {
	clock := &fakeClock{}
	clock.nanos.Store(at.UnixNano())
	return clock
}

func (clock *fakeClock) Now() time.Time { return time.Unix(0, clock.nanos.Load()).UTC() }
func (clock *fakeClock) Add(delay time.Duration) {
	clock.nanos.Add(int64(delay))
}

type providerCall struct {
	path  string
	query map[string][]string
}

type fakeTMDB struct {
	t        *testing.T
	server   *httptest.Server
	mu       sync.Mutex
	mode     string
	requests []providerCall
	stillOne []byte
	stillTwo []byte
	// pictures are what the provider serves at a path besides the two stills, and
	// artwork the paths a title's details name, by the provider's id for it.
	pictures map[string][]byte
	artwork  map[int]providerArtwork
}

type providerArtwork struct{ poster, backdrop string }

func newFakeTMDB(t *testing.T) *fakeTMDB {
	fake := &fakeTMDB{t: t, mode: "ok", stillOne: picture(t, 25), stillTwo: picture(t, 205),
		pictures: map[string][]byte{}, artwork: map[int]providerArtwork{}}
	fake.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fake.mu.Lock()
		fake.requests = append(fake.requests, providerCall{
			path: request.URL.Path, query: request.URL.Query(),
		})
		mode := fake.mode
		fake.mu.Unlock()
		if mode == "timeout" {
			<-request.Context().Done()
			return
		}
		if strings.HasPrefix(request.URL.Path, "/image/") || strings.HasPrefix(request.URL.Path, "/backdrop/") {
			if mode == "fail" || mode == "reject" {
				writer.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch request.URL.Path {
			case "/image/still-one.png":
				writer.Header().Set("Content-Type", "image/png")
				writer.Write(fake.stillOne)
			case "/image/still-two.png":
				writer.Header().Set("Content-Type", "image/png")
				writer.Write(fake.stillTwo)
			default:
				fake.mu.Lock()
				body, named := fake.pictures[request.URL.Path]
				fake.mu.Unlock()
				if !named {
					http.NotFound(writer, request)
					return
				}
				writer.Write(body)
			}
			return
		}
		switch mode {
		case "fail":
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		case "reject":
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		query := request.URL.Query()
		switch request.URL.Path {
		case "/3/search/movie":
			switch query.Get("query") {
			case "Quiet Coast":
				io.WriteString(writer, `{"results":[{"id":11,"title":"Quiet Coast","release_date":"1961-05-01"}]}`)
			default:
				io.WriteString(writer, `{"results":[]}`)
			}
		case "/3/movie/11":
			if mode == "partial" {
				io.WriteString(writer, `{"id":11,"overview":"Only a synopsis."}`)
				return
			}
			overview := "A keeper returns to a coast lashed by storms."
			if mode == "updated" {
				overview = "A keeper returns again to a quieter coast."
			}
			fmt.Fprintf(writer, `{"id":11,"overview":%q,"genres":[{"name":"Drama"},{"name":"Mystery"}],
				"production_companies":[{"name":"Northlight"}],"vote_average":7.8,
				"credits":{"cast":[{"name":"Performer A"},{"name":"Performer B"}],
				"crew":[{"job":"Director","name":"Director A"}]}%s}`, overview, fake.artworkJSON(11))
		case "/3/search/tv":
			if query.Get("query") == "Harbour" {
				io.WriteString(writer, `{"results":[{"id":22,"name":"Harbour","first_air_date":"2012-02-01"}]}`)
			} else {
				io.WriteString(writer, `{"results":[]}`)
			}
		case "/3/tv/22":
			fmt.Fprintf(writer, `{"id":22,"overview":"A harbour town.","genres":[{"name":"Drama"}],
				"created_by":[{"name":"Creator A"},{"name":"Creator B"}],
				"production_companies":[{"name":"Harbour Works"}],"vote_average":8.4,
				"aggregate_credits":{"cast":[{"name":"Performer A"},{"name":"Performer B"}]}%s}`, fake.artworkJSON(22))
		case "/3/tv/22/season/1/episode/1":
			overview := "A storm isolates the harbour."
			still := "/still-one.png"
			if mode == "updated" {
				overview = "A storm isolates the harbour, then clears."
				still = "/still-two.png"
			}
			fmt.Fprintf(writer, `{"id":101,"overview":%q,"still_path":%q,"vote_average":8.1,
				"crew":[{"job":"Director","name":"Director B"}],
				"guest_stars":[{"name":"Performer C"},{"name":"Performer A"}]}`, overview, still)
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

// nameArtwork has the provider name a poster and a backdrop for the title it
// knows by id, and serve them. Another generation is another path, as a changed
// picture is at the provider.
func (fake *fakeTMDB) nameArtwork(id, generation int, poster, backdrop []byte) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	named := providerArtwork{
		poster:   fmt.Sprintf("/poster-%d-%d.png", id, generation),
		backdrop: fmt.Sprintf("/backdrop-%d-%d.jpg", id, generation),
	}
	fake.artwork[id] = named
	fake.pictures["/image"+named.poster] = poster
	fake.pictures["/backdrop"+named.backdrop] = backdrop
}

// artworkJSON is the picture fields a title's details carry, led by a comma, or
// nothing for a title the provider names no pictures of.
func (fake *fakeTMDB) artworkJSON(id int) string {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	named, present := fake.artwork[id]
	if !present {
		return ""
	}
	return fmt.Sprintf(`,"poster_path":%q,"backdrop_path":%q`, named.poster, named.backdrop)
}

func (fake *fakeTMDB) setMode(mode string) {
	fake.mu.Lock()
	fake.mode = mode
	fake.mu.Unlock()
}

func (fake *fakeTMDB) all() []providerCall {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return append([]providerCall(nil), fake.requests...)
}

func (fake *fakeTMDB) count() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return len(fake.requests)
}

func testPool(t *testing.T, deploy *deployment) *pgxpool.Pool {
	t.Helper()
	host, port := servertest.PostgresAddress(t)
	pool, err := pgxpool.New(context.Background(), fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		deploy.db.User, deploy.db.Password, host, port, deploy.db.Name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func startEnricher(t *testing.T, pool *pgxpool.Pool, deploy *deployment, fake *fakeTMDB, clock *fakeClock, key string, log io.Writer) (*collection.Enricher, func()) {
	t.Helper()
	return startEnricherWithTimeout(t, pool, deploy, fake, clock, key, log, 5*time.Second)
}

func startEnricherWithTimeout(t *testing.T, pool *pgxpool.Pool, deploy *deployment, fake *fakeTMDB, clock *fakeClock, key string, log io.Writer, timeout time.Duration) (*collection.Enricher, func()) {
	t.Helper()
	enricher := &collection.Enricher{
		Pool: pool, Made: store.NewPosix(deploy.made), MadeLocation: "made",
		Key: key, APIBase: fake.server.URL, ImageBase: fake.server.URL + "/image",
		BackdropBase: fake.server.URL + "/backdrop",
		HTTPClient:   fake.server.Client(), Now: clock.Now,
		Poll: time.Millisecond, Refresh: 7 * 24 * time.Hour,
		FailureBase: time.Minute, FailureMax: 24 * time.Hour,
		MinInterval: time.Nanosecond, RequestTimeout: timeout,
		Log: slog.New(slog.NewJSONHandler(log, nil)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		enricher.Run(ctx)
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the enricher did not stop")
		}
	}
	t.Cleanup(stop)
	return enricher, stop
}

func showEpisodeID(t *testing.T, deploy *deployment, showID string) string {
	t.Helper()
	var answer struct {
		Seasons []struct {
			Episodes []struct {
				ID string `json:"id"`
			} `json:"episodes"`
		} `json:"seasons"`
	}
	deploy.decode("/api/v1/titles/"+showID, &answer)
	if len(answer.Seasons) != 1 || len(answer.Seasons[0].Episodes) != 1 {
		t.Fatalf("show %s has seasons/episodes %+v, want one of each", showID, answer)
	}
	return answer.Seasons[0].Episodes[0].ID
}

func metricState(t *testing.T, enricher *collection.Enricher, state string) float64 {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	if err := registry.Register(enricher); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "jellyscale_metadata_enrichment_state" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "state" && label.GetValue() == state {
					return metric.GetGauge().GetValue()
				}
			}
		}
	}
	return 0
}

func TestTMDBEnrichmentFillsGetTitleAndServesVersionedPublicStills(t *testing.T) {
	deploy := started(t)
	const key = "tmdb-test-key-secret-4f8a2c"
	fake := newFakeTMDB(t)
	deploy.putContent("Quiet Coast (1961).mkv", clip(t, "red"))
	deploy.putContent("Quiet Coast (1961).jpg", picture(t, 60))
	deploy.putContent("Bare Field (2000).mkv", clip(t, "yellow"))
	deploy.putContent("Harbour (2012)/Season 01/Harbour (2012) - S01E01.mkv", clip(t, "blue"))
	deploy.scan()
	stream := deploy.startStream()

	filmID := deploy.titleID("films", "Quiet Coast", "")
	bareID := deploy.titleID("films", "Bare Field", "")
	showID := deploy.titleID("shows", "Harbour", "")
	episodeID := showEpisodeID(t, deploy, showID)
	posterBefore := deploy.posterOf("films", filmID)
	filmWideBefore := deploy.wideOf("films", filmID)

	pool := testPool(t, deploy)
	clock := newFakeClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	var logs bytes.Buffer
	enricher, stop := startEnricher(t, pool, deploy, fake, clock, key, &logs)

	servertest.WaitUntil(t, "the enriched film, no-match film, show and episode", func() bool {
		return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM title_enrichment e
			JOIN items i ON i.id = e.item_id
			WHERE (i.kind = 'film' AND e.fetched_at IS NOT NULL) OR (i.kind = 'episode' AND e.still_key IS NOT NULL)`) == 3
	})
	servertest.WaitUntil(t, "the enabled enricher state", func() bool {
		return metricState(t, enricher, "enabled") == 1
	})

	// Film facts reach getTitle; absent facts on an unmatched film are omitted,
	// and local poster and wide picture facts are unchanged.
	film := deploy.details(filmID)
	if film["description"] != "A keeper returns to a coast lashed by storms." {
		t.Errorf("film description = %v", film["description"])
	}
	if got, ok := film["genres"].([]any); !ok || len(got) != 2 || got[0] != "Drama" || got[1] != "Mystery" {
		t.Errorf("film genres = %v", film["genres"])
	}
	if film["director"] != "Director A" || film["rating"] != 7.8 || film["studio"] != "Northlight" {
		t.Errorf("film facts = %v", film)
	}
	if got, ok := film["cast"].([]any); !ok || len(got) != 2 || got[0] != "Performer A" {
		t.Errorf("film cast = %v", film["cast"])
	}
	for _, field := range []string{"creator", "still"} {
		if _, present := film[field]; present {
			t.Errorf("a film's details carry %s: %v", field, film)
		}
	}
	if got := deploy.posterOf("films", filmID); got != posterBefore {
		t.Errorf("enrichment changed the local poster link from %q to %q", posterBefore, got)
	}
	if got := asJSON(t, deploy.wideOf("films", filmID)); got != asJSON(t, filmWideBefore) {
		t.Errorf("enrichment changed the local wide picture from %v to %v", filmWideBefore, deploy.wideOf("films", filmID))
	}
	bare := deploy.details(bareID)
	for _, field := range []string{"description", "genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := bare[field]; present {
			t.Errorf("an unmatched film carries %s: %v", field, bare)
		}
	}

	// A show carries its own TMDB facts, including creator, and omits
	// director and still.
	show := deploy.details(showID)
	if show["description"] != "A harbour town." || show["creator"] != "Creator A, Creator B" ||
		show["rating"] != 8.4 || show["studio"] != "Harbour Works" {
		t.Errorf("show facts = %v", show)
	}
	if got, ok := show["genres"].([]any); !ok || len(got) != 1 || got[0] != "Drama" {
		t.Errorf("show genres = %v", show["genres"])
	}
	if got, ok := show["cast"].([]any); !ok || len(got) != 2 || got[0] != "Performer A" || got[1] != "Performer B" {
		t.Errorf("show cast = %v", show["cast"])
	}
	for _, field := range []string{"director", "still"} {
		if _, present := show[field]; present {
			t.Errorf("a show's details carry %s: %v", field, show)
		}
	}

	// An episode inherits the show's genres, studio and cast and publishes its
	// own facts and versioned still link, without the show's creator.
	episode := deploy.details(episodeID)
	if episode["description"] != "A storm isolates the harbour." || episode["director"] != "Director B" ||
		episode["rating"] != 8.1 || episode["studio"] != "Harbour Works" {
		t.Errorf("episode facts = %v", episode)
	}
	if _, present := episode["creator"]; present {
		t.Errorf("an episode's details carry creator: %v", episode)
	}
	if got, ok := episode["cast"].([]any); !ok || len(got) != 3 || got[0] != "Performer A" || got[1] != "Performer B" || got[2] != "Performer C" {
		t.Errorf("episode cast = %v", episode["cast"])
	}
	stillLink, _ := episode["still"].(string)
	wantStillPrefix := "/api/stream/v1/pictures/" + episodeID + "/still/"
	if !strings.HasPrefix(stillLink, wantStillPrefix) || len(strings.TrimPrefix(stillLink, wantStillPrefix)) != 43 {
		t.Fatalf("episode still link = %q, want a versioned still path", stillLink)
	}
	still := getAt(t, stream, "", stillLink)
	if still.status != http.StatusOK || !bytes.Equal(still.body, fake.stillOne) || still.header.Get("Content-Type") != "image/png" {
		t.Fatalf("GET still: status %d type %q body %d bytes, want the cached png", still.status, still.header.Get("Content-Type"), len(still.body))
	}
	// The show page's row for the episode gives what its own details give.
	listed := objects(t, objects(t, show, "seasons")[0], "episodes")
	if len(listed) == 0 || listed[0]["id"] != episodeID || listed[0]["still"] != stillLink || listed[0]["description"] != episode["description"] {
		t.Errorf("the show lists the episode as %s, want the still %q and its description", asJSON(t, listed), stillLink)
	}
	// The still is public and reads no credential.
	if withCredential := getAt(t, stream, "not-a-credential", stillLink); withCredential.status != http.StatusOK || !bytes.Equal(withCredential.body, fake.stillOne) {
		t.Errorf("a still with a credential: status %d", withCredential.status)
	}
	if got := asJSON(t, deploy.wideOf("films", filmID)); got != asJSON(t, filmWideBefore) {
		t.Errorf("enrichment changed the local wide picture from %v to %v", filmWideBefore, deploy.wideOf("films", filmID))
	}

	// Browse, getTitle and still delivery call no provider.
	before := fake.count()
	_ = deploy.all("films", "name", "asc", 0)
	_ = deploy.details(showID)
	_ = deploy.details(episodeID)
	_ = getAt(t, stream, "", stillLink)
	if after := fake.count(); after != before {
		t.Errorf("viewer paths made %d provider calls", after-before)
	}

	// Every matching request carried only enumerated local facts and the key.
	for _, call := range fake.all() {
		if !strings.HasPrefix(call.path, "/image/") && call.query["api_key"] == nil {
			t.Errorf("provider call %s carried no api key: %v", call.path, call.query)
		}
		for name := range call.query {
			switch call.path {
			case "/3/search/movie":
				if name != "query" && name != "primary_release_year" && name != "language" && name != "api_key" {
					t.Errorf("movie search sent %s: %v", name, call.query)
				}
			case "/3/search/tv":
				if name != "query" && name != "first_air_date_year" && name != "language" && name != "api_key" {
					t.Errorf("TV search sent %s: %v", name, call.query)
				}
			case "/3/movie/11", "/3/tv/22":
				if name != "append_to_response" && name != "language" && name != "api_key" {
					t.Errorf("details sent %s: %v", name, call.query)
				}
			case "/3/tv/22/season/1/episode/1":
				if name != "language" && name != "api_key" {
					t.Errorf("episode details sent %s: %v", name, call.query)
				}
			default:
				if !strings.HasPrefix(call.path, "/image/") && name != "api_key" {
					t.Errorf("unexpected provider call %s with %v", call.path, call.query)
				}
			}
		}
	}
	for _, call := range fake.all() {
		if call.path == "/3/search/movie" && (len(call.query["query"]) != 1 || call.query["query"][0] != "Quiet Coast" && call.query["query"][0] != "Bare Field") {
			t.Errorf("movie search query = %v", call.query["query"])
		}
	}

	// An outage leaves cached facts and the still link usable and reports the
	// provider unavailable; advancing past the refresh and retry lets updates
	// land and changes the still link with its bytes.
	oldStillKey := ""
	if err := pool.QueryRow(context.Background(), "SELECT still_key FROM title_enrichment WHERE item_id = $1::uuid", episodeID).Scan(&oldStillKey); err != nil {
		t.Fatal(err)
	}
	if oldStillKey == "" {
		t.Fatal("episode has no cached still key")
	}
	// A restored volume changes the file's mtime only; the content-addressed
	// still link keeps serving its cached bytes.
	stillPath := filepath.Join(deploy.made, oldStillKey)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(stillPath, later, later); err != nil {
		t.Fatal(err)
	}
	if touched := getAt(t, stream, "", stillLink); touched.status != http.StatusOK || !bytes.Equal(touched.body, fake.stillOne) {
		t.Errorf("a still after an mtime-only restore = status %d, %d bytes, want the cached still", touched.status, len(touched.body))
	}
	fake.setMode("fail")
	clock.Add(7*24*time.Hour + time.Hour)
	servertest.WaitUntil(t, "a recorded provider failure", func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM title_enrichment WHERE failure_count > 0 AND last_failure = 'provider-failed'") > 0
	})
	servertest.WaitUntil(t, "the unavailable enricher state", func() bool {
		return metricState(t, enricher, "unavailable") == 1
	})
	if got := deploy.details(episodeID); got["description"] != "A storm isolates the harbour." || got["still"] != stillLink {
		t.Errorf("an outage changed cached episode facts or still: %v", got)
	}
	if got := getAt(t, stream, "", stillLink); got.status != http.StatusOK || !bytes.Equal(got.body, fake.stillOne) {
		t.Errorf("an outage broke the cached still: status %d", got.status)
	}
	if got := deploy.details(filmID); got["description"] != "A keeper returns to a coast lashed by storms." {
		t.Errorf("an outage changed cached film facts: %v", got)
	}

	fake.setMode("updated")
	clock.Add(2 * time.Minute)
	servertest.WaitUntil(t, "refreshed episode facts and still", func() bool {
		return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM title_enrichment e
			JOIN items i ON i.id = e.item_id
			WHERE i.kind = 'episode' AND e.still_key IS NOT NULL
				AND e.facts->>'description' = 'A storm isolates the harbour, then clears.'`) == 1
	})
	updatedEpisode := deploy.details(episodeID)
	newLink, _ := updatedEpisode["still"].(string)
	if newLink == "" || newLink == stillLink || updatedEpisode["director"] != "Director B" {
		t.Fatalf("updated episode still/facts = %v, old link %q", updatedEpisode, stillLink)
	}
	if got := getAt(t, stream, "", newLink); got.status != http.StatusOK || !bytes.Equal(got.body, fake.stillTwo) {
		t.Errorf("updated still: status %d, body matches %v", got.status, bytes.Equal(got.body, fake.stillTwo))
	}
	wantRefused(t, "the retired still link", getAt(t, stream, "", stillLink), http.StatusNotFound, "picture-not-found", "reload")
	var newKey string
	if err := pool.QueryRow(context.Background(), "SELECT still_key FROM title_enrichment WHERE item_id = $1::uuid", episodeID).Scan(&newKey); err != nil {
		t.Fatal(err)
	}
	if newKey == oldStillKey {
		t.Errorf("changed still kept key %q", newKey)
	}
	servertest.WaitUntil(t, "the retired still object to be deleted", func() bool {
		_, err := store.NewPosix(deploy.made).Stat(context.Background(), oldStillKey)
		return errors.Is(err, store.ErrNotFound)
	})
	servertest.WaitUntil(t, "refreshed film facts", func() bool {
		return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM title_enrichment
			WHERE item_id = $1::uuid AND facts->>'description' = 'A keeper returns again to a quieter coast.'`, filmID) == 1
	})
	updatedFilm := deploy.details(filmID)
	if updatedFilm["description"] != "A keeper returns again to a quieter coast." {
		t.Errorf("refreshed film description = %v", updatedFilm["description"])
	}

	wantRefused(t, "a still for an unknown title",
		getAt(t, stream, "", "/api/stream/v1/pictures/00000000-0000-4000-8000-000000000000/still/"+strings.Repeat("A", 43)),
		http.StatusNotFound, "picture-not-found", "reload")
	wantRefused(t, "a film's id naming a still",
		getAt(t, stream, "", "/api/stream/v1/pictures/"+filmID+"/still/"+strings.TrimPrefix(newLink, wantStillPrefix)),
		http.StatusNotFound, "picture-not-found", "reload")
	wantRefused(t, "a wrong still version",
		getAt(t, stream, "", wantStillPrefix+strings.Repeat("A", 43)),
		http.StatusNotFound, "picture-not-found", "reload")

	// The key never entered logs, the database or the contract. Stopping the
	// enricher first ends its writes to the log buffer.
	stop()
	if strings.Contains(logs.String(), key) {
		t.Errorf("the enricher's log carries the TMDB key: %s", logs.String())
	}
	if servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM title_enrichment
		WHERE COALESCE(facts::text, '') || COALESCE(last_failure, '') || COALESCE(still_location, '')
			|| COALESCE(still_key, '') || COALESCE(still_version, '') LIKE '%' || $1 || '%'`, key) != 0 {
		t.Errorf("the TMDB key was stored in title_enrichment")
	}
	contract := getAt(t, deploy.base, deploy.credential, "/api/v1/contract")
	if contract.status != http.StatusOK || strings.Contains(string(contract.body), key) {
		t.Errorf("the published contract carries the key or failed: status %d", contract.status)
	}
	for _, line := range deploy.lines {
		if strings.Contains(line, key) {
			t.Errorf("the configuration carries the key: %s", line)
		}
	}

	// Hiding the episode refuses its still without sign-in.
	deploy.remove("Harbour (2012)/Season 01/Harbour (2012) - S01E01.mkv")
	deploy.scan()
	wantRefused(t, "a hidden episode's still", getAt(t, stream, "", newLink), http.StatusNotFound, "picture-not-found", "reload")
}

type pauseStillPutStore struct {
	store.Store
	once        sync.Once
	releaseOnce sync.Once
	put         chan string
	release     chan struct{}
}

func (p *pauseStillPutStore) Put(ctx context.Context, key string, body io.Reader) error {
	if err := p.Store.Put(ctx, key, body); err != nil {
		return err
	}
	if strings.HasPrefix(key, "metadata/stills/") {
		p.once.Do(func() {
			p.put <- key
			<-p.release
		})
	}
	return nil
}

func (p *pauseStillPutStore) unblock() {
	p.releaseOnce.Do(func() { close(p.release) })
}

type deleteRecordingStore struct {
	store.Store
	mu      sync.Mutex
	deleted []string
}

func (s *deleteRecordingStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	s.deleted = append(s.deleted, key)
	s.mu.Unlock()
	return s.Store.Delete(ctx, key)
}

func (s *deleteRecordingStore) deleteCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.deleted)
}

// A sweep that lists a still while the enricher has put it but not yet named
// it in Postgres skips the in-flight object: the committed still remains and
// its public link serves it.
func TestTheAssetSweepSkipsAStillBeingPutAndServesItAfterCommit(t *testing.T) {
	deploy := started(t)
	fake := newFakeTMDB(t)
	deploy.putContent("Harbour (2012)/Season 01/Harbour (2012) - S01E01.mkv", clip(t, "blue"))
	deploy.scan()
	stream := deploy.startStream()
	showID := deploy.titleID("shows", "Harbour", "")
	episodeID := showEpisodeID(t, deploy, showID)
	pool := testPool(t, deploy)
	clock := newFakeClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	made := store.NewPosix(deploy.made)
	paused := &pauseStillPutStore{
		Store: made, put: make(chan string, 1), release: make(chan struct{}),
	}
	t.Cleanup(paused.unblock)
	enricher := &collection.Enricher{
		Pool: pool, Made: paused, MadeLocation: "made", Key: "key",
		APIBase: fake.server.URL, ImageBase: fake.server.URL + "/image",
		HTTPClient: fake.server.Client(), Now: clock.Now,
		Poll: time.Millisecond, Refresh: 7 * 24 * time.Hour,
		FailureBase: time.Minute, FailureMax: 24 * time.Hour, MinInterval: time.Nanosecond,
		Log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		enricher.Run(ctx)
	}()
	t.Cleanup(func() {
		paused.unblock()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the enricher did not stop")
		}
	})
	var putKey string
	select {
	case putKey = <-paused.put:
	case <-time.After(5 * time.Second):
		t.Fatal("the enricher never put the still")
	}
	sweepStore := &deleteRecordingStore{Store: made}
	worker := &transcode.Worker{
		Pool: pool, Sources: &library.Sources{Pool: pool, Made: "made"},
		Log:   slog.New(slog.NewJSONHandler(io.Discard, nil)),
		Media: func(string) (store.Store, error) { return sweepStore, nil },
	}
	if err := worker.Sweep(ctx); err != nil {
		t.Fatalf("sweep while the still was in flight: %v", err)
	}
	if deletes := sweepStore.deleteCount(); deletes != 0 {
		t.Errorf("the sweep attempted %d deletes while the still was in flight", deletes)
	}
	if _, err := made.Stat(context.Background(), putKey); err != nil {
		t.Fatalf("the sweep removed the in-flight still %s: %v", putKey, err)
	}
	paused.unblock()
	servertest.WaitUntil(t, "the episode still to commit", func() bool {
		return servertest.CountRows(t, deploy.db.Name,
			`SELECT count(*) FROM title_enrichment WHERE item_id = $1::uuid AND still_key = $2`, episodeID, putKey) == 1
	})
	episode := deploy.details(episodeID)
	stillLink, _ := episode["still"].(string)
	if stillLink == "" {
		t.Fatalf("the committed episode has no still link: %v", episode)
	}
	got := getAt(t, stream, "", stillLink)
	if got.status != http.StatusOK || !bytes.Equal(got.body, fake.stillOne) {
		t.Fatalf("GET committed still: status %d, body %d bytes, want the cached png", got.status, len(got.body))
	}
}

func TestUnmatchedShowOmitsFactsAndAnswers(t *testing.T) {
	deploy := started(t)
	fake := newFakeTMDB(t)
	deploy.putContent("Bare Harbour (2015)/Season 01/Bare Harbour (2015) - S01E01.mkv", clip(t, "teal"))
	deploy.scan()
	showID := deploy.titleID("shows", "Bare Harbour", "")
	pool := testPool(t, deploy)
	clock := newFakeClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	var logs bytes.Buffer
	_, stop := startEnricher(t, pool, deploy, fake, clock, "valid-key", &logs)
	servertest.WaitUntil(t, "the unmatched show attempt", func() bool {
		return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM title_enrichment
			WHERE item_id = $1::uuid AND fetched_at IS NOT NULL`, showID) == 1
	})
	stop()
	show := deploy.details(showID)
	if show["kind"] != "show" || show["id"] != showID || show["name"] != "Bare Harbour" {
		t.Fatalf("unmatched show details = %v", show)
	}
	for _, field := range []string{"description", "genres", "director", "creator", "cast", "rating", "studio", "still"} {
		if _, present := show[field]; present {
			t.Errorf("an unmatched show carries %s: %v", field, show)
		}
	}
}

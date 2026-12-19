//go:build integration

package collection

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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

const secondEpisodeID = "66666666-6666-4666-8666-666666666666"

var pictureFolders = map[string]string{"poster": "posters", "wide": "backdrops"}

type titleDetails struct{ overview, poster, backdrop string }

func (details titleDetails) json(id int) string {
	return fmt.Sprintf(`{"id":%d,"overview":%q,"poster_path":%s,"backdrop_path":%s}`,
		id, details.overview, nullable(details.poster), nullable(details.backdrop))
}

func nullable(path string) string {
	if path == "" {
		return "null"
	}
	return strconv.Quote(path)
}

// pictureProvider answers like TMDB for one film and one show, each naming a
// poster and a backdrop, and counts what it is asked for.
type pictureProvider struct {
	mu      sync.Mutex
	hits    map[string]int
	images  map[string][]byte // By request path.
	forced  map[string]int    // A request path and the status it answers with.
	asked   map[string]func() // A request path and what is done when it is asked for.
	film    titleDetails
	show    titleDetails
	noFilm  bool // The film is no longer matched.
	failing bool
}

func (provider *pictureProvider) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	path := request.URL.Path
	provider.mu.Lock()
	provider.hits[path]++
	failing, noFilm, film, show := provider.failing, provider.noFilm, provider.film, provider.show
	forced, data, whenAsked := provider.forced[path], provider.images[path], provider.asked[path]
	provider.mu.Unlock()
	if whenAsked != nil {
		whenAsked()
	}
	query := request.URL.Query().Get("query")
	switch {
	case failing:
		writer.WriteHeader(http.StatusServiceUnavailable)
	case forced != 0:
		writer.WriteHeader(forced)
	case path == "/3/search/movie" && query == "Quiet Coast" && !noFilm:
		io.WriteString(writer, `{"results":[{"id":11,"title":"Quiet Coast","release_date":"1961-01-01"}]}`)
	case path == "/3/search/tv" && query == "Harbour":
		io.WriteString(writer, `{"results":[{"id":22,"name":"Harbour","first_air_date":"2012-01-01"}]}`)
	case path == "/3/search/movie" || path == "/3/search/tv":
		io.WriteString(writer, `{"results":[]}`)
	case path == "/3/movie/11":
		io.WriteString(writer, film.json(11))
	case path == "/3/tv/22":
		io.WriteString(writer, show.json(22))
	case strings.HasPrefix(path, "/3/tv/22/season/1/episode/"):
		io.WriteString(writer, `{"id":101,"overview":"An episode."}`)
	case data != nil:
		writer.Write(data)
	default:
		http.NotFound(writer, request)
	}
}

func (provider *pictureProvider) change(edit func(*pictureProvider)) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	edit(provider)
}

func (provider *pictureProvider) count(path string) int {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return provider.hits[path]
}

type pictureRig struct {
	t        *testing.T
	pool     *pgxpool.Pool
	database servertest.Database
	provider *pictureProvider
	made     store.Store
	folder   string
	clock    time.Time
	enricher *Enricher
	logged   strings.Builder

	filmPoster, filmBackdrop, showPoster, showBackdrop []byte
}

// The four pictures a first enrichment asks for.
var pictureRequests = []string{
	"/image/film-poster.png", "/backdrop/film-backdrop.png", "/image/show-poster.png", "/backdrop/show-backdrop.png",
}

func newPictureRig(t *testing.T) *pictureRig {
	t.Helper()
	pool, database := openEnrichmentPool(t)
	insertShowEpisodeItems(t, pool)
	if _, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, parent_id, name, year, season, episode, created)
		VALUES ($1, 'film', NULL, 'Quiet Coast', 1961, NULL, NULL, 4)`, testFilmID); err != nil {
		t.Fatal(err)
	}
	rig := &pictureRig{
		t: t, pool: pool, database: database, folder: t.TempDir(), clock: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
		filmPoster: sizedPNG(t, 20, 30, 10), filmBackdrop: sizedPNG(t, 32, 18, 20),
		showPoster: sizedPNG(t, 20, 30, 30), showBackdrop: sizedPNG(t, 32, 18, 40),
	}
	rig.made = store.NewPosix(rig.folder)
	rig.provider = &pictureProvider{
		hits: map[string]int{}, forced: map[string]int{}, asked: map[string]func(){},
		images: map[string][]byte{
			"/image/film-poster.png":      rig.filmPoster,
			"/backdrop/film-backdrop.png": rig.filmBackdrop,
			"/image/show-poster.png":      rig.showPoster,
			"/backdrop/show-backdrop.png": rig.showBackdrop,
		},
		film: titleDetails{"First overview.", "/film-poster.png", "/film-backdrop.png"},
		show: titleDetails{"A show.", "/show-poster.png", "/show-backdrop.png"},
	}
	server := httptest.NewServer(rig.provider)
	t.Cleanup(server.Close)
	rig.enricher = &Enricher{
		Pool: pool, Made: rig.made, MadeLocation: "made", Key: "key",
		APIBase: server.URL, ImageBase: server.URL + "/image", BackdropBase: server.URL + "/backdrop",
		HTTPClient: server.Client(), Now: func() time.Time { return rig.clock },
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
		MinInterval: time.Nanosecond, RequestTimeout: 5 * time.Second,
		Log: slog.New(slog.NewJSONHandler(&rig.logged, nil)),
	}
	return rig
}

func (rig *pictureRig) advance(by time.Duration) { rig.clock = rig.clock.Add(by) }

// drain enriches whatever is due until nothing is, or a failure stops it.
func (rig *pictureRig) drain() {
	rig.t.Helper()
	for range 10 {
		if !rig.step() {
			return
		}
	}
	rig.t.Fatal("the enricher still had work after ten steps")
}

// step runs one enrichment and says whether it did work.
func (rig *pictureRig) step() bool {
	rig.t.Helper()
	worked, err := rig.enricher.runOnce(context.Background())
	if err != nil {
		rig.t.Fatalf("runOnce: %v", err)
	}
	return worked
}

func (rig *pictureRig) wantHits(path string, want int) {
	rig.t.Helper()
	if got := rig.provider.count(path); got != want {
		rig.t.Errorf("the provider was asked for %s %d times, want %d", path, got, want)
	}
}

type pictureRow struct {
	path, location, key, sha string
	width, height            int
	fetchedAt                time.Time
}

func (rig *pictureRig) pictures(itemID string) map[string]pictureRow {
	rig.t.Helper()
	rows, err := rig.pool.Query(context.Background(), `SELECT kind, provider_path, location, key, sha256, width, height, fetched_at
		FROM title_provider_pictures WHERE item_id = $1::uuid`, itemID)
	if err != nil {
		rig.t.Fatal(err)
	}
	defer rows.Close()
	found := map[string]pictureRow{}
	for rows.Next() {
		var kind string
		var row pictureRow
		if err := rows.Scan(&kind, &row.path, &row.location, &row.key, &row.sha, &row.width, &row.height, &row.fetchedAt); err != nil {
			rig.t.Fatal(err)
		}
		found[kind] = row
	}
	if err := rows.Err(); err != nil {
		rig.t.Fatal(err)
	}
	return found
}

func pictureKey(itemID, kind string, data []byte) string {
	return "metadata/" + pictureFolders[kind] + "/" + itemID + "/" + hashHex(data) + ".png"
}

// wantPicture checks a cached provider picture: its row says what the provider
// named and when it was fetched, and the made location holds exactly its bytes.
func (rig *pictureRig) wantPicture(itemID, kind, providerPath string, data []byte, width, height int, fetched time.Time) {
	rig.t.Helper()
	row, ok := rig.pictures(itemID)[kind]
	if !ok {
		rig.t.Errorf("%s has no cached %s", itemID, kind)
		return
	}
	key := pictureKey(itemID, kind, data)
	if row.path != providerPath || row.location != "made" || row.key != key || row.sha != hashHex(data) ||
		row.width != width || row.height != height || !row.fetchedAt.Equal(fetched) {
		rig.t.Errorf("%s of %s = %+v, want path %q key %q sha %s %dx%d fetched %v",
			kind, itemID, row, providerPath, key, hashHex(data), width, height, fetched)
	}
	got, err := os.ReadFile(filepath.Join(rig.folder, filepath.FromSlash(key)))
	if err != nil || !bytes.Equal(got, data) {
		rig.t.Errorf("the object of the %s of %s is %d bytes (%v), want the provider's %d", kind, itemID, len(got), err, len(data))
	}
}

func (rig *pictureRig) wantNone(itemID, kind string) {
	rig.t.Helper()
	if row, ok := rig.pictures(itemID)[kind]; ok {
		rig.t.Errorf("%s still has a cached %s: %+v", itemID, kind, row)
	}
}

// wantObjects checks the made location holds these keys and nothing else, so a
// replaced or dropped picture leaves no object behind.
func (rig *pictureRig) wantObjects(keys ...string) {
	rig.t.Helper()
	listed, _, err := rig.made.List(context.Background(), "")
	if err != nil {
		rig.t.Fatal(err)
	}
	var got []string
	for _, object := range listed {
		got = append(got, object.Key)
	}
	slices.Sort(keys)
	if !slices.Equal(got, keys) {
		rig.t.Errorf("the made location holds %v, want %v", got, keys)
	}
}

func (rig *pictureRig) wantFacts(itemID, description string, failures int, lastFailure string) {
	rig.t.Helper()
	var got, last *string
	var count int
	if err := rig.pool.QueryRow(context.Background(), `SELECT facts->>'description', failure_count, last_failure
		FROM title_enrichment WHERE item_id = $1::uuid`, itemID).Scan(&got, &count, &last); err != nil {
		rig.t.Fatal(err)
	}
	if got == nil && description != "" || got != nil && *got != description || count != failures || (last == nil) != (lastFailure == "") || last != nil && *last != lastFailure {
		rig.t.Errorf("%s has facts %q, %d failures, last %q; want %q, %d, %q", itemID, orNone(got), count, orNone(last), description, failures, lastFailure)
	}
}

func orNone(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

func (rig *pictureRig) allFour() []string {
	return []string{
		pictureKey(testFilmID, "poster", rig.filmPoster), pictureKey(testFilmID, "wide", rig.filmBackdrop),
		pictureKey(testShowID, "poster", rig.showPoster), pictureKey(testShowID, "wide", rig.showBackdrop),
	}
}

// A first enrichment caches each matched film's and show's provider poster and
// backdrop once, in the made location under keys named for the title and the
// content; with them fresh a repeated run asks the provider for nothing.
func TestMatchedTitlesGetTheirProviderPicturesCachedOnce(t *testing.T) {
	rig := newPictureRig(t)
	rig.drain()
	at := rig.clock
	rig.wantPicture(testFilmID, "poster", "/film-poster.png", rig.filmPoster, 20, 30, at)
	rig.wantPicture(testFilmID, "wide", "/film-backdrop.png", rig.filmBackdrop, 32, 18, at)
	rig.wantPicture(testShowID, "poster", "/show-poster.png", rig.showPoster, 20, 30, at)
	rig.wantPicture(testShowID, "wide", "/show-backdrop.png", rig.showBackdrop, 32, 18, at)
	rig.wantObjects(rig.allFour()...)
	for _, path := range pictureRequests {
		rig.wantHits(path, 1)
	}

	total := func() (sum int) {
		for _, path := range append([]string{"/3/search/movie", "/3/movie/11", "/3/search/tv", "/3/tv/22"}, pictureRequests...) {
			sum += rig.provider.count(path)
		}
		return sum
	}
	before := total()
	rig.drain()
	if after := total(); after != before {
		t.Errorf("a run with everything fresh asked the provider %d more times", after-before)
	}
}

// A refresh inside the thirty-day renewal window keeps the pictures and
// downloads none; the first refresh past it downloads each again and dates it
// anew; one whose object is gone is downloaded at the next refresh whatever
// its age.
func TestProviderPicturesAreRenewedAfterThirtyDaysAndRestoredWhenTheirObjectIsGone(t *testing.T) {
	rig := newPictureRig(t)
	rig.drain()
	first := rig.clock

	rig.advance(29 * 24 * time.Hour)
	rig.drain()
	rig.wantHits("/3/movie/11", 2) // The facts were refreshed, so this refresh did run.
	for _, path := range pictureRequests {
		rig.wantHits(path, 1)
	}
	rig.wantPicture(testFilmID, "poster", "/film-poster.png", rig.filmPoster, 20, 30, first)
	rig.wantPicture(testShowID, "wide", "/show-backdrop.png", rig.showBackdrop, 32, 18, first)

	rig.advance(8 * 24 * time.Hour) // The refresh after day 29 falls due on day 36.
	rig.drain()
	renewed := rig.clock
	for _, path := range pictureRequests {
		rig.wantHits(path, 2)
	}
	rig.wantPicture(testFilmID, "poster", "/film-poster.png", rig.filmPoster, 20, 30, renewed)
	rig.wantPicture(testFilmID, "wide", "/film-backdrop.png", rig.filmBackdrop, 32, 18, renewed)
	rig.wantPicture(testShowID, "poster", "/show-poster.png", rig.showPoster, 20, 30, renewed)
	rig.wantPicture(testShowID, "wide", "/show-backdrop.png", rig.showBackdrop, 32, 18, renewed)
	rig.wantObjects(rig.allFour()...)

	if err := os.Remove(filepath.Join(rig.folder, filepath.FromSlash(pictureKey(testShowID, "wide", rig.showBackdrop)))); err != nil {
		t.Fatal(err)
	}
	rig.advance(8 * 24 * time.Hour)
	rig.drain()
	rig.wantHits("/backdrop/show-backdrop.png", 3)
	rig.wantHits("/image/show-poster.png", 2)
	rig.wantHits("/image/film-poster.png", 2)
	rig.wantPicture(testShowID, "wide", "/show-backdrop.png", rig.showBackdrop, 32, 18, rig.clock)
	rig.wantObjects(rig.allFour()...)
}

// When the provider names another picture the new one replaces the old and
// the old object goes; when it names none the cached picture and its object go.
func TestProviderPicturesFollowTheProvidersChoice(t *testing.T) {
	rig := newPictureRig(t)
	rig.drain()
	newFilmPoster, newShowBackdrop := sizedPNG(t, 24, 36, 50), sizedPNG(t, 40, 22, 60)
	rig.provider.change(func(provider *pictureProvider) {
		provider.film.poster, provider.film.backdrop = "/film-poster-two.png", ""
		provider.show.poster, provider.show.backdrop = "", "/show-backdrop-two.png"
		provider.images["/image/film-poster-two.png"] = newFilmPoster
		provider.images["/backdrop/show-backdrop-two.png"] = newShowBackdrop
	})
	rig.advance(8 * 24 * time.Hour)
	rig.drain()
	at := rig.clock
	rig.wantPicture(testFilmID, "poster", "/film-poster-two.png", newFilmPoster, 24, 36, at)
	rig.wantNone(testFilmID, "wide")
	rig.wantNone(testShowID, "poster")
	rig.wantPicture(testShowID, "wide", "/show-backdrop-two.png", newShowBackdrop, 40, 22, at)
	rig.wantObjects(pictureKey(testFilmID, "poster", newFilmPoster), pictureKey(testShowID, "wide", newShowBackdrop))
}

// A picture that is missing, is not an image, or is a backdrop not wider than
// tall is left out and said so; the title keeps its facts and its other
// picture and is not backed off.
func TestAnUnusableProviderPictureIsLeftOutAndTheRestIsKept(t *testing.T) {
	rig := newPictureRig(t)
	rig.provider.change(func(provider *pictureProvider) {
		provider.images["/backdrop/film-backdrop.png"] = sizedPNG(t, 18, 32, 20) // Taller than wide.
		provider.images["/image/show-poster.png"] = []byte("not an image")
		delete(provider.images, "/backdrop/show-backdrop.png") // The provider has no such file.
	})
	rig.drain()
	rig.wantPicture(testFilmID, "poster", "/film-poster.png", rig.filmPoster, 20, 30, rig.clock)
	rig.wantNone(testFilmID, "wide")
	rig.wantNone(testShowID, "poster")
	rig.wantNone(testShowID, "wide")
	rig.wantObjects(pictureKey(testFilmID, "poster", rig.filmPoster))
	rig.wantFacts(testFilmID, "First overview.", 0, "")
	rig.wantFacts(testShowID, "A show.", 0, "")
	if got := rig.enricher.stateName(); got != stateEnabled {
		t.Errorf("enrichment state = %q, want enabled", got)
	}
	if !strings.Contains(rig.logged.String(), "provider picture is unavailable") {
		t.Errorf("unusable pictures were left out without a word: %s", rig.logged.String())
	}
}

// A picture the provider no longer gives, or gives unusably, at renewal leaves
// the stored one in place and dated as it was, so it ages out rather than
// lasting; the title's facts still refresh.
func TestStoredProviderPicturesStayWhenRenewalFindsThemUnusable(t *testing.T) {
	rig := newPictureRig(t)
	rig.drain()
	first := rig.clock
	rig.provider.change(func(provider *pictureProvider) {
		provider.film.overview = "Second overview."
		provider.forced["/image/film-poster.png"] = http.StatusNotFound
		provider.images["/backdrop/show-backdrop.png"] = []byte("not an image")
	})
	rig.advance(31 * 24 * time.Hour)
	rig.drain()
	rig.wantPicture(testFilmID, "poster", "/film-poster.png", rig.filmPoster, 20, 30, first)
	rig.wantPicture(testShowID, "wide", "/show-backdrop.png", rig.showBackdrop, 32, 18, first)
	rig.wantPicture(testFilmID, "wide", "/film-backdrop.png", rig.filmBackdrop, 32, 18, rig.clock) // The usable ones renewed.
	rig.wantObjects(rig.allFour()...)
	rig.wantFacts(testFilmID, "Second overview.", 0, "")
}

// A provider failure while renewing is a failure like any other: the title
// backs off, keeps its facts and its pictures, and recovers when the provider
// does.
func TestAProviderFailureWhileRenewingBacksOffAndKeepsWhatIsCached(t *testing.T) {
	rig := newPictureRig(t)
	rig.drain()
	first := rig.clock
	rig.provider.change(func(provider *pictureProvider) {
		provider.film.overview = "Second overview."
		provider.forced["/image/film-poster.png"] = http.StatusServiceUnavailable
	})
	rig.advance(31 * 24 * time.Hour)
	failedAt := rig.clock
	rig.drain()
	rig.wantFacts(testFilmID, "First overview.", 1, "provider-failed")
	var retryAt time.Time
	if err := rig.pool.QueryRow(context.Background(), `SELECT retry_at FROM title_enrichment WHERE item_id = $1::uuid`, testFilmID).Scan(&retryAt); err != nil {
		t.Fatal(err)
	}
	if want := failedAt.Add(time.Minute); !retryAt.Equal(want) {
		t.Errorf("the film retries at %v, want %v", retryAt, want)
	}
	rig.wantPicture(testFilmID, "poster", "/film-poster.png", rig.filmPoster, 20, 30, first)
	rig.wantPicture(testFilmID, "wide", "/film-backdrop.png", rig.filmBackdrop, 32, 18, first)

	rig.provider.change(func(provider *pictureProvider) { delete(provider.forced, "/image/film-poster.png") })
	rig.advance(2 * time.Minute)
	rig.drain()
	rig.wantFacts(testFilmID, "Second overview.", 0, "")
	rig.wantPicture(testFilmID, "poster", "/film-poster.png", rig.filmPoster, 20, 30, rig.clock)
}

// The provider ceasing to match a title whose inputs are unchanged leaves its
// pictures to age out; renaming the title retires them with its facts.
func TestNoMatchKeepsPicturesForUnchangedInputsAndClearsThemWhenInputsChange(t *testing.T) {
	rig := newPictureRig(t)
	rig.drain()
	first := rig.clock
	rig.provider.change(func(provider *pictureProvider) { provider.noFilm = true })
	rig.advance(8 * 24 * time.Hour)
	rig.drain()
	rig.wantPicture(testFilmID, "poster", "/film-poster.png", rig.filmPoster, 20, 30, first)
	rig.wantPicture(testFilmID, "wide", "/film-backdrop.png", rig.filmBackdrop, 32, 18, first)

	if _, err := rig.pool.Exec(context.Background(), `UPDATE items SET name = 'Unknown Film' WHERE id = $1::uuid`, testFilmID); err != nil {
		t.Fatal(err)
	}
	rig.drain()
	rig.wantNone(testFilmID, "poster")
	rig.wantNone(testFilmID, "wide")
	rig.wantObjects(pictureKey(testShowID, "poster", rig.showPoster), pictureKey(testShowID, "wide", rig.showBackdrop))
}

// A worker that stops after a title's poster is saved and before the title is
// recorded leaves a picture no row of the title accounts for; when the provider
// then matches nothing for the title, the picture goes rather than being given
// to viewers until it expires.
func TestNoMatchRetiresPicturesSavedBeforeTheTitleWasEverRecorded(t *testing.T) {
	rig := newPictureRig(t)
	rig.step() // The episode comes first, and enriches its show; the film is left.

	stopped, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	rig.provider.change(func(provider *pictureProvider) {
		provider.asked["/backdrop/film-backdrop.png"] = stop // The worker stops as the film's backdrop is asked for.
		provider.forced["/backdrop/film-backdrop.png"] = http.StatusServiceUnavailable
	})
	if _, err := rig.enricher.runOnce(stopped); !errors.Is(err, context.Canceled) {
		t.Fatalf("the run that was to be stopped returned %v, want it cancelled", err)
	}
	rig.wantPicture(testFilmID, "poster", "/film-poster.png", rig.filmPoster, 20, 30, rig.clock)
	rig.wantNone(testFilmID, "wide")
	var recorded int
	if err := rig.pool.QueryRow(context.Background(), `SELECT count(*) FROM title_enrichment WHERE item_id = $1::uuid`, testFilmID).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded != 0 {
		t.Fatalf("the film was recorded although its worker stopped first: %d rows", recorded)
	}

	rig.provider.change(func(provider *pictureProvider) { provider.noFilm = true })
	rig.drain()
	rig.wantNone(testFilmID, "poster")
	rig.wantObjects(pictureKey(testShowID, "poster", rig.showPoster), pictureKey(testShowID, "wide", rig.showBackdrop))
	rig.wantFacts(testFilmID, "", 0, "")
}

// A show's pictures are fetched when the show is, once per show refresh, not
// once per episode that asks for the show.
func TestAShowsPicturesAreFetchedOncePerShowRefreshNotPerEpisode(t *testing.T) {
	rig := newPictureRig(t)
	if _, err := rig.pool.Exec(context.Background(), `INSERT INTO items (id, kind, parent_id, name, year, season, episode, created)
		VALUES ($1, 'episode', $2, 'Episode 2', NULL, 1, 2, 5)`, secondEpisodeID, testSeasonID); err != nil {
		t.Fatal(err)
	}
	rig.drain()
	rig.wantHits("/3/tv/22", 1)
	rig.wantHits("/image/show-poster.png", 1)
	rig.wantHits("/backdrop/show-backdrop.png", 1)

	rig.advance(31 * 24 * time.Hour)
	rig.drain()
	rig.wantHits("/3/tv/22", 2)
	rig.wantHits("/image/show-poster.png", 2)
	rig.wantHits("/backdrop/show-backdrop.png", 2)
}

type refusingStore struct{ store.Store }

func (refusingStore) Put(context.Context, string, io.Reader) error { return store.ErrFailed }

// A made location that refuses the picture is a failure to see, not a quiet
// skip: the film backs off with the reason and nothing is cached for it.
func TestAMadeLocationThatRefusesPicturesBacksTheTitleOff(t *testing.T) {
	rig := newPictureRig(t)
	rig.enricher.Made = refusingStore{rig.made}
	if rig.step() || rig.step() { // The episode fails through its show, then the film.
		t.Fatal("a title was enriched although its pictures could not be kept")
	}
	rig.wantFacts(testFilmID, "", 1, "made-store-failed")
	rig.wantNone(testFilmID, "poster")
	rig.wantNone(testFilmID, "wide")
	rig.wantObjects()
}

// While a picture is being written, before a row names it, the enricher holds
// its title's shared asset lock: the lock the sweep must win outright before it
// deletes anything of the title, so the sweep cannot take a picture that is
// about to be named.
func TestAProviderPictureIsWrittenUnderItsTitlesSharedAssetLock(t *testing.T) {
	rig := newPictureRig(t)
	paused := &pausingPutStore{Store: rig.made, reached: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(paused.unblock)
	rig.enricher.Made = paused
	paused.arm()
	done := make(chan bool, 1)
	go func() { done <- rig.step() }() // The episode comes first, and enriches its show's pictures.
	select {
	case <-paused.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the enrichment never wrote a picture")
	}
	conn, err := openSecondPool(t, rig.database).Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var taken bool
	if err := conn.QueryRow(context.Background(), `SELECT pg_try_advisory_lock(hashtextextended('asset:' || $1, 0))`, testShowID).Scan(&taken); err != nil {
		t.Fatal(err)
	}
	if taken {
		conn.Exec(context.Background(), `SELECT pg_advisory_unlock_all()`) //nolint:errcheck
		t.Error("the show's asset lock was free while its picture was being written")
	}
	paused.unblock()
	select {
	case worked := <-done:
		if !worked {
			t.Error("the enrichment that wrote the picture did no work")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the enrichment did not finish once the store was released")
	}
}

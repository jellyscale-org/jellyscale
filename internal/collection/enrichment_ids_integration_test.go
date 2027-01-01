//go:build integration

package collection

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
)

type idRig struct {
	t        *testing.T
	pool     *pgxpool.Pool
	filmsDir string
	madeDir  string
	made     store.Store
	scanner  *Scanner
	enricher *Enricher
	logs     *bytes.Buffer
	clock    time.Time
	mu       sync.Mutex
	paths    []string
	poster11 []byte
	poster22 []byte
	poster33 []byte
	wide11   []byte
	wide22   []byte
	wide33   []byte
	still100 []byte
	still200 []byte
	still300 []byte
}

func solidPNG(t *testing.T, width, height int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newIDRig(t *testing.T) *idRig {
	t.Helper()
	pool, _ := openEnrichmentPool(t)
	filmsDir := t.TempDir()
	madeDir := t.TempDir()
	made := store.NewPosix(madeDir)
	rig := &idRig{
		t:        t,
		pool:     pool,
		filmsDir: filmsDir,
		madeDir:  madeDir,
		made:     made,
		logs:     &bytes.Buffer{},
		clock:    time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		poster11: solidPNG(t, 20, 30, color.RGBA{R: 10, G: 20, B: 30, A: 255}),
		poster22: solidPNG(t, 20, 30, color.RGBA{R: 40, G: 50, B: 60, A: 255}),
		poster33: solidPNG(t, 20, 30, color.RGBA{R: 70, G: 80, B: 90, A: 255}),
		wide11:   solidPNG(t, 32, 18, color.RGBA{R: 11, G: 21, B: 31, A: 255}),
		wide22:   solidPNG(t, 32, 18, color.RGBA{R: 41, G: 51, B: 61, A: 255}),
		wide33:   solidPNG(t, 32, 18, color.RGBA{R: 71, G: 81, B: 91, A: 255}),
		still100: solidPNG(t, 32, 18, color.RGBA{R: 100, G: 10, B: 10, A: 255}),
		still200: solidPNG(t, 32, 18, color.RGBA{R: 10, G: 200, B: 10, A: 255}),
		still300: solidPNG(t, 32, 18, color.RGBA{R: 10, G: 10, B: 200, A: 255}),
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		rig.mu.Lock()
		rig.paths = append(rig.paths, request.URL.Path)
		rig.mu.Unlock()
		switch request.URL.Path {
		case "/3/search/movie":
			switch request.URL.Query().Get("query") {
			case "Harbour Lantern", "Glass Quay", "North Pier":
				io.WriteString(writer, `{"results":[{"id":11,"title":"`+request.URL.Query().Get("query")+`","release_date":"2001-01-01"}]}`)
			default:
				io.WriteString(writer, `{"results":[]}`)
			}
		case "/3/movie/11":
			io.WriteString(writer, `{"id":11,"title":"Auto Record","release_date":"2001-01-01","overview":"Auto facts.","poster_path":"/p11.png","backdrop_path":"/w11.png"}`)
		case "/3/movie/22":
			io.WriteString(writer, `{"id":22,"title":"Record Twenty Two","release_date":"2002-01-01","overview":"TMDB 22 facts.","poster_path":"/p22.png","backdrop_path":"/w22.png"}`)
		case "/3/movie/33":
			io.WriteString(writer, `{"id":33,"title":"Record Thirty Three","release_date":"2003-01-01","overview":"IMDb 33 facts.","poster_path":"/p33.png","backdrop_path":"/w33.png"}`)
		case "/3/search/tv":
			if request.URL.Query().Get("query") == "Beacon Cove" {
				io.WriteString(writer, `{"results":[{"id":100,"name":"Beacon Cove","first_air_date":"2012-01-01"}]}`)
			} else {
				io.WriteString(writer, `{"results":[]}`)
			}
		case "/3/tv/100":
			io.WriteString(writer, `{"id":100,"name":"Auto Show","first_air_date":"2012-01-01","overview":"Show 100.","poster_path":"/p11.png","backdrop_path":"/w11.png","production_companies":[{"name":"Studio 100"}]}`)
		case "/3/tv/200":
			io.WriteString(writer, `{"id":200,"name":"Show Two Hundred","first_air_date":"2014-01-01","overview":"Show 200.","poster_path":"/p22.png","backdrop_path":"/w22.png","production_companies":[{"name":"Studio 200"}]}`)
		case "/3/tv/300":
			io.WriteString(writer, `{"id":300,"name":"Show Three Hundred","first_air_date":"2016-01-01","overview":"Show 300.","poster_path":"/p33.png","backdrop_path":"/w33.png","production_companies":[{"name":"Studio 300"}]}`)
		case "/3/tv/100/season/1/episode/1":
			io.WriteString(writer, `{"id":1001,"overview":"Ep1 100.","still_path":"/s100.png"}`)
		case "/3/tv/100/season/1/episode/2":
			io.WriteString(writer, `{"id":1002,"overview":"Ep2 100.","still_path":"/s100.png"}`)
		case "/3/tv/200/season/1/episode/1":
			io.WriteString(writer, `{"id":2001,"overview":"Ep1 200.","still_path":"/s200.png"}`)
		case "/3/tv/200/season/1/episode/2":
			io.WriteString(writer, `{"id":2002,"overview":"Ep2 200.","still_path":"/s200.png"}`)
		case "/3/tv/300/season/1/episode/1":
			io.WriteString(writer, `{"id":3001,"overview":"Ep1 300.","still_path":"/s300.png"}`)
		case "/3/tv/300/season/1/episode/2":
			io.WriteString(writer, `{"id":3002,"overview":"Ep2 300.","still_path":"/s300.png"}`)
		case "/3/find/tt0000033":
			io.WriteString(writer, `{"movie_results":[{"id":33}],"tv_results":[]}`)
		case "/3/find/tt0000300":
			io.WriteString(writer, `{"movie_results":[],"tv_results":[{"id":300}]}`)
		case "/3/find/tt0000500":
			http.Error(writer, "", http.StatusInternalServerError)
		case "/3/find/tt9999999":
			io.WriteString(writer, `{"movie_results":[],"tv_results":[]}`)
		case "/image/p11.png":
			writer.Write(rig.poster11)
		case "/image/p22.png":
			if rig.poster22 == nil {
				http.NotFound(writer, request)
				return
			}
			writer.Write(rig.poster22)
		case "/image/p33.png":
			writer.Write(rig.poster33)
		case "/backdrop/w11.png":
			writer.Write(rig.wide11)
		case "/backdrop/w22.png":
			if rig.wide22 == nil {
				http.NotFound(writer, request)
				return
			}
			writer.Write(rig.wide22)
		case "/backdrop/w33.png":
			writer.Write(rig.wide33)
		case "/image/s100.png":
			writer.Write(rig.still100)
		case "/image/s200.png":
			writer.Write(rig.still200)
		case "/image/s300.png":
			writer.Write(rig.still300)
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(server.Close)
	rig.scanner = &Scanner{
		Pool:      pool,
		Worker:    "worker-test",
		Locations: []Location{{Name: "films", Files: store.NewPosix(filmsDir)}},
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
		Out:       io.Discard,
	}
	rig.enricher = &Enricher{
		Pool: pool, Made: made, MadeLocation: "made", Key: "id-test-key",
		APIBase: server.URL, ImageBase: server.URL + "/image", BackdropBase: server.URL + "/backdrop",
		HTTPClient: server.Client(), Now: func() time.Time { return rig.clock },
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
		MinInterval: time.Nanosecond, RequestTimeout: 5 * time.Second,
		Log: slog.New(slog.NewJSONHandler(rig.logs, nil)),
	}
	return rig
}

func (rig *idRig) put(rel string, body []byte) {
	rig.t.Helper()
	full := filepath.Join(rig.filmsDir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		rig.t.Fatal(err)
	}
	if err := os.WriteFile(full, body, 0o644); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *idRig) rename(from, to string) {
	rig.t.Helper()
	dst := filepath.Join(rig.filmsDir, to)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		rig.t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(rig.filmsDir, from), dst); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *idRig) scan() {
	rig.t.Helper()
	ctx := context.Background()
	if _, err := Request(ctx, rig.pool, nil); err != nil {
		rig.t.Fatal(err)
	}
	next, err := rig.scanner.claim(ctx)
	if err != nil {
		rig.t.Fatal(err)
	}
	if next == nil {
		rig.t.Fatal("scan was not claimed")
	}
	rig.scanner.run(ctx, *next)
}

func (rig *idRig) drain() {
	rig.t.Helper()
	for range 20 {
		worked, err := rig.enricher.runOnce(context.Background())
		if err != nil {
			rig.t.Fatalf("runOnce: %v", err)
		}
		if !worked {
			return
		}
	}
	rig.t.Fatal("enricher did not become idle")
}

func (rig *idRig) resetPaths() []string {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	out := append([]string(nil), rig.paths...)
	rig.paths = nil
	return out
}

func (rig *idRig) report() string {
	rig.t.Helper()
	var buf bytes.Buffer
	if err := Report(context.Background(), rig.pool, false, &buf); err != nil {
		rig.t.Fatal(err)
	}
	return buf.String()
}

func (rig *idRig) seedPlace(itemID string) string {
	rig.t.Helper()
	profileID := uuid.NewString()
	if _, err := rig.pool.Exec(context.Background(), `INSERT INTO places (profile_id, title_id, position_ms)
		VALUES ($1::uuid, $2::uuid, 123456)`, profileID, itemID); err != nil {
		rig.t.Fatal(err)
	}
	return profileID
}

func (rig *idRig) placePosition(profileID, itemID string) int64 {
	rig.t.Helper()
	var pos int64
	if err := rig.pool.QueryRow(context.Background(), `SELECT position_ms FROM places
		WHERE profile_id = $1::uuid AND title_id = $2::uuid`, profileID, itemID).Scan(&pos); err != nil {
		rig.t.Fatalf("watch history missing for profile %s item %s: %v", profileID, itemID, err)
	}
	return pos
}

func (rig *idRig) itemForFile(rel string) string {
	rig.t.Helper()
	var id string
	if err := rig.pool.QueryRow(context.Background(), `SELECT item_id::text FROM media_sources
		WHERE location = 'films' AND store_key = $1 AND state = 'present'`, rel).Scan(&id); err != nil {
		rig.t.Fatalf("no present item for %s: %v", rel, err)
	}
	return id
}

func (rig *idRig) enrichment(itemID string) (providerID *int64, desc, lastFailure, stillKey string) {
	rig.t.Helper()
	var d, f, s *string
	if err := rig.pool.QueryRow(context.Background(), `SELECT provider_id, facts->>'description', last_failure, still_key
		FROM title_enrichment WHERE item_id = $1::uuid`, itemID).Scan(&providerID, &d, &f, &s); err != nil {
		rig.t.Fatalf("enrichment for %s: %v", itemID, err)
	}
	if d != nil {
		desc = *d
	}
	if f != nil {
		lastFailure = *f
	}
	if s != nil {
		stillKey = *s
	}
	return providerID, desc, lastFailure, stillKey
}

func (rig *idRig) pictureKeys(itemID string) map[string]string {
	rig.t.Helper()
	rows, err := rig.pool.Query(context.Background(), `SELECT kind, key FROM title_provider_pictures WHERE item_id = $1::uuid`, itemID)
	if err != nil {
		rig.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var kind, key string
		if err := rows.Scan(&kind, &key); err != nil {
			rig.t.Fatal(err)
		}
		out[kind] = key
	}
	return out
}

func (rig *idRig) wantGone(key string) {
	rig.t.Helper()
	if _, err := rig.made.Stat(context.Background(), key); !errors.Is(err, store.ErrNotFound) {
		rig.t.Errorf("retired object %q still exists: %v", key, err)
	}
}

func syntheticVideo(seed string) []byte {
	var buf bytes.Buffer
	for len(buf.Bytes()) < 4096 {
		fmt.Fprintf(&buf, "%s-%06d-", seed, len(buf.Bytes()))
	}
	return buf.Bytes()[:4096]
}

func TestNamedIDAddChangeRemovePreservesTitleAndHistory(t *testing.T) {
	rig := newIDRig(t)
	rig.put("Harbour Lantern (2001).mkv", syntheticVideo("harbour-lantern"))
	rig.scan()
	filmID := rig.itemForFile("Harbour Lantern (2001).mkv")
	profileID := rig.seedPlace(filmID)
	rig.drain()

	pid, desc, fail, _ := rig.enrichment(filmID)
	if pid == nil || *pid != 11 || desc != "Auto facts." || fail != "" {
		t.Fatalf("initial enrichment = (%v, %q, %q), want (11, Auto facts., '')", pid, desc, fail)
	}
	pics11 := rig.pictureKeys(filmID)
	if pics11["poster"] == "" || pics11["wide"] == "" {
		t.Fatalf("initial pictures = %v, want poster and wide", pics11)
	}

	// Add TMDB ID: same title and history, immediate direct lookup, old pictures retired.
	rig.resetPaths()
	rig.rename("Harbour Lantern (2001).mkv", "Harbour Lantern (2001) {tmdb-22}.mkv")
	rig.scan()
	if got := rig.itemForFile("Harbour Lantern (2001) {tmdb-22}.mkv"); got != filmID {
		t.Fatalf("adding TMDB ID changed title id from %s to %s", filmID, got)
	}
	rig.drain()
	for _, p := range rig.resetPaths() {
		if strings.HasPrefix(p, "/3/search/") {
			t.Errorf("adding TMDB ID called search endpoint %s", p)
		}
	}
	pid, desc, fail, _ = rig.enrichment(filmID)
	if pid == nil || *pid != 22 || desc != "TMDB 22 facts." || fail != "" {
		t.Fatalf("after adding TMDB ID = (%v, %q, %q), want (22, TMDB 22 facts., '')", pid, desc, fail)
	}
	if pos := rig.placePosition(profileID, filmID); pos != 123456 {
		t.Fatalf("watch history position = %d, want 123456", pos)
	}
	pics22 := rig.pictureKeys(filmID)
	if pics22["poster"] == pics11["poster"] || pics22["wide"] == pics11["wide"] {
		t.Fatalf("pictures did not update: %v -> %v", pics11, pics22)
	}
	rig.wantGone(pics11["poster"])
	rig.wantGone(pics11["wide"])

	// Change to IMDb ID: same title and history, clears tmdb_id, resolves via /find.
	rig.resetPaths()
	rig.rename("Harbour Lantern (2001) {tmdb-22}.mkv", "Harbour Lantern (2001) [imdbid-tt0000033].mkv")
	rig.scan()
	if got := rig.itemForFile("Harbour Lantern (2001) [imdbid-tt0000033].mkv"); got != filmID {
		t.Fatalf("changing to IMDb ID changed title id from %s to %s", filmID, got)
	}
	rig.drain()
	var sawFind bool
	for _, p := range rig.resetPaths() {
		if p == "/3/find/tt0000033" {
			sawFind = true
		}
		if strings.HasPrefix(p, "/3/search/") {
			t.Errorf("IMDb lookup called search endpoint %s", p)
		}
	}
	if !sawFind {
		t.Errorf("changing to IMDb ID did not call /3/find/tt0000033")
	}
	pid, desc, fail, _ = rig.enrichment(filmID)
	if pid == nil || *pid != 33 || desc != "IMDb 33 facts." || fail != "" {
		t.Fatalf("after IMDb ID = (%v, %q, %q), want (33, IMDb 33 facts., '')", pid, desc, fail)
	}
	if pos := rig.placePosition(profileID, filmID); pos != 123456 {
		t.Fatalf("watch history position = %d, want 123456", pos)
	}
	pics33 := rig.pictureKeys(filmID)
	rig.wantGone(pics22["poster"])
	rig.wantGone(pics22["wide"])

	// Remove ID: same title and history, returns to automatic matching.
	rig.rename("Harbour Lantern (2001) [imdbid-tt0000033].mkv", "Harbour Lantern (2001).mkv")
	rig.scan()
	if got := rig.itemForFile("Harbour Lantern (2001).mkv"); got != filmID {
		t.Fatalf("removing ID changed title id from %s to %s", filmID, got)
	}
	rig.drain()
	pid, desc, fail, _ = rig.enrichment(filmID)
	if pid == nil || *pid != 11 || desc != "Auto facts." || fail != "" {
		t.Fatalf("after removing ID = (%v, %q, %q), want (11, Auto facts., '')", pid, desc, fail)
	}
	if pos := rig.placePosition(profileID, filmID); pos != 123456 {
		t.Fatalf("watch history position = %d, want 123456", pos)
	}
	rig.wantGone(pics33["poster"])
	rig.wantGone(pics33["wide"])
}

func TestShowFolderTMDBAndIMDbIDsCorrectShowAndEpisodes(t *testing.T) {
	rig := newIDRig(t)
	ep1 := "Beacon Cove (2012)/Season 01/Beacon Cove (2012) - S01E01 - One.mkv"
	ep2 := "Beacon Cove (2012)/Season 01/Beacon Cove (2012) - S01E02 - Two.mkv"
	rig.put(ep1, syntheticVideo("beacon-ep1"))
	rig.put(ep2, syntheticVideo("beacon-ep2"))
	rig.scan()
	ep1ID := rig.itemForFile(ep1)
	ep2ID := rig.itemForFile(ep2)
	var showID string
	if err := rig.pool.QueryRow(context.Background(), `SELECT p.parent_id::text FROM items e JOIN items p ON p.id = e.parent_id WHERE e.id = $1::uuid`, ep1ID).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	profileID := rig.seedPlace(ep1ID)
	rig.drain()

	_, showDesc, _, _ := rig.enrichment(showID)
	_, ep1Desc, _, ep1Still100 := rig.enrichment(ep1ID)
	if showDesc != "Show 100." || ep1Desc != "Ep1 100." || ep1Still100 == "" {
		t.Fatalf("initial show/ep = (%q, %q, %q)", showDesc, ep1Desc, ep1Still100)
	}
	showPics100 := rig.pictureKeys(showID)

	// Add TMDB ID on show folder.
	rig.rename("Beacon Cove (2012)", "Beacon Cove (2012) {tmdb-200}")
	rig.scan()
	rig.drain()
	_, showDesc, _, _ = rig.enrichment(showID)
	_, ep1Desc, _, ep1Still200 := rig.enrichment(ep1ID)
	_, ep2Desc, _, ep2Still200 := rig.enrichment(ep2ID)
	if showDesc != "Show 200." || ep1Desc != "Ep1 200." || ep2Desc != "Ep2 200." {
		t.Fatalf("after show TMDB ID = (%q, %q, %q)", showDesc, ep1Desc, ep2Desc)
	}
	if ep1Still200 == ep1Still100 || ep2Still200 == "" {
		t.Fatalf("episode stills did not refresh: %q %q", ep1Still200, ep2Still200)
	}
	rig.wantGone(ep1Still100)
	rig.wantGone(showPics100["poster"])
	if pos := rig.placePosition(profileID, ep1ID); pos != 123456 {
		t.Fatalf("episode watch history = %d, want 123456", pos)
	}

	// Switch show folder to IMDb ID.
	rig.rename("Beacon Cove (2012) {tmdb-200}", "Beacon Cove (2012) [imdbid-tt0000300]")
	rig.scan()
	rig.drain()
	_, showDesc, _, _ = rig.enrichment(showID)
	_, ep1Desc, _, ep1Still300 := rig.enrichment(ep1ID)
	_, ep2Desc, _, _ = rig.enrichment(ep2ID)
	if showDesc != "Show 300." || ep1Desc != "Ep1 300." || ep2Desc != "Ep2 300." {
		t.Fatalf("after show IMDb ID = (%q, %q, %q)", showDesc, ep1Desc, ep2Desc)
	}
	rig.wantGone(ep1Still200)
	if pos := rig.placePosition(profileID, ep1ID); pos != 123456 {
		t.Fatalf("episode watch history = %d, want 123456", pos)
	}

	// Remove show folder ID: returns to automatic match 100.
	rig.rename("Beacon Cove (2012) [imdbid-tt0000300]", "Beacon Cove (2012)")
	rig.scan()
	rig.drain()
	_, showDesc, _, _ = rig.enrichment(showID)
	_, ep1Desc, _, _ = rig.enrichment(ep1ID)
	if showDesc != "Show 100." || ep1Desc != "Ep1 100." {
		t.Fatalf("after removing show ID = (%q, %q), want Show 100. / Ep1 100.", showDesc, ep1Desc)
	}
	rig.wantGone(ep1Still300)
}

func TestUnknownProviderIDLeavesTitlePlayableAndReportsReason(t *testing.T) {
	rig := newIDRig(t)
	rig.put("Glass Quay (2001).mkv", syntheticVideo("glass-quay"))
	rig.scan()
	filmID := rig.itemForFile("Glass Quay (2001).mkv")
	rig.drain()
	pics11 := rig.pictureKeys(filmID)

	rig.rename("Glass Quay (2001).mkv", "Glass Quay (2001) {tmdb-999999}.mkv")
	rig.scan()
	rig.drain()

	pid, desc, fail, _ := rig.enrichment(filmID)
	if pid != nil || desc != "" || fail != failureUnknownID {
		t.Fatalf("unknown TMDB ID enrichment = (%v, %q, %q), want (nil, '', %s)", pid, desc, fail, failureUnknownID)
	}
	rig.wantGone(pics11["poster"])
	rig.wantGone(pics11["wide"])
	if got := rig.itemForFile("Glass Quay (2001) {tmdb-999999}.mkv"); got != filmID {
		t.Fatalf("unknown ID title not playable/present: got %s want %s", got, filmID)
	}
	report := rig.report()
	if !strings.Contains(report, "TMDB does not know tmdb-999999") {
		t.Errorf("scan report missing unknown ID notice:\n%s", report)
	}

	// Unknown IMDb ID also leaves the title playable and reports the reason.
	rig.rename("Glass Quay (2001) {tmdb-999999}.mkv", "Glass Quay (2001) [imdbid-tt9999999].mkv")
	rig.scan()
	rig.drain()
	pid, desc, fail, _ = rig.enrichment(filmID)
	if pid != nil || desc != "" || fail != failureUnknownID {
		t.Fatalf("unknown IMDb ID enrichment = (%v, %q, %q), want (nil, '', %s)", pid, desc, fail, failureUnknownID)
	}
	if !strings.Contains(rig.report(), "TMDB does not know imdb-tt9999999") {
		t.Errorf("scan report missing unknown IMDb notice:\n%s", rig.report())
	}
}

func TestConflictingIDsKeepCurrentMatchAndReportNotice(t *testing.T) {
	rig := newIDRig(t)
	rig.put("North Pier (2001).mkv", syntheticVideo("north-pier"))
	rig.scan()
	filmID := rig.itemForFile("North Pier (2001).mkv")
	rig.drain()
	pics11 := rig.pictureKeys(filmID)

	rig.rename("North Pier (2001).mkv", "North Pier (2001) {tmdb-22} [imdbid-tt0000033].mkv")
	rig.scan()
	rig.drain()

	pid, desc, fail, _ := rig.enrichment(filmID)
	if pid == nil || *pid != 11 || desc != "Auto facts." || fail != failureConflictingIDs {
		t.Fatalf("conflicting IDs enrichment = (%v, %q, %q), want (11, Auto facts., %s)", pid, desc, fail, failureConflictingIDs)
	}
	if got := rig.pictureKeys(filmID); got["poster"] != pics11["poster"] || got["wide"] != pics11["wide"] {
		t.Fatalf("conflicting IDs changed pictures: %v -> %v", pics11, got)
	}
	report := rig.report()
	if !strings.Contains(report, "point to different TMDB records") {
		t.Errorf("scan report missing conflict notice:\n%s", report)
	}

	// Resolving the conflict picks the remaining ID immediately and clears the notice.
	rig.rename("North Pier (2001) {tmdb-22} [imdbid-tt0000033].mkv", "North Pier (2001) {tmdb-22}.mkv")
	rig.scan()
	rig.drain()
	pid, desc, fail, _ = rig.enrichment(filmID)
	if pid == nil || *pid != 22 || desc != "TMDB 22 facts." || fail != "" {
		t.Fatalf("resolved ID enrichment = (%v, %q, %q), want (22, TMDB 22 facts., '')", pid, desc, fail)
	}
	if strings.Contains(rig.report(), "point to different TMDB records") {
		t.Errorf("scan report kept conflict notice after resolution:\n%s", rig.report())
	}

	// Conflicting IDs on a show folder keep the show's and episodes' current matches.
	ep := "Beacon Cove (2012)/Season 01/Beacon Cove (2012) - S01E01 - One.mkv"
	rig.put(ep, syntheticVideo("beacon-conflict-ep1"))
	rig.scan()
	epID := rig.itemForFile(ep)
	var showID string
	if err := rig.pool.QueryRow(context.Background(), `SELECT p.parent_id::text FROM items e JOIN items p ON p.id = e.parent_id WHERE e.id = $1::uuid`, epID).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	rig.drain()
	rig.rename("Beacon Cove (2012)", "Beacon Cove (2012) {tmdb-200} [imdbid-tt0000300]")
	rig.scan()
	rig.drain()
	sPID, sDesc, sFail, _ := rig.enrichment(showID)
	_, eDesc, eFail, eStill := rig.enrichment(epID)
	if sPID == nil || *sPID != 100 || sDesc != "Show 100." || sFail != failureConflictingIDs {
		t.Fatalf("conflicting show IDs = (%v, %q, %q), want (100, Show 100., %s)", sPID, sDesc, sFail, failureConflictingIDs)
	}
	if eDesc != "Ep1 100." || eFail != failureConflictingIDs || eStill == "" {
		t.Fatalf("conflicting show episode = (%q, %q, %q), want Ep1 100. / %s / non-empty still", eDesc, eFail, eStill, failureConflictingIDs)
	}
	if !strings.Contains(rig.report(), "point to different TMDB records") {
		t.Errorf("scan report missing show conflict notice:\n%s", rig.report())
	}
}

func TestSameKindAndYearlessIDChangesKeepTitleAndHistory(t *testing.T) {
	t.Run("same kind tmdb change", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Harbour Lantern (2001) {tmdb-11}.mkv", syntheticVideo("same-kind-tmdb"))
		rig.scan()
		filmID := rig.itemForFile("Harbour Lantern (2001) {tmdb-11}.mkv")
		profileID := rig.seedPlace(filmID)
		rig.drain()

		rig.rename("Harbour Lantern (2001) {tmdb-11}.mkv", "Harbour Lantern (2001) {tmdb-22}.mkv")
		rig.scan()
		if got := rig.itemForFile("Harbour Lantern (2001) {tmdb-22}.mkv"); got != filmID {
			t.Fatalf("renaming tmdb-11 to tmdb-22 changed title id from %s to %s", filmID, got)
		}
		rig.drain()
		pid, desc, fail, _ := rig.enrichment(filmID)
		if pid == nil || *pid != 22 || desc != "TMDB 22 facts." || fail != "" {
			t.Fatalf("after tmdb change = (%v, %q, %q), want (22, TMDB 22 facts., '')", pid, desc, fail)
		}
		if pos := rig.placePosition(profileID, filmID); pos != 123456 {
			t.Fatalf("watch history position = %d, want 123456", pos)
		}
	})

	t.Run("yearless film tmdb change", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Lantern {tmdb-11}.mkv", syntheticVideo("yearless-tmdb"))
		rig.scan()
		filmID := rig.itemForFile("Lantern {tmdb-11}.mkv")
		profileID := rig.seedPlace(filmID)
		rig.drain()

		rig.rename("Lantern {tmdb-11}.mkv", "Lantern {tmdb-22}.mkv")
		rig.scan()
		if got := rig.itemForFile("Lantern {tmdb-22}.mkv"); got != filmID {
			t.Fatalf("renaming yearless film tmdb-11 to tmdb-22 changed title id from %s to %s", filmID, got)
		}
		rig.drain()
		pid, desc, fail, _ := rig.enrichment(filmID)
		if pid == nil || *pid != 22 || desc != "TMDB 22 facts." || fail != "" {
			t.Fatalf("after yearless tmdb change = (%v, %q, %q), want (22, TMDB 22 facts., '')", pid, desc, fail)
		}
		if pos := rig.placePosition(profileID, filmID); pos != 123456 {
			t.Fatalf("watch history position = %d, want 123456", pos)
		}
	})
}

func TestMistypedIDsNeverFileOrMergeDifferentFilmsOrShows(t *testing.T) {
	t.Run("new film with mistyped id stays separate and reports", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Harbour Lantern (2001) {tmdb-22}.mkv", syntheticVideo("mistype-new-a"))
		rig.scan()
		firstID := rig.itemForFile("Harbour Lantern (2001) {tmdb-22}.mkv")

		rig.put("Glass Quay (2001) {tmdb-22}.mkv", syntheticVideo("mistype-new-b"))
		rig.scan()
		secondID := rig.itemForFile("Glass Quay (2001) {tmdb-22}.mkv")
		if firstID == secondID {
			t.Fatalf("new file with mistyped ID was filed under existing film %s", firstID)
		}
		if report := rig.report(); !strings.Contains(report, "share identifier tmdb-22, but have different names or years") {
			t.Errorf("scan report missing shared-ID notice:\n%s", report)
		}
	})

	t.Run("replacement with mistyped id keeps original title and history", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Harbour Lantern (2001) {tmdb-22}.mkv", syntheticVideo("mistype-rep-a"))
		rig.put("Glass Quay (2001).mkv", syntheticVideo("mistype-rep-b"))
		rig.scan()
		harbourID := rig.itemForFile("Harbour Lantern (2001) {tmdb-22}.mkv")
		glassID := rig.itemForFile("Glass Quay (2001).mkv")
		profileID := rig.seedPlace(glassID)

		if err := os.Remove(filepath.Join(rig.filmsDir, "Glass Quay (2001).mkv")); err != nil {
			t.Fatal(err)
		}
		rig.put("Glass Quay (2001) {tmdb-22}.mkv", syntheticVideo("mistype-rep-b-new"))
		rig.scan()
		if got := rig.itemForFile("Glass Quay (2001) {tmdb-22}.mkv"); got != glassID || got == harbourID {
			t.Fatalf("replacement got title %s, want Glass Quay %s (not Harbour %s)", got, glassID, harbourID)
		}
		if pos := rig.placePosition(profileID, glassID); pos != 123456 {
			t.Fatalf("watch history position = %d, want 123456", pos)
		}
		if report := rig.report(); !strings.Contains(report, "share identifier tmdb-22, but have different names or years") {
			t.Errorf("scan report missing shared-ID notice:\n%s", report)
		}
	})

	t.Run("split version given another films id becomes its own title", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Harbour Lantern (2001)/Harbour Lantern (2001).mkv", syntheticVideo("split-a"))
		rig.put("Harbour Lantern (2001)/Harbour Lantern (2001).720p.mkv", syntheticVideo("split-b"))
		rig.put("Glass Quay (2001) {tmdb-22}.mkv", syntheticVideo("split-glass"))
		rig.scan()
		harbourID := rig.itemForFile("Harbour Lantern (2001)/Harbour Lantern (2001).mkv")
		glassID := rig.itemForFile("Glass Quay (2001) {tmdb-22}.mkv")

		rig.rename("Harbour Lantern (2001)/Harbour Lantern (2001).mkv", "Harbour Lantern (2001)/Harbour Lantern (2001) {tmdb-11}.mkv")
		rig.rename("Harbour Lantern (2001)/Harbour Lantern (2001).720p.mkv", "Harbour Lantern (2001)/Harbour Lantern (2001) {tmdb-22}.720p.mkv")
		rig.scan()
		splitID := rig.itemForFile("Harbour Lantern (2001)/Harbour Lantern (2001) {tmdb-22}.720p.mkv")
		if splitID == harbourID || splitID == glassID {
			t.Fatalf("split version got title %s, want new title separate from Harbour %s and Glass %s", splitID, harbourID, glassID)
		}
		if report := rig.report(); !strings.Contains(report, "share identifier tmdb-22, but have different names or years") {
			t.Errorf("scan report missing shared-ID notice:\n%s", report)
		}
	})

	t.Run("shows sharing imdb or tmdb folder id never merge or co-file episodes", func(t *testing.T) {
		rig := newIDRig(t)
		epA := "Beacon Cove (2012) [imdbid-tt0000300]/Season 01/Beacon Cove S01E01.mkv"
		epB := "Other Harbour (2014) [imdbid-tt0000300]/Season 01/Other Harbour S01E01.mkv"
		rig.put(epA, syntheticVideo("show-imdb-a"))
		rig.put(epB, syntheticVideo("show-imdb-b"))
		rig.scan()
		rig.scan()
		epAID := rig.itemForFile(epA)
		epBID := rig.itemForFile(epB)
		if epAID == epBID {
			t.Fatalf("episodes from different shows with shared IMDb ID were merged into %s", epAID)
		}
		if report := rig.report(); !strings.Contains(report, "share identifier imdb-tt0000300, but have different names or years") {
			t.Errorf("scan report missing show shared-IMDb notice:\n%s", report)
		}

		epC := "North Bay (2015) {tmdb-200}/Season 01/North Bay S01E01.mkv"
		epD := "South Bay (2017) {tmdb-200}/Season 01/South Bay S01E01.mkv"
		rig.put(epC, syntheticVideo("show-tmdb-c"))
		rig.scan()
		rig.put(epD, syntheticVideo("show-tmdb-d"))
		rig.scan()
		if rig.itemForFile(epC) == rig.itemForFile(epD) {
			t.Fatalf("episodes from different shows with shared TMDB ID were merged")
		}
		if report := rig.report(); !strings.Contains(report, "share identifier tmdb-200, but have different names or years") {
			t.Errorf("scan report missing show shared-TMDB notice:\n%s", report)
		}
	})
}

func TestFolderAndFileConflictsAndConflictedRefreshAndNotices(t *testing.T) {
	t.Run("folder tmdb and file imdb conflict detected and cleared immediately on scan", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("North Pier (2001) {tmdb-22}/North Pier (2001).mkv", syntheticVideo("folder-file-conflict"))
		rig.scan()
		filmID := rig.itemForFile("North Pier (2001) {tmdb-22}/North Pier (2001).mkv")
		rig.drain()

		rig.rename("North Pier (2001) {tmdb-22}/North Pier (2001).mkv", "North Pier (2001) {tmdb-22}/North Pier (2001) {imdb-tt0000033}.mkv")
		rig.scan()
		rig.drain()
		pid, _, fail, _ := rig.enrichment(filmID)
		if pid == nil || *pid != 22 || fail != failureConflictingIDs {
			t.Fatalf("folder+file conflict = (%v, %q), want (22, %s)", pid, fail, failureConflictingIDs)
		}
		if report := rig.report(); !strings.Contains(report, "point to different TMDB records") {
			t.Errorf("scan report missing folder+file conflict notice:\n%s", report)
		}

		// Removing the conflicting ID clears the notice immediately on scan before enrichment runs.
		rig.rename("North Pier (2001) {tmdb-22}/North Pier (2001) {imdb-tt0000033}.mkv", "North Pier (2001) {tmdb-22}/North Pier (2001).mkv")
		rig.scan()
		if report := rig.report(); strings.Contains(report, "point to different TMDB records") {
			t.Errorf("stale conflict notice persisted after scan before enricher ran:\n%s", report)
		}
	})

	t.Run("show with two folders naming different ids is reported", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Beacon Cove (2012)/Season 01/Beacon Cove S01E01.mkv", syntheticVideo("show-two-f1"))
		rig.put("Beacon Cove (2012)/Season 01/Beacon Cove S01E02.mkv", syntheticVideo("show-two-f2"))
		rig.scan()
		rig.rename("Beacon Cove (2012)/Season 01/Beacon Cove S01E01.mkv", "Beacon Cove (2012) {tmdb-100}/Season 01/Beacon Cove S01E01.mkv")
		rig.rename("Beacon Cove (2012)/Season 01/Beacon Cove S01E02.mkv", "Beacon Cove (2012) {tmdb-200}/Season 01/Beacon Cove S01E02.mkv")
		rig.scan()
		if report := rig.report(); !strings.Contains(report, "has folders naming different identifiers (tmdb-100, tmdb-200)") {
			t.Errorf("scan report missing show folder conflict notice:\n%s", report)
		}
	})

	t.Run("conflicted film renews pictures and conflicted show enriches new episodes", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("North Pier (2001) {tmdb-22}.mkv", syntheticVideo("conflicted-refresh"))
		rig.scan()
		filmID := rig.itemForFile("North Pier (2001) {tmdb-22}.mkv")
		rig.drain()
		firstAt := rig.clock

		rig.rename("North Pier (2001) {tmdb-22}.mkv", "North Pier (2001) {tmdb-22} [imdbid-tt0000033].mkv")
		rig.scan()
		rig.drain()
		rig.clock = rig.clock.Add(35 * 24 * time.Hour)
		rig.drain()

		var fetchedAt time.Time
		if err := rig.pool.QueryRow(context.Background(), `SELECT fetched_at FROM title_provider_pictures
			WHERE item_id = $1::uuid AND kind = 'poster'`, filmID).Scan(&fetchedAt); err != nil {
			t.Fatal(err)
		}
		if !fetchedAt.After(firstAt) {
			t.Errorf("conflicted film poster was not renewed: fetchedAt=%v firstAt=%v", fetchedAt, firstAt)
		}
		if _, _, fail, _ := rig.enrichment(filmID); fail != failureConflictingIDs {
			t.Errorf("conflicted film lost its conflict notice after renewal: %q", fail)
		}

		// Conflicted show continues enriching newly added episodes from its kept match.
		ep1 := "Beacon Cove (2012) {tmdb-200}/Season 01/Beacon Cove S01E01.mkv"
		rig.put(ep1, syntheticVideo("conflicted-show-ep1"))
		rig.scan()
		rig.drain()
		rig.rename("Beacon Cove (2012) {tmdb-200}", "Beacon Cove (2012) {tmdb-200} [imdbid-tt0000300]")
		rig.scan()
		rig.drain()
		ep2 := "Beacon Cove (2012) {tmdb-200} [imdbid-tt0000300]/Season 01/Beacon Cove S01E02.mkv"
		rig.put(ep2, syntheticVideo("conflicted-show-ep2"))
		rig.scan()
		rig.drain()
		ep2ID := rig.itemForFile(ep2)
		ep2PID, ep2Desc, ep2Fail, ep2Still := rig.enrichment(ep2ID)
		if ep2PID == nil || *ep2PID != 2002 || ep2Desc != "Ep2 200." || ep2Still == "" || ep2Fail != failureConflictingIDs {
			t.Fatalf("new episode of conflicted show = (%v, %q, %q, %q), want (2002, Ep2 200., %s, non-empty still)",
				ep2PID, ep2Desc, ep2Fail, ep2Still, failureConflictingIDs)
		}
	})

	t.Run("partial unknown id names only the failing id", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Glass Quay (2001) {tmdb-22} [imdbid-tt9999999].mkv", syntheticVideo("partial-unknown"))
		rig.scan()
		rig.drain()
		report := rig.report()
		if !strings.Contains(report, "TMDB does not know imdb-tt9999999;") {
			t.Errorf("scan report should name only imdb-tt9999999:\n%s", report)
		}
	})

	t.Run("missing picture on new record drops old records picture", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Harbour Lantern (2001).mkv", syntheticVideo("drop-old-pic"))
		rig.scan()
		filmID := rig.itemForFile("Harbour Lantern (2001).mkv")
		rig.drain()
		pics11 := rig.pictureKeys(filmID)
		if pics11["poster"] == "" || pics11["wide"] == "" {
			t.Fatalf("expected initial pictures: %v", pics11)
		}

		// Point the film at record 22 whose images are missing (404).
		rig.poster22 = nil
		rig.wide22 = nil
		rig.rename("Harbour Lantern (2001).mkv", "Harbour Lantern (2001) {tmdb-22}.mkv")
		rig.scan()
		rig.drain()
		if got := rig.pictureKeys(filmID); len(got) != 0 {
			t.Fatalf("expected old record pictures to be dropped when new record images are unavailable, got %v", got)
		}
		rig.wantGone(pics11["poster"])
		rig.wantGone(pics11["wide"])
	})
}

func TestPreUpgradeShowReplacedFilmIDAndFolderFileSameKindConflict(t *testing.T) {
	t.Run("pre-upgrade show with yearless and renamed folders sharing tmdb id stays one show", func(t *testing.T) {
		rig := newIDRig(t)
		ep1 := "Beacon Cove (2012) {tmdb-100}/Season 01/Beacon Cove S01E01.mkv"
		ep2 := "Beacon Cove {tmdb-100}/Season 02/Beacon Cove S02E01.mkv"
		ep3 := "La Cala (2012) {tmdb-100}/Season 03/La Cala S03E01.mkv"
		rig.put(ep1, syntheticVideo("preup-ep1"))
		rig.put(ep2, syntheticVideo("preup-ep2"))
		rig.put(ep3, syntheticVideo("preup-ep3"))
		rig.scan()

		// Simulate a pre-upgrade catalogue where all three episodes were already filed
		// under the single show row carrying tmdb-100.
		ep1ID := rig.itemForFile(ep1)
		var showID, s1ID string
		if err := rig.pool.QueryRow(context.Background(), `SELECT p.parent_id::text, p.id::text FROM items e JOIN items p ON p.id = e.parent_id WHERE e.id = $1::uuid`, ep1ID).Scan(&showID, &s1ID); err != nil {
			t.Fatal(err)
		}
		for _, ep := range []string{ep2, ep3} {
			epID := rig.itemForFile(ep)
			var seasonID, oldShowID string
			if err := rig.pool.QueryRow(context.Background(), `SELECT p.id::text, p.parent_id::text FROM items e JOIN items p ON p.id = e.parent_id WHERE e.id = $1::uuid`, epID).Scan(&seasonID, &oldShowID); err != nil {
				t.Fatal(err)
			}
			if _, err := rig.pool.Exec(context.Background(), `UPDATE items SET parent_id = $1::uuid WHERE id = $2::uuid`, showID, seasonID); err != nil {
				t.Fatal(err)
			}
			if oldShowID != showID {
				if _, err := rig.pool.Exec(context.Background(), `DELETE FROM items WHERE id = $1::uuid`, oldShowID); err != nil {
					t.Fatal(err)
				}
			}
		}

		rig.scan()
		var liveShows int
		if err := rig.pool.QueryRow(context.Background(), `SELECT count(*) FROM items WHERE kind = 'show' AND hidden_since IS NULL AND merged_into IS NULL`).Scan(&liveShows); err != nil {
			t.Fatal(err)
		}
		if liveShows != 1 {
			t.Fatalf("pre-upgrade show split into %d live shows, want 1", liveShows)
		}
		// A new episode added to the second folder also lands in the same show.
		ep3New := "La Cala (2012) {tmdb-100}/Season 03/La Cala S03E02.mkv"
		rig.put(ep3New, syntheticVideo("preup-ep3-new"))
		rig.scan()
		var newEpShowID string
		if err := rig.pool.QueryRow(context.Background(), `SELECT p.parent_id::text FROM items e JOIN items p ON p.id = e.parent_id WHERE e.id = $1::uuid`, rig.itemForFile(ep3New)).Scan(&newEpShowID); err != nil {
			t.Fatal(err)
		}
		if newEpShowID != showID {
			t.Fatalf("new episode in pre-upgrade second folder got show %s, want %s", newEpShowID, showID)
		}
	})

	t.Run("replaced film with same id and changed year or name keeps title and history", func(t *testing.T) {
		cases := []struct {
			name, before, after string
		}{
			{"year changed", "Harbour Lantern (2001) {tmdb-22}.mkv", "Harbour Lantern (2002) {tmdb-22}.mkv"},
			{"name changed", "Harbour Lantern (2001) {tmdb-22}.mkv", "The Harbour Lantern (2001) {tmdb-22}.mkv"},
			{"year added", "Harbour Lantern {tmdb-22}.mkv", "Harbour Lantern (2002) {tmdb-22}.mkv"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rig := newIDRig(t)
				rig.put("Anchor One (2005).mkv", syntheticVideo("rep-anchor-1"))
				rig.put("Anchor Two (2006).mkv", syntheticVideo("rep-anchor-2"))
				rig.put(tc.before, syntheticVideo("rep-"+tc.name+"-old"))
				rig.scan()
				filmID := rig.itemForFile(tc.before)
				profileID := rig.seedPlace(filmID)

				if err := os.Remove(filepath.Join(rig.filmsDir, tc.before)); err != nil {
					t.Fatal(err)
				}
				rig.put(tc.after, syntheticVideo("rep-"+tc.name+"-new"))
				rig.scan()
				if got := rig.itemForFile(tc.after); got != filmID {
					t.Fatalf("replacement got title %s, want original %s", got, filmID)
				}
				if pos := rig.placePosition(profileID, filmID); pos != 123456 {
					t.Fatalf("watch history position = %d, want 123456", pos)
				}
			})
		}
	})

	t.Run("folder tmdb and file tmdb conflict keeps current match and reports both", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("North Pier (2001) {tmdb-22}/North Pier (2001).mkv", syntheticVideo("folder-file-same-kind"))
		rig.scan()
		filmID := rig.itemForFile("North Pier (2001) {tmdb-22}/North Pier (2001).mkv")
		rig.drain()

		rig.rename("North Pier (2001) {tmdb-22}/North Pier (2001).mkv", "North Pier (2001) {tmdb-22}/North Pier (2001) {tmdb-33}.mkv")
		rig.scan()
		rig.drain()
		pid, desc, _, _ := rig.enrichment(filmID)
		if pid == nil || *pid != 22 || desc != "TMDB 22 facts." {
			t.Fatalf("folder/file same-kind conflict switched match to (%v, %q), want (22, TMDB 22 facts.)", pid, desc)
		}
		if report := rig.report(); !strings.Contains(report, "folder and file naming different identifiers (tmdb-22, tmdb-33)") {
			t.Errorf("scan report missing folder-vs-file conflict notice:\n%s", report)
		}
	})

	t.Run("mistyped id across differing labels still reports not joined", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Harbour Lantern (2001) {tmdb-22}.mkv", syntheticVideo("label-a"))
		rig.put("Glass Quay (2004) - Director's Cut {tmdb-22}.mkv", syntheticVideo("label-b"))
		rig.scan()
		if report := rig.report(); !strings.Contains(report, "share identifier tmdb-22, but have different names or years") {
			t.Errorf("scan report missing cross-label shared-ID notice:\n%s", report)
		}
	})

	t.Run("same name and year cuts or editions sharing id emit no false warning", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Harbour Lantern (2001) {tmdb-22}.mkv", syntheticVideo("cut-main"))
		rig.put("Harbour Lantern (2001) - Director's Cut {tmdb-22}.mkv", syntheticVideo("cut-dir"))
		rig.put("Harbour Lantern (2001) - Part 2 {tmdb-22}.mkv", syntheticVideo("cut-part2"))
		rig.scan()
		if report := rig.report(); strings.Contains(report, "have different names or years") {
			t.Errorf("scan report emitted false different-name warning for same-name cuts:\n%s", report)
		}
	})

	t.Run("exact replacement beats differently named mistyped id regardless of sort order", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("Anchor One (2005).mkv", syntheticVideo("sort-a1"))
		rig.put("Anchor Two (2006).mkv", syntheticVideo("sort-a2"))
		rig.put("Anchor Three (2007).mkv", syntheticVideo("sort-a3"))
		rig.put("Anchor Four (2008).mkv", syntheticVideo("sort-a4"))
		rig.put("Harbour Lantern (2001) {tmdb-22}.mkv", syntheticVideo("sort-orig"))
		rig.scan()
		harbourID := rig.itemForFile("Harbour Lantern (2001) {tmdb-22}.mkv")
		profileID := rig.seedPlace(harbourID)

		if err := os.Remove(filepath.Join(rig.filmsDir, "Harbour Lantern (2001) {tmdb-22}.mkv")); err != nil {
			t.Fatal(err)
		}
		rig.put("Glass Quay (2004) {tmdb-22}.mkv", syntheticVideo("sort-glass"))
		rig.put("Harbour Lantern (2001) {tmdb-22} 1080p.mkv", syntheticVideo("sort-rep"))
		rig.scan()
		if got := rig.itemForFile("Harbour Lantern (2001) {tmdb-22} 1080p.mkv"); got != harbourID {
			t.Fatalf("real replacement got title %s, want %s", got, harbourID)
		}
		if got := rig.itemForFile("Glass Quay (2004) {tmdb-22}.mkv"); got == harbourID {
			t.Fatalf("mistyped Glass Quay stole replaced Harbour Lantern title %s", harbourID)
		}
		if pos := rig.placePosition(profileID, harbourID); pos != 123456 {
			t.Fatalf("watch history position = %d, want 123456", pos)
		}
		if report := rig.report(); !strings.Contains(report, "share identifier tmdb-22, but have different names or years") {
			t.Errorf("scan report missing shared-ID notice:\n%s", report)
		}
	})

	t.Run("renaming or adding year to id-tagged show keeps one show and new episode stays in pre-upgrade folder", func(t *testing.T) {
		rig := newIDRig(t)
		oldEp := "Bacon Cove (2012) {tmdb-200}/Season 01/Bacon Cove S01E01.mkv"
		rig.put(oldEp, syntheticVideo("ren-show-1"))
		rig.scan()
		epID := rig.itemForFile(oldEp)
		var showID string
		if err := rig.pool.QueryRow(context.Background(), `SELECT p.parent_id::text FROM items e JOIN items p ON p.id = e.parent_id WHERE e.id = $1::uuid`, epID).Scan(&showID); err != nil {
			t.Fatal(err)
		}
		rig.rename("Bacon Cove (2012) {tmdb-200}", "Beacon Cove (2012) {tmdb-200}")
		rig.scan()
		newEp := "Beacon Cove (2012) {tmdb-200}/Season 01/Beacon Cove S01E02.mkv"
		rig.put(newEp, syntheticVideo("ren-show-2"))
		rig.scan()
		var showID2, showName string
		if err := rig.pool.QueryRow(context.Background(), `SELECT s.id::text, s.name FROM items e JOIN items p ON p.id = e.parent_id JOIN items s ON s.id = p.parent_id WHERE e.id = $1::uuid`, rig.itemForFile(newEp)).Scan(&showID2, &showName); err != nil {
			t.Fatal(err)
		}
		if showID2 != showID || showName != "Beacon Cove" {
			t.Fatalf("after show rename, new episode got show (%s, %q), want (%s, Beacon Cove)", showID2, showName, showID)
		}
	})

	t.Run("moving episode into another show folder sharing id moves it to that show", func(t *testing.T) {
		rig := newIDRig(t)
		epA := "Beacon Cove (2012) {tmdb-100}/Season 01/Beacon Cove S01E01.mkv"
		epB := "La Cala (2012) {tmdb-100}/Season 01/La Cala S01E01.mkv"
		rig.put(epA, syntheticVideo("move-show-a"))
		rig.put(epB, syntheticVideo("move-show-b"))
		rig.scan()
		var showAID string
		if err := rig.pool.QueryRow(context.Background(), `SELECT p.parent_id::text FROM items e JOIN items p ON p.id = e.parent_id WHERE e.id = $1::uuid`, rig.itemForFile(epA)).Scan(&showAID); err != nil {
			t.Fatal(err)
		}
		moved := "Beacon Cove (2012) {tmdb-100}/Season 01/Beacon Cove S01E02.mkv"
		rig.rename(epB, moved)
		rig.scan()
		var movedShowID string
		if err := rig.pool.QueryRow(context.Background(), `SELECT p.parent_id::text FROM items e JOIN items p ON p.id = e.parent_id WHERE e.id = $1::uuid`, rig.itemForFile(moved)).Scan(&movedShowID); err != nil {
			t.Fatal(err)
		}
		if movedShowID != showAID {
			t.Fatalf("moved episode stayed on show %s, want Beacon Cove %s", movedShowID, showAID)
		}
	})

	t.Run("second show added to shared flat folder stays a separate show", func(t *testing.T) {
		rig := newIDRig(t)
		rig.put("TV/Beacon Cove S01E01.mkv", syntheticVideo("shared-tv-beacon"))
		rig.scan()
		rig.put("TV/La Cala S01E01.mkv", syntheticVideo("shared-tv-cala-1"))
		rig.put("TV/La Cala S01E02.mkv", syntheticVideo("shared-tv-cala-2"))
		rig.scan()
		var liveShows int
		if err := rig.pool.QueryRow(context.Background(), `SELECT count(*) FROM items WHERE kind = 'show' AND hidden_since IS NULL AND merged_into IS NULL`).Scan(&liveShows); err != nil {
			t.Fatal(err)
		}
		if liveShows != 2 {
			t.Fatalf("shared TV folder produced %d live shows, want 2", liveShows)
		}
		if rig.itemForFile("TV/Beacon Cove S01E01.mkv") == rig.itemForFile("TV/La Cala S01E01.mkv") {
			t.Fatalf("La Cala S01E01 was filed under Beacon Cove S01E01")
		}
	})

	t.Run("id-less and year-fixed replacements beat sorting-earlier mistyped id", func(t *testing.T) {
		cases := []struct {
			name, replacement string
		}{
			{"id-less exact name and year", "Harbour Lantern (2001).mkv"},
			{"year-fixed with matching id", "Harbour Lantern (2002) {tmdb-22}.mkv"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rig := newIDRig(t)
				rig.put("Anchor One (2005).mkv", syntheticVideo("prio-a1"))
				rig.put("Anchor Two (2006).mkv", syntheticVideo("prio-a2"))
				rig.put("Anchor Three (2007).mkv", syntheticVideo("prio-a3"))
				rig.put("Anchor Four (2008).mkv", syntheticVideo("prio-a4"))
				rig.put("Harbour Lantern (2001) {tmdb-22}.mkv", syntheticVideo("prio-orig"))
				rig.scan()
				harbourID := rig.itemForFile("Harbour Lantern (2001) {tmdb-22}.mkv")
				profileID := rig.seedPlace(harbourID)

				if err := os.Remove(filepath.Join(rig.filmsDir, "Harbour Lantern (2001) {tmdb-22}.mkv")); err != nil {
					t.Fatal(err)
				}
				rig.put("Glass Quay (2004) {tmdb-22}.mkv", syntheticVideo("prio-glass"))
				rig.put(tc.replacement, syntheticVideo("prio-rep"))
				rig.scan()
				if got := rig.itemForFile(tc.replacement); got != harbourID {
					t.Fatalf("replacement %s got title %s, want original %s", tc.replacement, got, harbourID)
				}
				if got := rig.itemForFile("Glass Quay (2004) {tmdb-22}.mkv"); got == harbourID {
					t.Fatalf("mistyped Glass Quay stole replaced Harbour Lantern title %s", harbourID)
				}
				if pos := rig.placePosition(profileID, harbourID); pos != 123456 {
					t.Fatalf("watch history position = %d, want 123456", pos)
				}
			})
		}
	})
}

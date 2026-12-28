//go:build integration

package finding_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/place"
)

type filterSeed struct {
	env     *collectionEnv
	nextOrd int64
}

func newFilterSeed(t *testing.T) *filterSeed {
	t.Helper()
	return &filterSeed{env: newCollectionEnv(t)}
}

func (s *filterSeed) film(name string, year int, label string) string {
	s.env.t.Helper()
	s.nextOrd++
	sortName, sortGroup := strings.ToLower(name), strings.ToUpper(name[:1])
	var id string
	var yearArg any
	if year > 0 {
		yearArg = year
	}
	err := s.env.pool.QueryRow(context.Background(),
		`INSERT INTO items (id, kind, name, year, label, sort_name, sort_group, name_key, added_order, created)
		VALUES (gen_random_uuid(), 'film', $1, $2, $3, $4, $5, $6, $7, $7) RETURNING id::text`,
		name, yearArg, label, sortName, sortGroup, name, s.nextOrd).Scan(&id)
	if err != nil {
		s.env.t.Fatal(err)
	}
	return id
}

func (s *filterSeed) show(name string, year int) string {
	s.env.t.Helper()
	s.nextOrd++
	sortName, sortGroup := strings.ToLower(name), strings.ToUpper(name[:1])
	var id string
	var yearArg any
	if year > 0 {
		yearArg = year
	}
	err := s.env.pool.QueryRow(context.Background(),
		`INSERT INTO items (id, kind, name, year, sort_name, sort_group, name_key, added_order, created)
		VALUES (gen_random_uuid(), 'show', $1, $2, $3, $4, $5, $6, $6) RETURNING id::text`,
		name, yearArg, sortName, sortGroup, name, s.nextOrd).Scan(&id)
	if err != nil {
		s.env.t.Fatal(err)
	}
	return id
}

func (s *filterSeed) season(showID string, number int, hidden bool) string {
	s.env.t.Helper()
	s.nextOrd++
	var hiddenAt any
	if hidden {
		hiddenAt = time.Now().UTC()
	}
	var id string
	err := s.env.pool.QueryRow(context.Background(),
		`INSERT INTO items (id, kind, parent_id, name, season, hidden_since, added_order, created)
		VALUES (gen_random_uuid(), 'season', $1::uuid, $2, $3, $4, $5, $5) RETURNING id::text`,
		showID, fmt.Sprintf("Season %d", number), number, hiddenAt, s.nextOrd).Scan(&id)
	if err != nil {
		s.env.t.Fatal(err)
	}
	return id
}

func (s *filterSeed) episode(seasonID string, number int, hidden bool) string {
	s.env.t.Helper()
	s.nextOrd++
	var hiddenAt any
	if hidden {
		hiddenAt = time.Now().UTC()
	}
	var id string
	err := s.env.pool.QueryRow(context.Background(),
		`INSERT INTO items (id, kind, parent_id, name, episode, hidden_since, added_order, created)
		VALUES (gen_random_uuid(), 'episode', $1::uuid, $2, $3, $4, $5, $5) RETURNING id::text`,
		seasonID, fmt.Sprintf("Episode %d", number), number, hiddenAt, s.nextOrd).Scan(&id)
	if err != nil {
		s.env.t.Fatal(err)
	}
	return id
}

func (s *filterSeed) genres(itemID string, genres ...string) {
	s.env.t.Helper()
	facts, err := json.Marshal(map[string]any{"genres": genres})
	if err != nil {
		s.env.t.Fatal(err)
	}
	_, err = s.env.pool.Exec(context.Background(),
		`INSERT INTO title_enrichment (item_id, provider, facts) VALUES ($1::uuid, 'tmdb', $2::jsonb)
		ON CONFLICT (item_id) DO UPDATE SET facts = EXCLUDED.facts`,
		itemID, string(facts))
	if err != nil {
		s.env.t.Fatal(err)
	}
}

func (s *filterSeed) copyWithTracks(itemID, state, readingState string, tracks []map[string]any) string {
	s.env.t.Helper()
	payload, err := json.Marshal(map[string]any{"tracks": tracks})
	if err != nil {
		s.env.t.Fatal(err)
	}
	ctx := context.Background()
	var sourceID, readingID string
	etag := fmt.Sprintf("etag-%d", s.nextOrd+1)
	s.nextOrd++
	err = s.env.pool.QueryRow(ctx,
		`INSERT INTO media_sources (id, item_id, store_key, object_etag, size, location, content_identity, state, checked_token)
		VALUES (gen_random_uuid(), $1::uuid, $2, $3, 1024, 'films', '', $4, $3) RETURNING id::text`,
		itemID, "key-"+etag+".mkv", etag, state).Scan(&sourceID)
	if err != nil {
		s.env.t.Fatal(err)
	}
	err = s.env.pool.QueryRow(ctx,
		`INSERT INTO readings (id, kind, media_source_id, token, state, tracks)
		VALUES (gen_random_uuid(), 'video', $1::uuid, $2, $3, $4::jsonb) RETURNING id::text`,
		sourceID, etag, readingState, string(payload)).Scan(&readingID)
	if err != nil {
		s.env.t.Fatal(err)
	}
	if _, err := s.env.pool.Exec(ctx,
		`UPDATE media_sources SET reading_id = $2::uuid WHERE id = $1::uuid`, sourceID, readingID); err != nil {
		s.env.t.Fatal(err)
	}
	return sourceID
}

func (s *filterSeed) sidecar(sourceID, key, readingState string, checked bool, tracks []map[string]any) {
	s.env.t.Helper()
	payload, err := json.Marshal(map[string]any{"tracks": tracks})
	if err != nil {
		s.env.t.Fatal(err)
	}
	ctx := context.Background()
	var readingID string
	err = s.env.pool.QueryRow(ctx,
		`INSERT INTO readings (id, kind, media_source_id, token, state, tracks)
		VALUES (gen_random_uuid(), 'subtitle', $1::uuid, $2, $3, $4::jsonb) RETURNING id::text`,
		sourceID, key, readingState, string(payload)).Scan(&readingID)
	if err != nil {
		s.env.t.Fatal(err)
	}
	var checkedToken any
	if checked {
		checkedToken = "tok-" + key
	}
	if _, err := s.env.pool.Exec(ctx,
		`INSERT INTO side_files (media_source_id, key, reading_id, checked_token)
		VALUES ($1::uuid, $2, $3::uuid, $4)`,
		sourceID, key, readingID, checkedToken); err != nil {
		s.env.t.Fatal(err)
	}
}

func (s *filterSeed) recordPlace(profileID, titleID string, posMs int64, movedAt time.Time, finished bool) {
	s.env.t.Helper()
	var playedAt any
	if finished {
		playedAt = movedAt
	}
	if _, err := s.env.pool.Exec(context.Background(),
		`INSERT INTO places (profile_id, title_id, position_ms, moved_at, played_at)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5)
		ON CONFLICT (profile_id, title_id) DO UPDATE SET
			position_ms = EXCLUDED.position_ms,
			moved_at = EXCLUDED.moved_at,
			played_at = GREATEST(places.played_at, EXCLUDED.played_at)`,
		profileID, titleID, posMs, movedAt, playedAt); err != nil {
		s.env.t.Fatal(err)
	}
}

func audioTrack(lang string, unreadable bool) map[string]any {
	t := map[string]any{"kind": "audio", "codec": "aac"}
	if lang != "" {
		t["language"] = lang
	}
	if unreadable {
		t["unreadable"] = true
	}
	return t
}

func subTrack(lang string, text, image, unreadable bool) map[string]any {
	t := map[string]any{"kind": "subtitle", "codec": "subrip", "text": text, "image": image}
	if lang != "" {
		t["language"] = lang
	}
	if unreadable {
		t["unreadable"] = true
	}
	return t
}

func (e *collectionEnv) getWithDevice(dev testDevice, path string) (int, []byte) {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.server.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+dev.credential)
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 0, 1024)
	tmp := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if readErr != nil {
			break
		}
	}
	return resp.StatusCode, buf
}

func listNames(t *testing.T, e *collectionEnv, dev testDevice, kind string, q url.Values) []string {
	t.Helper()
	params := url.Values{}
	for k, v := range q {
		params[k] = slices.Clone(v)
	}
	if !params.Has("limit") {
		params.Set("limit", "200")
	}
	var out []string
	for pages := 0; pages < 100; pages++ {
		path := "/api/v1/" + kind
		if enc := params.Encode(); enc != "" {
			path += "?" + enc
		}
		status, body := e.getWithDevice(dev, path)
		if status != http.StatusOK {
			t.Fatalf("GET %s: status %d, body %s", path, status, body)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatal(err)
		}
		var entries []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw[kind], &entries); err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			out = append(out, entry.Name)
		}
		var next *string
		if err := json.Unmarshal(raw["next"], &next); err != nil {
			t.Fatal(err)
		}
		if next == nil {
			return out
		}
		params.Set("from", *next)
	}
	t.Fatalf("list %s did not end", kind)
	return nil
}

func readFacets(t *testing.T, e *collectionEnv, dev testDevice, kind string) (genres, audio, subs []string) {
	t.Helper()
	status, body := e.getWithDevice(dev, "/api/v1/"+kind+"/filters")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/%s/filters: status %d, body %s", kind, status, body)
	}
	var out struct {
		Genres            []string `json:"genres"`
		AudioLanguages    []string `json:"audioLanguages"`
		SubtitleLanguages []string `json:"subtitleLanguages"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.Genres == nil || out.AudioLanguages == nil || out.SubtitleLanguages == nil {
		t.Fatalf("facets must emit arrays, never null: %s", body)
	}
	return out.Genres, out.AudioLanguages, out.SubtitleLanguages
}

func readLetters(t *testing.T, e *collectionEnv, dev testDevice, kind string, q url.Values) []struct {
	Letter string `json:"letter"`
	From   string `json:"from"`
} {
	t.Helper()
	path := "/api/v1/" + kind + "/letters"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	status, body := e.getWithDevice(dev, path)
	if status != http.StatusOK {
		t.Fatalf("GET %s: status %d, body %s", path, status, body)
	}
	var out struct {
		Letters []struct {
			Letter string `json:"letter"`
			From   string `json:"from"`
		} `json:"letters"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out.Letters
}

func expectInvalid(t *testing.T, e *collectionEnv, dev testDevice, path string) {
	t.Helper()
	status, body := e.getWithDevice(dev, path)
	var refusal struct {
		Reason string `json:"reason"`
		Action string `json:"action"`
	}
	_ = json.Unmarshal(body, &refusal)
	if status != http.StatusBadRequest || refusal.Reason != "invalid-request" || refusal.Action != "update-app" {
		t.Errorf("GET %s: status %d body %s, want 400 invalid-request", path, status, body)
	}
}

func TestFilmLibraryFiltersFacetsLettersAndCursors(t *testing.T) {
	s := newFilterSeed(t)
	e := s.env
	ctx := context.Background()
	acct, profA := e.addAccount("viewer-a")
	profB := e.addProfile(acct, "Profile B")
	devA := e.addNativeDevice(acct, profA)
	devB := e.addNativeDevice(acct, profB)

	// Amber Bay: Drama + Mystery, finished by playing, eng audio + spa sidecar sub + unreadable fra audio + und/zxx.
	amber := s.film("Amber Bay", 2020, "")
	s.genres(amber, "Drama", "Mystery")
	amberSrc := s.copyWithTracks(amber, "present", "read", []map[string]any{
		audioTrack("eng-US", false),
		audioTrack("fra", true), // unreadable audio must not match or appear in facets
		audioTrack("und", false),
		audioTrack("zxx", false),
		subTrack("eng", false, false, false), // neither text nor image
		subTrack("ita", true, false, true),   // unreadable subtitle
	})
	s.sidecar(amberSrc, "amber.spa.srt", "read", true, []map[string]any{subTrack("spa-MX", true, false, false)})
	s.sidecar(amberSrc, "amber.deu.srt", "read", false, []map[string]any{subTrack("deu", true, false, false)}) // unchecked

	// Birch Lane: Drama, marked watched then started on a rewatch; two split versions (no single version has both eng audio and eng sub).
	birch := s.film("Birch Lane", 2018, "")
	s.genres(birch, "drama") // lowercase duplicate of Drama for facet dedup
	s.copyWithTracks(birch, "present", "read", []map[string]any{audioTrack("eng", false), subTrack("fra", false, true, false)})
	s.copyWithTracks(birch, "present", "read", []map[string]any{audioTrack("jpn", false), subTrack("eng", true, false, false)})

	// Cedar Point: Sci-Fi, marked watched then unmarked -> unwatched. Held copy with por-BR audio + image sub.
	cedar := s.film("Cedar Point", 2022, "")
	s.genres(cedar, "Sci-Fi")
	s.copyWithTracks(cedar, "held", "read", []map[string]any{audioTrack("por-BR", false), subTrack("por-BR", false, true, false)})

	// Dune Road: no genres, no read version, merged alias holds watched state.
	dune := s.film("Dune Road", 2015, "")
	duneAlias := s.film("Dune Alias", 2015, "")
	if _, err := e.pool.Exec(ctx, `UPDATE items SET merged_into = $1::uuid WHERE id = $2::uuid`, dune, duneAlias); err != nil {
		t.Fatal(err)
	}
	s.copyWithTracks(dune, "present", "waiting", []map[string]any{audioTrack("kor", false)})

	// Harbor Gate: Comedy, stopped part-way (unwatched).
	harbor := s.film("Harbor Gate", 2019, "")
	s.genres(harbor, "Comedy")
	s.copyWithTracks(harbor, "present", "read", []map[string]any{audioTrack("eng", false), subTrack("spa", true, false, false)})

	baseTime := time.Now().UTC().Add(-time.Hour)
	// Initially profile A has zero watched titles: watched=true must return empty.
	if got := listNames(t, e, devA, "films", url.Values{"watched": {"true"}}); len(got) != 0 {
		t.Fatalf("with zero watched titles, watched=true returned %v", got)
	}
	if letters := readLetters(t, e, devA, "films", url.Values{"watched": {"true"}}); len(letters) != 0 {
		t.Fatalf("with zero watched titles, letters watched=true returned %v", letters)
	}
	if got := listNames(t, e, devA, "films", url.Values{"watched": {"false"}}); !slices.Equal(got, []string{"Amber Bay", "Birch Lane", "Cedar Point", "Dune Road", "Harbor Gate"}) {
		t.Fatalf("with zero watched titles, watched=false returned %v", got)
	}

	// Set watched states for profile A.
	s.recordPlace(profA, amber, 0, baseTime, true)
	// Rewatch Amber part-way: must stay watched.
	s.recordPlace(profA, amber, 5000, baseTime.Add(5*time.Minute), false)
	if err := place.Mark(ctx, e.pool, profA, birch, true); err != nil {
		t.Fatal(err)
	}
	// Rewatch Birch after marking watched: must stay watched.
	s.recordPlace(profA, birch, 12000, time.Now().UTC().Add(time.Second), false)
	s.recordPlace(profA, cedar, 0, baseTime, true)
	if err := place.Mark(ctx, e.pool, profA, cedar, false); err != nil {
		t.Fatal(err)
	}
	// Dune watched via its merged alias.
	s.recordPlace(profA, duneAlias, 0, baseTime, true)
	// Harbor stopped part-way only.
	s.recordPlace(profA, harbor, 9000, baseTime, false)

	// Unfiltered facets exclude unreadable/unchecked/non-choosable/unknown/waiting tracks.
	genres, audio, subs := readFacets(t, e, devA, "films")
	if !slices.Equal(genres, []string{"Comedy", "Drama", "Mystery", "Sci-Fi"}) {
		t.Errorf("film genres facet = %v", genres)
	}
	if !slices.Equal(audio, []string{"eng", "jpn", "por"}) {
		t.Errorf("film audio facet = %v", audio)
	}
	if !slices.Equal(subs, []string{"eng", "fra", "por", "spa"}) {
		t.Errorf("film subtitle facet = %v", subs)
	}

	// Individual and combined filters.
	cases := []struct {
		name  string
		dev   testDevice
		query url.Values
		want  []string
	}{
		{"unfiltered", devA, url.Values{}, []string{"Amber Bay", "Birch Lane", "Cedar Point", "Dune Road", "Harbor Gate"}},
		{"genre single case-insensitive", devA, url.Values{"genre": {"drama"}}, []string{"Amber Bay", "Birch Lane"}},
		{"genre OR", devA, url.Values{"genre": {"Mystery", "Comedy"}}, []string{"Amber Bay", "Harbor Gate"}},
		{"watched profile A", devA, url.Values{"watched": {"true"}}, []string{"Amber Bay", "Birch Lane", "Dune Road"}},
		{"unwatched profile A", devA, url.Values{"watched": {"false"}}, []string{"Cedar Point", "Harbor Gate"}},
		{"watched profile B isolated", devB, url.Values{"watched": {"true"}}, nil},
		{"audio base normalized", devA, url.Values{"audioLanguage": {"pt-PT"}}, []string{"Cedar Point"}},
		{"audio OR", devA, url.Values{"audioLanguage": {"jpn", "por"}}, []string{"Birch Lane", "Cedar Point"}},
		{"audio eng", devA, url.Values{"audioLanguage": {"en-GB"}}, []string{"Amber Bay", "Birch Lane", "Harbor Gate"}},
		{"subtitle eng", devA, url.Values{"subtitleLanguage": {"eng"}}, []string{"Birch Lane"}},
		{"same version audio+sub excludes split Birch", devA, url.Values{"audioLanguage": {"eng"}, "subtitleLanguage": {"eng"}}, nil},
		{"same version audio+sidecar sub matches Amber+Harbor", devA, url.Values{"audioLanguage": {"eng"}, "subtitleLanguage": {"spa"}}, []string{"Amber Bay", "Harbor Gate"}},
		{"combined AND", devA, url.Values{"genre": {"Drama"}, "watched": {"true"}, "audioLanguage": {"eng"}, "subtitleLanguage": {"spa"}}, []string{"Amber Bay"}},
		{"unreadable audio excluded", devA, url.Values{"audioLanguage": {"fra"}}, nil},
		{"unchecked sidecar excluded", devA, url.Values{"subtitleLanguage": {"deu"}}, nil},
		{"unreadable sub excluded", devA, url.Values{"subtitleLanguage": {"ita"}}, nil},
		{"waiting version excluded", devA, url.Values{"audioLanguage": {"kor"}}, nil},
		{"no match returns empty list", devA, url.Values{"genre": {"Western"}}, nil},
		{"sort year desc filtered", devA, url.Values{"genre": {"Drama", "Sci-Fi"}, "sort": {"year"}, "order": {"desc"}}, []string{"Cedar Point", "Amber Bay", "Birch Lane"}},
		{"sort added desc filtered", devA, url.Values{"genre": {"Drama", "Comedy"}, "sort": {"added"}, "order": {"desc"}}, []string{"Harbor Gate", "Birch Lane", "Amber Bay"}},
		{"paging limit 1 exact", devA, url.Values{"audioLanguage": {"eng"}, "limit": {"1"}}, []string{"Amber Bay", "Birch Lane", "Harbor Gate"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := listNames(t, e, tc.dev, "films", tc.query)
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}

	// Filter-aware letter jumps (asc and desc).
	dramaQ := url.Values{"genre": {"Drama", "Comedy"}, "order": {"asc"}}
	letters := readLetters(t, e, devA, "films", dramaQ)
	var gotLetters []string
	for _, l := range letters {
		gotLetters = append(gotLetters, l.Letter)
	}
	if !slices.Equal(gotLetters, []string{"A", "B", "H"}) {
		t.Fatalf("filtered film letters asc = %v, want [A B H]", gotLetters)
	}
	// Jump to B lands on Birch Lane, followed by Harbor Gate.
	jumpQ := url.Values{"genre": {"Drama", "Comedy"}, "sort": {"name"}, "order": {"asc"}, "from": {letters[1].From}}
	if got := listNames(t, e, devA, "films", jumpQ); !slices.Equal(got, []string{"Birch Lane", "Harbor Gate"}) {
		t.Errorf("jump to B got %v, want [Birch Lane Harbor Gate]", got)
	}

	dramaDesc := url.Values{"genre": {"Drama", "Comedy"}, "order": {"desc"}}
	lettersDesc := readLetters(t, e, devA, "films", dramaDesc)
	gotLetters = nil
	for _, l := range lettersDesc {
		gotLetters = append(gotLetters, l.Letter)
	}
	if !slices.Equal(gotLetters, []string{"H", "B", "A"}) {
		t.Fatalf("filtered film letters desc = %v, want [H B A]", gotLetters)
	}
	jumpDesc := url.Values{"genre": {"Drama", "Comedy"}, "sort": {"name"}, "order": {"desc"}, "from": {lettersDesc[1].From}}
	if got := listNames(t, e, devA, "films", jumpDesc); !slices.Equal(got, []string{"Birch Lane", "Amber Bay"}) {
		t.Errorf("desc jump to B got %v, want [Birch Lane Amber Bay]", got)
	}

	// Strict cursor validation.
	_, body := e.getWithDevice(devA, "/api/v1/films?genre=Drama&limit=1")
	var dramaPage struct {
		Next string `json:"next"`
	}
	_ = json.Unmarshal(body, &dramaPage)
	if dramaPage.Next == "" {
		t.Fatal("expected cursor from Drama limit=1")
	}
	// Same filter in different case/order succeeds.
	if status, _ := e.getWithDevice(devA, "/api/v1/films?genre=drama&from="+url.QueryEscape(dramaPage.Next)); status != http.StatusOK {
		t.Errorf("equivalent canonicalized genre cursor rejected with %d", status)
	}
	// Mismatched filter, unfiltered, or letter cursor from another filter are refused.
	expectInvalid(t, e, devA, "/api/v1/films?genre=Comedy&from="+url.QueryEscape(dramaPage.Next))
	expectInvalid(t, e, devA, "/api/v1/films?from="+url.QueryEscape(dramaPage.Next))
	expectInvalid(t, e, devA, "/api/v1/films?genre=Drama&watched=true&from="+url.QueryEscape(dramaPage.Next))
	expectInvalid(t, e, devA, "/api/v1/films?genre=Western&from="+url.QueryEscape(letters[0].From))
	expectInvalid(t, e, devA, "/api/v1/films?audioLanguage=und")
	expectInvalid(t, e, devA, "/api/v1/films?watched=maybe")

	_, unfiltBody := e.getWithDevice(devA, "/api/v1/films?limit=1")
	var unfiltPage struct {
		Next string `json:"next"`
	}
	_ = json.Unmarshal(unfiltBody, &unfiltPage)
	expectInvalid(t, e, devA, "/api/v1/films?genre=Drama&from="+url.QueryEscape(unfiltPage.Next))
}

func TestShowLibraryFiltersFacetsAndLetters(t *testing.T) {
	s := newFilterSeed(t)
	e := s.env
	ctx := context.Background()
	acct, profA := e.addAccount("show-viewer-a")
	devA := e.addNativeDevice(acct, profA)

	// Show 1: "Albatross" — own genre Drama, 2 regular episodes both watched, 1 unwatched special with jpn audio & Horror genre.
	albatross := s.show("Albatross", 2021)
	s.genres(albatross, "Drama")
	albS1 := s.season(albatross, 1, false)
	albE1 := s.episode(albS1, 1, false)
	albE2 := s.episode(albS1, 2, false)
	albE3Hidden := s.episode(albS1, 3, true) // hidden unwatched episode does not make show unwatched
	albSp := s.season(albatross, 0, false)
	albSpE1 := s.episode(albSp, 1, false)
	s.genres(albSpE1, "Horror")
	s.copyWithTracks(albE1, "present", "read", []map[string]any{audioTrack("eng", false), subTrack("spa", true, false, false)})
	s.copyWithTracks(albE2, "present", "read", []map[string]any{audioTrack("fra", false)})
	s.copyWithTracks(albE3Hidden, "present", "read", []map[string]any{audioTrack("rus", false)})
	s.copyWithTracks(albSpE1, "present", "read", []map[string]any{audioTrack("jpn", false), subTrack("jpn", true, false, false)})

	// Show 2: "Beacon" — no show-level genre, regular episode has Mystery genre, split languages across episodes (ep1 eng audio/fra sub, ep2 jpn audio/eng sub).
	beacon := s.show("Beacon", 2023)
	beaS1 := s.season(beacon, 1, false)
	beaE1 := s.episode(beaS1, 1, false)
	beaE2 := s.episode(beaS1, 2, false)
	s.genres(beaE1, "Mystery")
	s.copyWithTracks(beaE1, "present", "read", []map[string]any{audioTrack("eng", false), subTrack("fra", true, false, false)})
	beaE2Src := s.copyWithTracks(beaE2, "present", "read", []map[string]any{audioTrack("kor", false)})
	s.sidecar(beaE2Src, "beacon.e2.eng.srt", "read", true, []map[string]any{subTrack("eng", true, false, false)})

	// Show 3: "Cove" — only a special (no regular episodes) -> always unwatched.
	cove := s.show("Cove", 2019)
	s.genres(cove, "Documentary")
	coveSp := s.season(cove, 0, false)
	coveSpE1 := s.episode(coveSp, 1, false)
	s.copyWithTracks(coveSpE1, "present", "read", []map[string]any{audioTrack("deu", false)})

	// Mark Albatross watched via place.Mark (covers regular episodes only); Beacon has only ep1 watched.
	if err := place.Mark(ctx, e.pool, profA, albatross, true); err != nil {
		t.Fatal(err)
	}
	s.recordPlace(profA, beaE1, 0, time.Now().UTC(), true)
	// Even marking Cove's special watched must keep Cove unwatched (no regular episodes).
	s.recordPlace(profA, coveSpE1, 0, time.Now().UTC(), true)

	// Unfiltered show facets exclude specials and hidden episodes.
	genres, audio, subs := readFacets(t, e, devA, "shows")
	if !slices.Equal(genres, []string{"Documentary", "Drama", "Mystery"}) {
		t.Errorf("show genres facet = %v", genres)
	}
	if !slices.Equal(audio, []string{"eng", "fra", "kor"}) {
		t.Errorf("show audio facet = %v", audio)
	}
	if !slices.Equal(subs, []string{"eng", "fra", "spa"}) {
		t.Errorf("show subtitle facet = %v", subs)
	}

	cases := []struct {
		name  string
		query url.Values
		want  []string
	}{
		{"watched shows", url.Values{"watched": {"true"}}, []string{"Albatross"}},
		{"unwatched shows includes empty-regular Cove", url.Values{"watched": {"false"}}, []string{"Beacon", "Cove"}},
		{"show own genre", url.Values{"genre": {"Drama"}}, []string{"Albatross"}},
		{"show episode genre", url.Values{"genre": {"Mystery"}}, []string{"Beacon"}},
		{"special genre excluded", url.Values{"genre": {"Horror"}}, nil},
		{"special audio excluded", url.Values{"audioLanguage": {"jpn"}}, nil},
		{"regular sidecar subtitle included", url.Values{"subtitleLanguage": {"eng"}}, []string{"Beacon"}},
		{"split episodes do not satisfy audio+sub together", url.Values{"audioLanguage": {"eng"}, "subtitleLanguage": {"eng"}}, nil},
		{"same episode satisfies audio+sub together", url.Values{"audioLanguage": {"eng"}, "subtitleLanguage": {"spa"}}, []string{"Albatross"}},
		{"year asc filtered", url.Values{"watched": {"false"}, "sort": {"year"}, "order": {"asc"}}, []string{"Cove", "Beacon"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := listNames(t, e, devA, "shows", tc.query)
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}

	// Letter jump on filtered shows.
	letters := readLetters(t, e, devA, "shows", url.Values{"watched": {"false"}, "order": {"asc"}})
	if len(letters) != 2 || letters[0].Letter != "B" || letters[1].Letter != "C" {
		t.Fatalf("filtered show letters = %+v, want B and C", letters)
	}
	if got := listNames(t, e, devA, "shows", url.Values{"watched": {"false"}, "from": {letters[1].From}}); !slices.Equal(got, []string{"Cove"}) {
		t.Errorf("show jump to C got %v, want [Cove]", got)
	}
}

func TestFilterQueryPlansOnLargeLibrary(t *testing.T) {
	s := newFilterSeed(t)
	ctx := context.Background()
	_, prof := s.env.addAccount("scale-viewer")

	// Seed 2,000 films with enrichment genres, checked readings, and watched marks.
	_, err := s.env.pool.Exec(ctx, `
		WITH nums AS (SELECT generate_series(1, 2000) AS n),
		ins_items AS (
			INSERT INTO items (id, kind, name, year, sort_name, sort_group, name_key, added_order, created)
			SELECT gen_random_uuid(), 'film',
				'Film ' || lpad(n::text, 4, '0'),
				1950 + (n % 75),
				'film ' || lpad(n::text, 4, '0'),
				'F',
				'Film ' || lpad(n::text, 4, '0'),
				n,
				n
			FROM nums
			RETURNING id, added_order
		),
		ins_enrich AS (
			INSERT INTO title_enrichment (item_id, provider, facts)
			SELECT id, 'tmdb', jsonb_build_object('genres', jsonb_build_array(
				CASE WHEN added_order % 5 = 0 THEN 'Sci-Fi' ELSE 'Drama' END,
				CASE WHEN added_order % 3 = 0 THEN 'Mystery' ELSE 'Action' END
			))
			FROM ins_items
		),
		ins_src AS (
			INSERT INTO media_sources (id, item_id, store_key, object_etag, size, location, content_identity, state, checked_token)
			SELECT gen_random_uuid(), id, 'scale-' || added_order || '.mkv', 'et-' || added_order, 1024, 'films', '', 'present', 'et-' || added_order
			FROM ins_items
			RETURNING id, object_etag
		),
		ins_read AS (
			INSERT INTO readings (id, kind, media_source_id, token, state, tracks)
			SELECT gen_random_uuid(), 'video', id, object_etag, 'read',
				CASE WHEN (split_part(object_etag, '-', 2)::int % 4) = 0
					THEN '{"tracks":[{"kind":"audio","codec":"aac","language":"eng"},{"kind":"subtitle","codec":"subrip","text":true,"language":"spa"}]}'::jsonb
					ELSE '{"tracks":[{"kind":"audio","codec":"aac","language":"fra"},{"kind":"subtitle","codec":"subrip","text":true,"language":"eng"}]}'::jsonb
				END
			FROM ins_src
		)
		INSERT INTO places (profile_id, title_id, position_ms, moved_at, played_at)
		SELECT $1::uuid, id, 0, now(), now() FROM ins_items WHERE added_order % 2 = 0
	`, prof)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.env.pool.Exec(ctx, `UPDATE media_sources m SET reading_id = r.id FROM readings r WHERE r.media_source_id = m.id`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.env.pool.Exec(ctx, `ANALYZE items, title_enrichment, media_sources, readings, side_files, places, place_watched_marks`); err != nil {
		t.Fatal(err)
	}

	var checkedCount int
	if err := s.env.pool.QueryRow(ctx, `SELECT count(*) FROM checked_sources WHERE reading_state = 'read'`).Scan(&checkedCount); err != nil {
		t.Fatal(err)
	}
	if checkedCount != 2000 {
		t.Fatalf("seeded %d checked_sources rows, want 2000", checkedCount)
	}

	var watchedIDs []string
	watchedIDs, err = place.WatchedTitleIDs(ctx, s.env.pool, prof)
	if err != nil {
		t.Fatal(err)
	}

	explain := func(label, sql string, args ...any) {
		t.Helper()
		rows, err := s.env.pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+sql, args...)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		defer rows.Close()
		t.Logf("=== %s ===", label)
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			t.Log(line)
		}
	}

	explain("2000-film filtered page (genre+watched+audio+sub, limit 61)",
		`SELECT id FROM items WHERE kind = 'film' AND hidden_since IS NULL AND merged_into IS NULL
			AND id = ANY($1::uuid[])
			AND EXISTS (
				SELECT 1 FROM title_enrichment te WHERE te.item_id = items.id
					AND jsonb_typeof(te.facts->'genres') = 'array'
					AND EXISTS (SELECT 1 FROM jsonb_array_elements(te.facts->'genres') AS g WHERE jsonb_typeof(g) = 'string' AND lower(btrim(g #>> '{}')) = ANY($2::text[]))
			)
			AND EXISTS (
				SELECT 1 FROM checked_sources c WHERE c.item_id = items.id AND c.state IN ('present', 'held') AND c.reading_state = 'read'
					AND jsonb_typeof(c.tracks->'tracks') = 'array'
					AND EXISTS (SELECT 1 FROM jsonb_array_elements(c.tracks->'tracks') AS t WHERE t->>'kind' = 'audio' AND lower(split_part(btrim(t->>'language'), '-', 1)) = ANY($3::text[]))
					AND EXISTS (SELECT 1 FROM jsonb_array_elements(c.tracks->'tracks') AS t WHERE t->>'kind' = 'subtitle' AND (COALESCE((t->>'text')::boolean, false) OR COALESCE((t->>'image')::boolean, false)) AND lower(split_part(btrim(t->>'language'), '-', 1)) = ANY($4::text[]))
			)
		ORDER BY sort_name ASC, COALESCE(year, 10000) ASC, left(label, 40) COLLATE "C" ASC, id ASC LIMIT 61`,
		watchedIDs, []string{"sci-fi"}, []string{"eng"}, []string{"spa"})

	explain("2000-film facets languages",
		`WITH target AS (SELECT id FROM items WHERE kind = 'film' AND hidden_since IS NULL AND merged_into IS NULL),
		copies AS (SELECT c.id, c.reading_id FROM target t JOIN checked_sources c ON c.item_id = t.id WHERE c.state IN ('present', 'held') AND c.reading_state = 'read'),
		reading_ids AS (
			SELECT DISTINCT reading_id AS id FROM copies
			UNION
			SELECT DISTINCT sf.reading_id AS id FROM copies c JOIN side_files sf ON sf.media_source_id = c.id JOIN readings sr ON sr.id = sf.reading_id WHERE sf.checked_token IS NOT NULL AND sr.state = 'read'
		)
		SELECT DISTINCT t->>'kind' AS kind, lower(split_part(btrim(t->>'language'), '-', 1)) AS lang
		FROM reading_ids ri JOIN readings r ON r.id = ri.id
		CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(r.tracks->'tracks') = 'array' THEN r.tracks->'tracks' ELSE '[]'::jsonb END) AS t
		WHERE jsonb_typeof(t->'language') = 'string' AND lower(split_part(btrim(t->>'language'), '-', 1)) NOT IN ('', 'und', 'zxx', 'mul', 'mis', 'zzz')
		ORDER BY kind, lang`)
}

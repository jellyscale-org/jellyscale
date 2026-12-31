//go:build integration

package collection

import (
	"bytes"
	"cmp"
	"context"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// nfoStore is a films location that counts its NFO reads and can refuse them.
type nfoStore struct {
	Files
	mu     sync.Mutex
	reads  []string
	refuse bool
}

func (counted *nfoStore) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	if strings.HasSuffix(key, ".nfo") {
		counted.mu.Lock()
		counted.reads = append(counted.reads, key)
		refuse := counted.refuse
		counted.mu.Unlock()
		if refuse {
			return nil, store.ErrTimeout
		}
	}
	return counted.Files.ReadRange(ctx, key, from, length, version)
}

func (counted *nfoStore) takeReads() []string {
	counted.mu.Lock()
	defer counted.mu.Unlock()
	out := counted.reads
	counted.reads = nil
	return out
}

type nfoRig struct {
	*idRig
	files *nfoStore
}

func newNFORig(t *testing.T) *nfoRig {
	t.Helper()
	rig := newIDRig(t)
	files := &nfoStore{Files: rig.scanner.Locations[0].Files}
	rig.scanner.Locations[0].Files = files
	return &nfoRig{rig, files}
}

// onObjects moves the rig's films location to object storage.
func (rig *nfoRig) onObjects() {
	rig.t.Helper()
	_, uri, _ := strings.Cut(testenv.S3(rig.t)[0], "=")
	target, err := url.Parse(uri)
	if err != nil {
		rig.t.Fatal(err)
	}
	query := target.Query()
	remote, err := store.NewS3(store.S3Location{
		Name: "films", Endpoint: query.Get("endpoint"), Bucket: target.Host, Region: cmp.Or(query.Get("region"), "seaweed"),
		Prefix: "films-" + servertest.RandomHex(rig.t, 6), AccessKeyID: query.Get("key"), SecretAccessKey: query.Get("secret"),
	})
	if err != nil {
		rig.t.Fatal(err)
	}
	rig.t.Cleanup(func() {
		objects, _, err := remote.List(context.Background(), "")
		if err != nil {
			rig.t.Error(err)
		}
		for _, object := range objects {
			if err := remote.Delete(context.Background(), object.Key); err != nil {
				rig.t.Error(err)
			}
		}
	})
	rig.files.Files = remote
}

func (rig *nfoRig) write(key string, body []byte) {
	rig.t.Helper()
	if err := rig.files.Put(context.Background(), key, bytes.NewReader(body)); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *nfoRig) video(key string) { rig.t.Helper(); rig.write(key, syntheticVideo(key)) }

func (rig *nfoRig) remove(key string) {
	rig.t.Helper()
	if err := rig.files.Delete(context.Background(), key); err != nil {
		rig.t.Fatal(err)
	}
}

// look scans and then lets the enricher finish.
func (rig *nfoRig) look() {
	rig.t.Helper()
	rig.scan()
	rig.drain()
}

// wantRecord checks a title's TMDB record and description; 0 is no record.
func (rig *nfoRig) wantRecord(itemID string, want int64, description string) {
	rig.t.Helper()
	providerID, got, _, _ := rig.enrichment(itemID)
	var have int64
	if providerID != nil {
		have = *providerID
	}
	if have != want || got != description {
		rig.t.Errorf("record = %d %q, want %d %q", have, got, want, description)
	}
}

func (rig *nfoRig) wantReport(parts ...string) {
	rig.t.Helper()
	report := rig.report()
	for _, part := range parts {
		if !strings.Contains(report, part) {
			rig.t.Errorf("report lacks %q:\n%s", part, report)
		}
	}
}

func movieNFO(inner string) []byte {
	return []byte(`<?xml version="1.0" encoding="utf-8"?><movie><title>Another Name</title>` + inner + `</movie>`)
}

func tmdbNFO(id string) []byte {
	return movieNFO(`<uniqueid type="tmdb" default="true">` + id + `</uniqueid>`)
}

func showNFO(inner string) []byte {
	return []byte(`<?xml version="1.0" encoding="utf-8"?><tvshow>` + inner + `</tvshow>`)
}

const (
	auto     = "Auto facts."
	record22 = "TMDB 22 facts."
	record33 = "IMDb 33 facts."
)

func TestNFOAddChangeAndRemoveTakeEffectAndKeepTheTitle(t *testing.T) {
	for _, kind := range []string{"disk", "object storage"} {
		t.Run(kind, func(t *testing.T) {
			rig := newNFORig(t)
			if kind == "object storage" {
				rig.onObjects()
			}
			const film, nfo = "Grey Harbour (2001)/Grey Harbour (2001).mkv", "Grey Harbour (2001)/Grey Harbour (2001).nfo"
			rig.video(film)
			rig.look()
			id := rig.itemForFile(film)
			profile := rig.seedPlace(id)
			rig.wantRecord(id, 0, "")

			// A title already stored as no match is looked up again.
			rig.write(nfo, tmdbNFO("22"))
			rig.look()
			rig.wantRecord(id, 22, record22)

			// Unchanged: not read again, and TMDB is not asked again.
			rig.files.takeReads()
			rig.resetPaths()
			rig.look()
			if reads, asked := rig.files.takeReads(), rig.resetPaths(); len(reads) != 0 || len(asked) != 0 {
				t.Errorf("an unchanged NFO was read %v and asked about %v", reads, asked)
			}

			// A read the store fails changes nothing, is said, and is retried.
			rig.write(nfo, movieNFO(`<imdbid>tt0000033</imdbid><plot>changed</plot>`))
			rig.files.refuse = true
			rig.look()
			rig.wantRecord(id, 22, record22)
			rig.wantReport("NFO " + nfo + " in location films could not be read")
			rig.files.refuse = false
			rig.look()
			rig.wantRecord(id, 33, record33)

			rig.remove(nfo)
			rig.look()
			rig.wantRecord(id, 0, "")
			if got := rig.itemForFile(film); got != id {
				t.Errorf("the title became %s, was %s", got, id)
			}
			if position := rig.placePosition(profile, id); position != 123456 {
				t.Errorf("watch history position = %d", position)
			}
		})
	}
}

func TestNFOOverridesANameSearchAndRemovingItReturnsToIt(t *testing.T) {
	rig := newNFORig(t)
	rig.video("Harbour Lantern (2001).mkv")
	rig.look()
	id := rig.itemForFile("Harbour Lantern (2001).mkv")
	rig.wantRecord(id, 11, auto)

	rig.write("Harbour Lantern (2001).nfo", tmdbNFO("22"))
	rig.look()
	rig.wantRecord(id, 22, record22)

	rig.remove("Harbour Lantern (2001).nfo")
	rig.look()
	rig.wantRecord(id, 11, auto)
}

func TestAnIdentifierInTheNameBeatsTheNFOAndAClashIsReported(t *testing.T) {
	rig := newNFORig(t)
	rig.video("Slate Point (2001) {tmdb-22}.mkv")
	rig.write("Slate Point (2001) {tmdb-22}.nfo", movieNFO(`<imdbid>tt0000033</imdbid>`))
	rig.video("Flint Reach (2001) {tmdb-33}.mkv")
	rig.write("Flint Reach (2001) {tmdb-33}.nfo", tmdbNFO("22"))
	rig.video("North Pier (2001) {tmdb-11}.mkv")
	rig.write("North Pier (2001) {tmdb-11}.nfo", tmdbNFO("11"))
	rig.look()

	otherKind := rig.itemForFile("Slate Point (2001) {tmdb-22}.mkv")
	sameKind := rig.itemForFile("Flint Reach (2001) {tmdb-33}.mkv")
	rig.wantRecord(otherKind, 22, record22)
	rig.wantRecord(sameKind, 33, record33)
	rig.wantRecord(rig.itemForFile("North Pier (2001) {tmdb-11}.mkv"), 11, auto)
	rig.wantReport(
		"Title "+otherKind+" (Record Twenty Two): the identifier in its name is used, not imdb-tt0000033 from its NFO",
		"Title "+sameKind+" (Record Thirty Three): the identifier in its name is used, not tmdb-22 from its NFO")
	if report := rig.report(); strings.Count(report, "from its NFO") != 2 {
		t.Errorf("an NFO that agrees with the name was reported:\n%s", report)
	}
}

func TestAnUnusableNFOKeepsDetailsElseSearchesByNameAndSaysWhy(t *testing.T) {
	for name, test := range map[string]struct {
		nfo    []byte
		report string
	}{
		"unknown": {tmdbNFO("999"), "TMDB does not know an identifier from its NFO (tmdb-999)"},
		"one of two unknown": {movieNFO(`<tmdbid>22</tmdbid><imdbid>tt9999999</imdbid>`),
			"TMDB does not know an identifier from its NFO (imdb-tt9999999, tmdb-22)"},
		"two records": {movieNFO(`<tmdbid>22</tmdbid><imdbid>tt0000033</imdbid>`),
			"imdb-tt0000033, tmdb-22, point to different TMDB records"},
		"two of one kind": {movieNFO(`<tmdbid>22</tmdbid><uniqueid type="tmdb">33</uniqueid>`),
			"its NFO files give different identifiers"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newNFORig(t)
			rig.video("Grey Harbour (2001).mkv")
			rig.write("Grey Harbour (2001).nfo", tmdbNFO("22"))
			rig.video("Harbour Lantern (2001).mkv")
			rig.write("Harbour Lantern (2001).nfo", test.nfo)
			rig.look()
			detailed := rig.itemForFile("Grey Harbour (2001).mkv")
			rig.wantRecord(detailed, 22, record22)
			// Without details: the name search.
			rig.wantRecord(rig.itemForFile("Harbour Lantern (2001).mkv"), 11, auto)
			rig.wantReport(test.report)

			rig.write("Grey Harbour (2001).nfo", test.nfo)
			rig.look()
			rig.wantRecord(detailed, 22, record22)
			rig.wantReport("Title " + detailed)
		})
	}
}

func TestABrokenNFOKeepsWhatItLastGave(t *testing.T) {
	rig := newNFORig(t)
	// No name search can settle this title.
	const film, nfo = "Grey Harbour (2001).mkv", "Grey Harbour (2001).nfo"
	rig.video(film)
	rig.write(nfo, tmdbNFO("22"))
	rig.look()
	id := rig.itemForFile(film)
	rig.wantRecord(id, 22, record22)

	// Another program rewriting it in place: emptied, then half written.
	for body, problem := range map[string]string{
		"": "it is empty",
		string(tmdbNFO("33")[:len(tmdbNFO("33"))/2]): "it is not well-formed XML",
	} {
		rig.write(nfo, []byte(body))
		rig.look()
		rig.wantRecord(id, 22, record22)
		rig.wantReport("NFO " + nfo + " in location films is broken: " + problem + ". The identifiers it gave before still count.")
	}

	rig.write(nfo, tmdbNFO("33"))
	rig.look()
	rig.wantRecord(id, 33, record33)
	if report := rig.report(); strings.Contains(report, "is broken") {
		t.Errorf("a repaired NFO is still reported:\n%s", report)
	}

	// A whole file that gives no identifier takes it away.
	rig.write(nfo, movieNFO(""))
	rig.look()
	rig.wantRecord(id, 0, "")
}

func TestAFailedClashCheckKeepsTheNamesRecord(t *testing.T) {
	rig := newNFORig(t)
	const film = "Slate Point (2001) {tmdb-22}.mkv"
	rig.video(film)
	rig.write("Slate Point (2001) {tmdb-22}.nfo", movieNFO(`<imdbid>tt0000500</imdbid>`))
	rig.look()
	rig.wantRecord(rig.itemForFile(film), 22, record22)
}

func TestCopiesWhoseNFOsDisagreeUseNeither(t *testing.T) {
	rig := newNFORig(t)
	const small, large = "Glass Quay (2001)/Glass Quay (2001) - 1080p.mkv", "Glass Quay (2001)/Glass Quay (2001) - 2160p.mkv"
	rig.video(small)
	rig.video(large)
	rig.write("Glass Quay (2001)/Glass Quay (2001) - 1080p.nfo", tmdbNFO("22"))
	rig.write("Glass Quay (2001)/Glass Quay (2001) - 2160p.nfo", tmdbNFO("33"))
	rig.look()
	id := rig.itemForFile(small)
	if rig.itemForFile(large) != id {
		t.Fatal("the copies are not one title")
	}
	rig.wantRecord(id, 11, auto)
	rig.wantReport("its NFO files give different identifiers")

	rig.write("Glass Quay (2001)/Glass Quay (2001) - 2160p.nfo", movieNFO(`<tmdbid>22</tmdbid>`))
	rig.look()
	rig.wantRecord(id, 22, record22)
}

// The same name and year in two folders stays two films, which an identifier in
// both names would join.
func TestNFOIdentifiersNeverJoinTitles(t *testing.T) {
	rig := newNFORig(t)
	const hd, uhd = "HD/Amber Coast (2001)/Amber Coast (2001).mkv", "UHD/Amber Coast (2001)/Amber Coast (2001) - 2160p.mkv"
	rig.video(hd)
	rig.video(uhd)
	rig.look()
	first, second := rig.itemForFile(hd), rig.itemForFile(uhd)

	rig.write("HD/Amber Coast (2001)/movie.nfo", tmdbNFO("22"))
	rig.write("UHD/Amber Coast (2001)/movie.nfo", tmdbNFO("22"))
	rig.look()
	rig.look()
	if first == second || rig.itemForFile(hd) != first || rig.itemForFile(uhd) != second {
		t.Errorf("titles %s and %s became %s and %s", first, second, rig.itemForFile(hd), rig.itemForFile(uhd))
	}
	rig.wantRecord(first, 22, record22)
	rig.wantRecord(second, 22, record22)
}

func TestMovieNFOCountsOnlyForAFilmAloneInItsFolder(t *testing.T) {
	rig := newNFORig(t)
	rig.video("Shelf/Amber Coast (2001).mkv")
	rig.video("Shelf/Cobalt Bay (2001).mkv")
	rig.write("Shelf/movie.nfo", tmdbNFO("22"))
	rig.video("Dune Hollow (2001)/Dune Hollow (2001).mkv")
	rig.write("Dune Hollow (2001)/Movie.NFO", tmdbNFO("22"))
	rig.look()
	amber, cobalt := rig.itemForFile("Shelf/Amber Coast (2001).mkv"), rig.itemForFile("Shelf/Cobalt Bay (2001).mkv")
	rig.wantRecord(amber, 0, "")
	rig.wantRecord(cobalt, 0, "")
	rig.wantRecord(rig.itemForFile("Dune Hollow (2001)/Dune Hollow (2001).mkv"), 22, record22)

	rig.write("Shelf/Amber Coast (2001).nfo", tmdbNFO("33"))
	rig.look()
	rig.wantRecord(amber, 33, record33)
	rig.wantRecord(cobalt, 0, "")

	// Films in folders below count too, for a loose file and a loose disc.
	rig.video("Rack/Ember Field (2001).mkv")
	rig.video("Rack/Flint Reach (2001)/Flint Reach (2001).mkv")
	rig.write("Rack/movie.nfo", tmdbNFO("22"))
	rig.video("Crate/BDMV/STREAM/00000.m2ts")
	rig.video("Crate/Gull Point (2001)/Gull Point (2001).mkv")
	rig.write("Crate/movie.nfo", tmdbNFO("22"))
	rig.look()
	rig.wantRecord(rig.itemForFile("Rack/Ember Field (2001).mkv"), 0, "")
	var discs int
	if err := rig.pool.QueryRow(context.Background(), `SELECT count(*) FROM title_nfos WHERE key = 'Crate/movie.nfo'`).Scan(&discs); err != nil || discs != 0 {
		t.Errorf("a disc with films in folders below took movie.nfo (%d, %v)", discs, err)
	}
}

func TestAnAdministratorsPickBeatsTheNFOAndResettingUsesIt(t *testing.T) {
	rig := newNFORig(t)
	rig.video("Grey Harbour (2001).mkv")
	rig.write("Grey Harbour (2001).nfo", tmdbNFO("22"))
	rig.look()
	id := rig.itemForFile("Grey Harbour (2001).mkv")
	rig.wantRecord(id, 22, record22)

	matches := &MatchService{
		Pool: rig.pool, Made: rig.made, MadeLocation: "made", Key: "id-test-key",
		APIBase: rig.enricher.APIBase, ImageBase: rig.enricher.ImageBase, BackdropBase: rig.enricher.BackdropBase,
		Now: rig.enricher.Now, MinInterval: rig.enricher.MinInterval,
	}
	ctx := context.Background()
	current, err := matches.CurrentMatch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matches.ApplyMatch(ctx, id, "tmdb", "11", current.MatchVersion); err != nil {
		t.Fatal(err)
	}
	rig.write("Grey Harbour (2001).nfo", movieNFO(`<imdbid>tt0000033</imdbid>`))
	rig.look()
	rig.wantRecord(id, 11, auto)
	if report := rig.report(); strings.Contains(report, "from its NFO") {
		t.Errorf("a picked title has an NFO line:\n%s", report)
	}

	current, err = matches.CurrentMatch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matches.ResetMatch(ctx, id, current.MatchVersion); err != nil {
		t.Fatal(err)
	}
	rig.wantRecord(id, 33, record33)
}

func TestShowNFOChoosesTheShowAndItsEpisodes(t *testing.T) {
	rig := newNFORig(t)
	const nfo = "Unfound Cove (2012)/tvshow.nfo"
	one := "Unfound Cove (2012)/Season 01/Unfound Cove (2012) - S01E01 - One.mkv"
	two := "Unfound Cove (2012)/Season 01/Unfound Cove (2012) - S01E02 - Two.mkv"
	rig.video(one)
	rig.video(two)
	// TVDB numbers, typed or not, are never TMDB's.
	rig.write(nfo, showNFO(`<id>200</id><uniqueid type="tvdb" default="true">300</uniqueid><tvdbid>300</tvdbid>`))
	rig.look()
	first, second := rig.itemForFile(one), rig.itemForFile(two)
	var show string
	if err := rig.pool.QueryRow(context.Background(), `SELECT g.id::text FROM items i
		JOIN items p ON p.id = i.parent_id JOIN items g ON g.id = p.parent_id WHERE i.id = $1::uuid`, first).Scan(&show); err != nil {
		t.Fatal(err)
	}
	profile := rig.seedPlace(first)
	rig.wantRecord(show, 0, "")
	rig.wantRecord(first, 0, "")
	for _, asked := range rig.resetPaths() {
		if asked == "/3/tv/200" || asked == "/3/tv/300" {
			t.Errorf("a TVDB number was asked for as %s", asked)
		}
	}

	rig.write(nfo, showNFO(`<id>1</id><uniqueid type="tmdb">200</uniqueid>`))
	rig.look()
	rig.wantRecord(show, 200, "Show 200.")
	rig.wantRecord(first, 2001, "Ep1 200.")
	rig.wantRecord(second, 2002, "Ep2 200.")

	rig.write(nfo, showNFO(`<uniqueid type="imdb">tt0000300</uniqueid>`))
	rig.look()
	rig.wantRecord(show, 300, "Show 300.")
	rig.wantRecord(first, 3001, "Ep1 300.")
	rig.wantRecord(second, 3002, "Ep2 300.")

	rig.remove(nfo)
	rig.look()
	rig.wantRecord(show, 0, "")
	rig.wantRecord(first, 0, "")
	rig.wantRecord(second, 0, "")
	if position := rig.placePosition(profile, first); position != 123456 || rig.itemForFile(one) != first {
		t.Errorf("the episode or its history did not survive: %d", position)
	}
}

func TestHostileAndOversizedNFOsStopNothing(t *testing.T) {
	rig := newNFORig(t)
	rig.video("Grey Harbour (2001).mkv")
	rig.write("Grey Harbour (2001).nfo", []byte(`<!DOCTYPE movie [<!ENTITY a SYSTEM "file:///etc/passwd">]>`+
		`<movie><tmdbid>22</tmdbid><plot>&a;</plot></movie>`))
	rig.video("Slate Point (2001).mkv")
	rig.write("Slate Point (2001).nfo", movieNFO(`<tmdbid>22</tmdbid><plot>`+strings.Repeat("x", maxNFOBytes)+`</plot>`))
	rig.look()

	rig.wantRecord(rig.itemForFile("Grey Harbour (2001).mkv"), 0, "")
	rig.wantRecord(rig.itemForFile("Slate Point (2001).mkv"), 0, "")
	rig.wantReport(
		"NFO Grey Harbour (2001).nfo in location films is not used: it is not well-formed XML.",
		"NFO Slate Point (2001).nfo in location films is not used: it is larger than 1 MiB.")
	if reads := rig.files.takeReads(); slices.Contains(reads, "Slate Point (2001).nfo") {
		t.Error("an oversized NFO was read")
	}
}

// A show kept without season folders or a year.
func TestShowNFOInAFlatShowFolder(t *testing.T) {
	rig := newNFORig(t)
	const episode = "tv/Beacon Cove/Beacon Cove - S01E01 - One.mkv"
	rig.video(episode)
	rig.write("tv/Beacon Cove/tvshow.nfo", showNFO(`<uniqueid type="tmdb">200</uniqueid>`))
	rig.look()
	rig.wantRecord(rig.itemForFile(episode), 2001, "Ep1 200.")
}

func TestADiscFolderTakesTheMovieNFOInsideIt(t *testing.T) {
	rig := newNFORig(t)
	rig.video("Films/Grey Harbour (2001)/BDMV/STREAM/00000.m2ts")
	rig.write("Films/Grey Harbour (2001)/movie.nfo", tmdbNFO("22"))
	// Its own counts before the one of the folder above, which holds only it.
	rig.write("Films/movie.nfo", tmdbNFO("33"))
	rig.look()
	var id string
	if err := rig.pool.QueryRow(context.Background(), `SELECT id::text FROM items WHERE kind = 'film'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	rig.wantRecord(id, 22, record22)
}

func TestNFOsWithoutATMDBKey(t *testing.T) {
	rig := newNFORig(t)
	rig.enricher.Key = ""
	rig.video("Grey Harbour (2001).mkv")
	rig.write("Grey Harbour (2001).nfo", tmdbNFO("22"))
	rig.video("Slate Point (2001).mkv")
	rig.write("Slate Point (2001).nfo", []byte("<movie>"))
	rig.look()
	// The scan keeps what it read, for when a key is set.
	id, err := readNFOIDs(context.Background(), rig.pool, rig.itemForFile("Grey Harbour (2001).mkv"))
	if err != nil || id.tmdb != "22" {
		t.Errorf("recorded = %+v, %v", id, err)
	}
	rig.wantReport("NFO Slate Point (2001).nfo in location films is not used: it is not well-formed XML.")
	if asked := rig.resetPaths(); len(asked) != 0 {
		t.Errorf("TMDB was asked without a key: %v", asked)
	}
}

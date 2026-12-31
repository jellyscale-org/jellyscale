//go:build integration

package finding_test

// Where a title keeps no picture of its own, every reader gives the provider's
// that was fetched within six months. These read rows made with SQL, so that
// each case is one row and no deployment.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/finding"
	"jellyscale/internal/testenv/servertest"
)

func openPictureDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// titleAt is the id of the title the number names.
func titleAt(number int) string { return fmt.Sprintf("10000000-0000-4000-8000-%012d", number) }

// pictures are the pictures a title is expected to be read with; none is nil.
type pictures struct {
	poster *collection.PictureFile
	wide   *collection.WidePicture
}

// ownPoster and ownWide are pictures beside a title, which no provider's
// replaces.
func ownPoster(id string) *collection.PictureFile {
	return &collection.PictureFile{Location: "films", Key: "own/" + id + "-poster.jpg", Version: "own-poster-version"}
}

func ownWide(id string, lettering bool) *collection.WidePicture {
	return &collection.WidePicture{
		PictureFile: collection.PictureFile{Location: "films", Key: "own/" + id + "-wide.jpg", Version: "own-wide-version"},
		Width:       100, Height: 50, Lettering: lettering,
	}
}

// givenPoster and givenWide are the provider's pictures of a title, as its rows
// hold them: kept by the enricher, so immutable.
func givenPoster(id string) *collection.PictureFile {
	return &collection.PictureFile{Location: "made", Key: "metadata/posters/" + id + "/given-poster.png", Version: "given-poster-sha", Immutable: true}
}

func givenWide(id string) *collection.WidePicture {
	return &collection.WidePicture{
		PictureFile: collection.PictureFile{Location: "made", Key: "metadata/backdrops/" + id + "/given-wide.jpg", Version: "given-wide-sha", Immutable: true},
		Width:       64, Height: 36,
	}
}

// addTitle adds a listed title with the pictures beside it that are not nil.
func addTitle(t *testing.T, pool *pgxpool.Pool, id, kind, name string, poster *collection.PictureFile, wide *collection.WidePicture) {
	t.Helper()
	posterArgs, wideArgs := []any{nil, nil, nil}, []any{nil, nil, nil, nil, nil, nil}
	if poster != nil {
		posterArgs = []any{poster.Location, poster.Key, poster.Version}
	}
	if wide != nil {
		wideArgs = []any{wide.Location, wide.Key, wide.Version, wide.Width, wide.Height, wide.Lettering}
	}
	args := append(append([]any{id, kind, name}, posterArgs...), wideArgs...)
	if _, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, name, year, created,
			picture_location, picture_key, picture_version,
			wide_location, wide_key, wide_version, wide_width, wide_height, wide_lettering)
		VALUES ($1, $2, $3, 2001, 1, $4, $5, $6, $7, $8, $9, $10, $11, $12)`, args...); err != nil {
		t.Fatal(err)
	}
}

// provide has the provider's poster and wide picture of a title, fetched the
// age ago, which a SQL interval gives.
func provide(t *testing.T, pool *pgxpool.Pool, id, age string, poster, wide bool) {
	t.Helper()
	for _, each := range []struct {
		kind    string
		wanted  bool
		picture collection.PictureFile
		width   int
		height  int
	}{
		{"poster", poster, *givenPoster(id), 500, 750},
		{"wide", wide, givenWide(id).PictureFile, 64, 36},
	} {
		if !each.wanted {
			continue
		}
		if _, err := pool.Exec(context.Background(), `INSERT INTO title_provider_pictures
				(item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
			VALUES ($1::uuid, $2, '/named-by-the-provider', $3, $4, $5, $6, $7, now() - $8::interval)`,
			id, each.kind, each.picture.Location, each.picture.Key, each.picture.Version, each.width, each.height, age); err != nil {
			t.Fatal(err)
		}
	}
}

func wantPictures(t *testing.T, what string, entry finding.Entry, want pictures) {
	t.Helper()
	wantPoster := ""
	if want.poster != nil {
		wantPoster = want.poster.Digest()
	}
	if entry.Poster != wantPoster {
		t.Errorf("%s: poster digest %q, want %q", what, entry.Poster, wantPoster)
	}
	wantWide := collection.WidePicture{}
	if want.wide != nil {
		wantWide = *want.wide
	}
	if entry.Wide != wantWide {
		t.Errorf("%s: wide picture %+v, want %+v", what, entry.Wide, wantWide)
	}
}

// wantReads has the title's poster and wide picture read as they are for a link.
func wantReads(t *testing.T, pool *pgxpool.Pool, what, id string, want pictures) {
	t.Helper()
	poster, err := finding.Poster(context.Background(), pool, id)
	switch {
	case want.poster == nil && !errors.Is(err, finding.ErrNoPicture):
		t.Errorf("%s: poster read %+v, %v, want no picture", what, poster, err)
	case want.poster != nil && (err != nil || poster != *want.poster):
		t.Errorf("%s: poster read %+v, %v, want %+v", what, poster, err, *want.poster)
	}
	wide, err := finding.Wide(context.Background(), pool, id)
	switch {
	case want.wide == nil && !errors.Is(err, finding.ErrNoPicture):
		t.Errorf("%s: wide picture read %+v, %v, want no picture", what, wide, err)
	case want.wide != nil && (err != nil || wide != want.wide.PictureFile):
		t.Errorf("%s: wide picture read %+v, %v, want %+v", what, wide, err, want.wide.PictureFile)
	}
}

// Each field is the title's own picture where it has one, and else the
// provider's while it is fresh. They are the same in the lists, the details,
// Continue watching and what a link is served from.
func TestTitlesAreGivenTheProvidersPicturesWhereNoOwnIsKept(t *testing.T) {
	pool := openPictureDatabase(t)
	ctx := context.Background()
	const profile = "20000000-0000-4000-8000-000000000001"
	var accountID string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name) VALUES ('https://id.example.test', 'pictures-test-sub', 'Viewer') RETURNING id::text`).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO profiles (id, account_id, name, limited) VALUES ($1::uuid, $2::uuid, 'Viewer', false)`, profile, accountID); err != nil {
		t.Fatal(err)
	}

	noneOwn := pictures{givenPoster(titleAt(4)), givenWide(titleAt(4))}
	type film struct {
		number   int
		name     string
		poster   *collection.PictureFile
		wide     *collection.WidePicture
		age      string // Of the provider's pictures, "" for none.
		onlyWide bool
		want     pictures
	}
	films := []film{
		{number: 1, name: "Both Own", poster: ownPoster(titleAt(1)), wide: ownWide(titleAt(1), true), age: "1 day",
			want: pictures{ownPoster(titleAt(1)), ownWide(titleAt(1), true)}},
		{number: 2, name: "Own Poster", poster: ownPoster(titleAt(2)), age: "1 day",
			want: pictures{ownPoster(titleAt(2)), givenWide(titleAt(2))}},
		{number: 3, name: "Own Wide", wide: ownWide(titleAt(3), false), age: "1 day",
			want: pictures{givenPoster(titleAt(3)), ownWide(titleAt(3), false)}},
		{number: 4, name: "None Own", age: "1 day", want: noneOwn},
		{number: 5, name: "Within Six Months", age: "149 days",
			want: pictures{givenPoster(titleAt(5)), givenWide(titleAt(5))}},
		{number: 6, name: "Past Six Months", age: "151 days"},
		{number: 7, name: "Only A Wide Picture", age: "1 day", onlyWide: true,
			want: pictures{wide: givenWide(titleAt(7))}},
		{number: 8, name: "Never Fetched"},
	}
	for _, each := range films {
		id := titleAt(each.number)
		addTitle(t, pool, id, "film", each.name, each.poster, each.wide)
		if each.age != "" {
			provide(t, pool, id, each.age, !each.onlyWide, true)
		}
	}
	// A show with neither picture beside it, a show with a wide one, and an
	// episode of the first that was stopped part-way.
	showOne, showTwo, seasonOne, episodeOne := titleAt(21), titleAt(22), titleAt(31), titleAt(41)
	addTitle(t, pool, showOne, "show", "Show None Own", nil, nil)
	addTitle(t, pool, showTwo, "show", "Show Own Wide", nil, ownWide(showTwo, false))
	provide(t, pool, showOne, "1 day", true, true)
	provide(t, pool, showTwo, "1 day", true, true)
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, season, created) VALUES ($1, 'season', $2, '', 1, 2)`, seasonOne, showOne); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, season, episode, created) VALUES ($1, 'episode', $2, 'One', 1, 1, 3)`, episodeOne, seasonOne); err != nil {
		t.Fatal(err)
	}
	if err := collection.FillSortFacts(ctx, pool); err != nil {
		t.Fatal(err)
	}

	listed := func(kind finding.Kind) map[string]finding.Entry {
		t.Helper()
		page, err := finding.List(ctx, pool, finding.Viewer{ProfileID: profile}, kind, finding.Query{Sort: "name", Order: "asc", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		byName := map[string]finding.Entry{}
		for _, entry := range page.Entries {
			byName[entry.Name] = entry
		}
		return byName
	}
	filmList := listed(finding.Films)
	for _, each := range films {
		id := titleAt(each.number)
		entry, present := filmList[each.name]
		if !present {
			t.Fatalf("%s is not listed", each.name)
		}
		wantPictures(t, each.name+" in the list", entry, each.want)
		details, err := finding.Title(ctx, pool, finding.Viewer{ProfileID: profile}, id)
		if err != nil || details.Film == nil {
			t.Fatalf("%s details: %+v, %v", each.name, details, err)
		}
		wantPictures(t, each.name+" in its details", details.Film.Entry, each.want)
		wantReads(t, pool, each.name+" as a link is served", id, each.want)
	}

	showOwn := pictures{givenPoster(showOne), givenWide(showOne)}
	showWide := pictures{givenPoster(showTwo), ownWide(showTwo, false)}
	showList := listed(finding.Shows)
	wantPictures(t, "a show with none of its own in the list", showList["Show None Own"], showOwn)
	wantPictures(t, "a show with a wide picture of its own in the list", showList["Show Own Wide"], showWide)
	for _, each := range []struct {
		id   string
		want pictures
	}{{showOne, showOwn}, {showTwo, showWide}} {
		details, err := finding.Title(ctx, pool, finding.Viewer{ProfileID: profile}, each.id)
		if err != nil || details.Show == nil {
			t.Fatalf("show details %s: %+v, %v", each.id, details, err)
		}
		wantPictures(t, "a show in its details", details.Show.Entry, each.want)
		wantReads(t, pool, "a show as a link is served", each.id, each.want)
	}

	// Continue watching names a film and a show's episode by the same pictures.
	if _, err := pool.Exec(ctx, `INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, 5000), ($1::uuid, $3::uuid, 6000)`,
		profile, titleAt(4), episodeOne); err != nil {
		t.Fatal(err)
	}
	page, err := finding.ContinueWatching(ctx, pool, finding.Viewer{ProfileID: profile}, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 2 {
		t.Fatalf("Continue watching has %d entries, want the film and the show", len(page.Entries))
	}
	for _, entry := range page.Entries {
		switch {
		case entry.Film != nil:
			wantPictures(t, "the film in Continue watching", *entry.Film, noneOwn)
		case entry.Show != nil:
			wantPictures(t, "the show in Continue watching", *entry.Show, showOwn)
		default:
			t.Errorf("an entry of Continue watching names neither a film nor a show: %+v", entry)
		}
	}

	// A film joined into another is read as that one, and one hidden has none.
	merged, hidden := titleAt(51), titleAt(52)
	addTitle(t, pool, merged, "film", "Joined", nil, nil)
	addTitle(t, pool, hidden, "film", "Hidden", nil, nil)
	provide(t, pool, hidden, "1 day", true, true)
	if _, err := pool.Exec(ctx, `UPDATE items SET merged_into = $1::uuid WHERE id = $2::uuid`, titleAt(4), merged); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE items SET hidden_since = now() WHERE id = $1::uuid`, hidden); err != nil {
		t.Fatal(err)
	}
	wantReads(t, pool, "a film joined into one with the provider's pictures", merged, noneOwn)
	wantReads(t, pool, "a hidden film", hidden, pictures{})
}

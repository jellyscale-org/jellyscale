//go:build integration

package finding_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/finding"
	peoplepkg "jellyscale/internal/people"
)

func setManualMatch(t *testing.T, pool *pgxpool.Pool, id string, chosen bool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO title_enrichment (item_id, provider, provider_id, chosen_provider_id, chosen_by_hand, match_revision, updated_at)
		VALUES ($1::uuid, 'tmdb', 501, CASE WHEN $2 THEN 501 END, $2, 1, now())
		ON CONFLICT (item_id) DO UPDATE SET chosen_by_hand = EXCLUDED.chosen_by_hand, chosen_provider_id = EXCLUDED.chosen_provider_id, updated_at = now()`,
		id, chosen); err != nil {
		t.Fatal(err)
	}
}

func TestManualMatchOverridesLocalPicturesOnEveryFindingSurface(t *testing.T) {
	pool := openPictureDatabase(t)
	ctx := context.Background()

	var accountID, profileID, deviceID string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name)
		VALUES ('https://id.example.test', 'manual-art-sub', 'Operator') RETURNING id::text`).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name, limited)
		VALUES ($1::uuid, 'Operator', false) RETURNING id::text`, accountID).Scan(&profileID); err != nil {
		t.Fatal(err)
	}
	var targetProfileID string
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name, limited)
		VALUES ($1::uuid, 'Guest', true) RETURNING id::text`, accountID).Scan(&targetProfileID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash)
		VALUES ($1::uuid, $2::uuid, 'Living Room', 'https://id.example.test', 'jellyscale', decode(repeat('ab', 32), 'hex')) RETURNING id::text`,
		accountID, profileID).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}

	peopleSvc, err := peoplepkg.New(pool, peoplepkg.Settings{
		Identity: config.Identity{
			Issuer:        "https://id.example.test",
			ClientID:      "jellyscale",
			GroupsScope:   "groups",
			GroupsClaim:   "groups",
			OperatorGroup: "operators",
		},
		PublicAddress: "https://server.example.test",
		ClientSecret:  "test-client-secret",
		SealKey:       []byte("01234567890123456789012345678901"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Films all have local poster and lettered landscape wide picture beside them.
	filmBoth := titleAt(101)
	filmOnlyPoster := titleAt(102)
	filmOnlyWide := titleAt(103)
	filmNone := titleAt(104)
	filmExpired := titleAt(105)
	filmAuto := titleAt(106)
	filmMerged := titleAt(107)

	type caseSpec struct {
		id     string
		name   string
		manual bool
		age    string
		poster bool
		wide   bool
		want   pictures
	}
	filmCases := []caseSpec{
		{id: filmBoth, name: "Harbour Lantern", manual: true, age: "1 day", poster: true, wide: true,
			want: pictures{poster: givenPoster(filmBoth), wide: givenWide(filmBoth)}},
		{id: filmOnlyPoster, name: "Cinder Pier", manual: true, age: "1 day", poster: true, wide: false,
			want: pictures{poster: givenPoster(filmOnlyPoster)}},
		{id: filmOnlyWide, name: "Granite Bay", manual: true, age: "1 day", poster: false, wide: true,
			want: pictures{wide: givenWide(filmOnlyWide)}},
		{id: filmNone, name: "Driftwood Bell", manual: true,
			want: pictures{}},
		{id: filmExpired, name: "Salt Meadow", manual: true, age: "151 days", poster: true, wide: true,
			want: pictures{}},
		{id: filmAuto, name: "Saffron Cove", manual: false, age: "1 day", poster: true, wide: true,
			want: pictures{poster: ownPoster(filmAuto), wide: ownWide(filmAuto, true)}},
	}

	for i, tc := range filmCases {
		addTitle(t, pool, tc.id, "film", tc.name, ownPoster(tc.id), ownWide(tc.id, true))
		if _, err := pool.Exec(ctx, `UPDATE items SET added_order = $2, name_key = 'film|' || lower($3) || '|2001|' WHERE id = $1::uuid`, tc.id, i+1, tc.name); err != nil {
			t.Fatal(err)
		}
		if tc.age != "" {
			provide(t, pool, tc.id, tc.age, tc.poster, tc.wide)
		}
		setManualMatch(t, pool, tc.id, tc.manual)
	}
	// A merged alias pointing at a hand-picked canonical film resolves to the canonical's provider pictures.
	addTitle(t, pool, filmMerged, "film", "Harbour Alias", ownPoster(filmMerged), ownWide(filmMerged, true))
	if _, err := pool.Exec(ctx, `UPDATE items SET merged_into = $1::uuid WHERE id = $2::uuid`, filmBoth, filmMerged); err != nil {
		t.Fatal(err)
	}

	// A hand-picked show with local artwork and only a provider poster (no backdrop).
	showID, seasonID, episodeID := titleAt(201), titleAt(202), titleAt(203)
	showWant := pictures{poster: givenPoster(showID)}
	addTitle(t, pool, showID, "show", "Northward Signal", ownPoster(showID), ownWide(showID, true))
	if _, err := pool.Exec(ctx, `UPDATE items SET added_order = 20, name_key = 'show|northward signal|2001|' WHERE id = $1::uuid`, showID); err != nil {
		t.Fatal(err)
	}
	provide(t, pool, showID, "1 day", true, false)
	setManualMatch(t, pool, showID, true)
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, season, created) VALUES ($1::uuid, 'season', $2::uuid, '', 1, 2)`, seasonID, showID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, season, episode, created) VALUES ($1::uuid, 'episode', $2::uuid, 'Pilot', 1, 1, 3)`, episodeID, seasonID); err != nil {
		t.Fatal(err)
	}
	// Add a specials season so ListUnreviewed exercises season rows inheriting show pictures too.
	specialsID := titleAt(204)
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, season, created) VALUES ($1::uuid, 'season', $2::uuid, 'Specials', 0, 4)`, specialsID, showID); err != nil {
		t.Fatal(err)
	}

	if err := collection.FillSortFacts(ctx, pool); err != nil {
		t.Fatal(err)
	}
	// Fill search_name/name_key cleanly for search.
	for _, tc := range filmCases {
		if _, err := pool.Exec(ctx, `UPDATE items SET name_key = 'film|' || $2 || '|2001|' WHERE id = $1::uuid`, tc.id, collection.Fold(tc.name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE items SET name_key = 'show|' || $2 || '|2001|' WHERE id = $1::uuid`, showID, collection.Fold("Northward Signal")); err != nil {
		t.Fatal(err)
	}

	viewer := finding.Viewer{AccountID: accountID, ProfileID: profileID, DeviceID: deviceID}
	mgmtViewer := peoplepkg.Viewer{AccountID: accountID, ProfileID: profileID, DeviceID: deviceID, App: "Living Room"}

	// Put all films and the show in Continue watching and a personal collection.
	for _, tc := range filmCases {
		if _, err := pool.Exec(ctx, `INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, 5000)`,
			profileID, tc.id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, 5000)`,
		profileID, episodeID); err != nil {
		t.Fatal(err)
	}
	col, err := finding.CreateCollection(ctx, pool, viewer, "Weekend")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range filmCases {
		if _, err := finding.AddCollectionItem(ctx, pool, viewer, col.ID, tc.id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := finding.AddCollectionItem(ctx, pool, viewer, col.ID, showID); err != nil {
		t.Fatal(err)
	}

	// Approve filmBoth, filmOnlyPoster, filmNone, filmAuto, and showID for the limited profile so ListApprovals and ListUnreviewed cover both.
	if _, err := finding.SetApprovals(ctx, pool, peopleSvc, mgmtViewer, targetProfileID, []string{filmBoth, filmOnlyPoster, filmNone, filmAuto, showID}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}

	checkAllSurfaces := func(label string, expectedFilms []caseSpec, expectedShow pictures) {
		t.Helper()
		listPage, err := finding.List(ctx, pool, viewer, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		listByID := map[string]finding.Entry{}
		for _, e := range listPage.Entries {
			listByID[e.ID] = e
		}
		showPage, err := finding.List(ctx, pool, viewer, finding.Shows, finding.Query{Sort: "name", Order: "asc", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		cwPage, err := finding.ContinueWatching(ctx, pool, viewer, "", 50)
		if err != nil {
			t.Fatal(err)
		}
		cwByID := map[string]finding.Entry{}
		for _, e := range cwPage.Entries {
			if e.Film != nil {
				cwByID[e.Film.ID] = *e.Film
			} else if e.Show != nil {
				cwByID[e.Show.ID] = *e.Show
			}
		}
		gotCol, err := finding.GetCollection(ctx, pool, viewer, col.ID)
		if err != nil {
			t.Fatal(err)
		}
		colByID := map[string]finding.Entry{}
		for _, e := range gotCol.Items {
			colByID[e.ID] = e.Entry
		}
		approvals, err := finding.ListApprovals(ctx, pool, peopleSvc, mgmtViewer, targetProfileID, "", "", 50)
		if err != nil {
			t.Fatal(err)
		}
		approvalByID := map[string]finding.Entry{}
		for _, e := range approvals.Entries {
			approvalByID[e.TitleID] = finding.Entry{ID: e.TitleID, Name: e.Name, Poster: e.Poster, Wide: e.Wide}
		}
		unreviewed, err := finding.ListUnreviewed(ctx, pool, peopleSvc, mgmtViewer, targetProfileID, "", "", 50)
		if err != nil {
			t.Fatal(err)
		}
		unreviewedByID := map[string]finding.Entry{}
		for _, e := range unreviewed.Entries {
			unreviewedByID[e.TitleID] = finding.Entry{ID: e.TitleID, Name: e.Name, Poster: e.Poster, Wide: e.Wide}
		}

		for _, tc := range expectedFilms {
			wantPictures(t, label+" list "+tc.name, listByID[tc.id], tc.want)
			det, err := finding.Title(ctx, pool, viewer, tc.id)
			if err != nil || det.Film == nil {
				t.Fatalf("%s details %s: %v", label, tc.name, err)
			}
			wantPictures(t, label+" details "+tc.name, det.Film.Entry, tc.want)
			searchPage, err := finding.Search(ctx, pool, viewer, tc.name, "", 10)
			if err != nil || len(searchPage.Entries) != 1 {
				t.Fatalf("%s search %s: %d entries, %v", label, tc.name, len(searchPage.Entries), err)
			}
			wantPictures(t, label+" search "+tc.name, searchPage.Entries[0].Entry, tc.want)
			wantPictures(t, label+" continue "+tc.name, cwByID[tc.id], tc.want)
			wantPictures(t, label+" collection "+tc.name, colByID[tc.id], tc.want)
			if entry, ok := approvalByID[tc.id]; ok {
				wantPictures(t, label+" approval "+tc.name, entry, tc.want)
			}
			if entry, ok := unreviewedByID[tc.id]; ok {
				wantPictures(t, label+" unreviewed "+tc.name, entry, tc.want)
			}
			wantReads(t, pool, label+" stream "+tc.name, tc.id, tc.want)
		}

		// Show checks across every surface.
		if len(showPage.Entries) != 1 {
			t.Fatalf("%s shows list = %d", label, len(showPage.Entries))
		}
		wantPictures(t, label+" show list", showPage.Entries[0], expectedShow)
		showDet, err := finding.Title(ctx, pool, viewer, showID)
		if err != nil || showDet.Show == nil {
			t.Fatalf("%s show details: %v", label, err)
		}
		wantPictures(t, label+" show details", showDet.Show.Entry, expectedShow)
		showSearch, err := finding.Search(ctx, pool, viewer, "Northward Signal", "", 10)
		if err != nil || len(showSearch.Entries) != 1 {
			t.Fatalf("%s show search: %d entries, %v", label, len(showSearch.Entries), err)
		}
		wantPictures(t, label+" show search", showSearch.Entries[0].Entry, expectedShow)
		wantPictures(t, label+" show continue", cwByID[showID], expectedShow)
		wantPictures(t, label+" show collection", colByID[showID], expectedShow)
		wantPictures(t, label+" show approval", approvalByID[showID], expectedShow)
		if entry, ok := unreviewedByID[specialsID]; !ok {
			t.Fatalf("%s specials season missing from unreviewed list", label)
		} else {
			wantPictures(t, label+" specials unreviewed", entry, expectedShow)
		}
		wantReads(t, pool, label+" show stream", showID, expectedShow)
	}

	checkAllSurfaces("manual", filmCases, showWant)
	// Merged title pointing at manual canonical film follows canonical provider pictures.
	wantReads(t, pool, "manual merged alias", filmMerged, pictures{poster: givenPoster(filmBoth), wide: givenWide(filmBoth)})

	// Resetting chosen_by_hand to false immediately restores local sidecar preference everywhere.
	for _, tc := range filmCases {
		setManualMatch(t, pool, tc.id, false)
	}
	setManualMatch(t, pool, showID, false)

	restoredFilms := make([]caseSpec, len(filmCases))
	for i, tc := range filmCases {
		tc.manual = false
		tc.want = pictures{poster: ownPoster(tc.id), wide: ownWide(tc.id, true)}
		restoredFilms[i] = tc
	}
	restoredShow := pictures{poster: ownPoster(showID), wide: ownWide(showID, true)}
	checkAllSurfaces("reset", restoredFilms, restoredShow)
	wantReads(t, pool, "reset merged alias", filmMerged, pictures{poster: ownPoster(filmBoth), wide: ownWide(filmBoth, true)})
}

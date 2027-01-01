//go:build integration

package finding_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/db"
	"jellyscale/internal/finding"
	peoplepkg "jellyscale/internal/people"
	"jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

type accessEnv struct {
	t         *testing.T
	pool      *pgxpool.Pool
	peopleSvc *peoplepkg.Service
}

func newAccessEnv(t *testing.T) accessEnv {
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
	sealKey := bytes.Repeat([]byte{0x42}, 32)
	peopleSvc, err := peoplepkg.New(pool, peoplepkg.Settings{
		Identity: config.Identity{
			Issuer:   "https://id.example.test",
			ClientID: "jellyscale",
		},
		PublicAddress: "https://media.example.test",
		ClientSecret:  "secret",
		SealKey:       sealKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	return accessEnv{t: t, pool: pool, peopleSvc: peopleSvc}
}

func (env accessEnv) exec(sql string, args ...any) {
	env.t.Helper()
	if _, err := env.pool.Exec(context.Background(), sql, args...); err != nil {
		env.t.Fatalf("%s: %v", sql, err)
	}
}

func (env accessEnv) addAccount(subject string, approved bool, pinHash *string) string {
	env.t.Helper()
	var id string
	if err := env.pool.QueryRow(context.Background(),
		`INSERT INTO accounts (issuer, subject, name, approved, pin_hash)
		 VALUES ('https://id.example.test', $1, $2, $3, $4) RETURNING id::text`,
		subject, subject, approved, pinHash).Scan(&id); err != nil {
		env.t.Fatal(err)
	}
	return id
}

func (env accessEnv) addProfile(accountID, name string, limited bool) string {
	env.t.Helper()
	var id string
	if err := env.pool.QueryRow(context.Background(),
		`INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, $2, $3) RETURNING id::text`,
		accountID, name, limited).Scan(&id); err != nil {
		env.t.Fatal(err)
	}
	return id
}

func (env accessEnv) addDevice(accountID, profileID, app string, pinRequired bool, mgmtUntil *time.Time) (deviceID string, viewer peoplepkg.Viewer) {
	env.t.Helper()
	h := sha256.Sum256([]byte(fmt.Sprintf("%s-%s-%d", accountID, profileID, time.Now().UnixNano())))
	var pageKeyHash []byte
	if app == peoplepkg.WebApp {
		pageKeyHash = h[:]
	}
	if err := env.pool.QueryRow(context.Background(),
		`INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, page_key_hash, pin_required, management_until)
		 VALUES ($1::uuid, $2::uuid, $3, 'https://id.example.test', 'jellyscale', $4, $5, $6, $7) RETURNING id::text`,
		accountID, profileID, app, h[:], pageKeyHash, pinRequired, mgmtUntil).Scan(&deviceID); err != nil {
		env.t.Fatal(err)
	}
	return deviceID, peoplepkg.Viewer{
		AccountID:   accountID,
		ProfileID:   profileID,
		DeviceID:    deviceID,
		App:         app,
		Web:         app == peoplepkg.WebApp,
		PinRequired: pinRequired,
	}
}

func (env accessEnv) addFilm(name string, addedOrder int64, genres []string) string {
	env.t.Helper()
	id := uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, added_order, created)
		 VALUES ($1::uuid, 'film', $2, 2024, $3, $4, 'A', $5, $5)`,
		id, name, "film|"+collection.Fold(name)+"|2024|", collection.Fold(name), addedOrder); err != nil {
		env.t.Fatal(err)
	}
	if len(genres) > 0 {
		facts, _ := json.Marshal(map[string]any{"genres": genres})
		env.exec(`INSERT INTO title_enrichment (item_id, provider, facts) VALUES ($1::uuid, 'tmdb', $2::jsonb)`, id, facts)
	}
	return id
}

func (env accessEnv) addShow(name string, addedOrder int64, genres []string) string {
	env.t.Helper()
	id := uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, added_order, created)
		 VALUES ($1::uuid, 'show', $2, 2024, $3, $4, 'A', $5, $5)`,
		id, name, "show|"+collection.Fold(name)+"|2024|", collection.Fold(name), addedOrder); err != nil {
		env.t.Fatal(err)
	}
	if len(genres) > 0 {
		facts, _ := json.Marshal(map[string]any{"genres": genres})
		env.exec(`INSERT INTO title_enrichment (item_id, provider, facts) VALUES ($1::uuid, 'tmdb', $2::jsonb)`, id, facts)
	}
	return id
}

func (env accessEnv) addSeason(showID string, num int, name string) string {
	env.t.Helper()
	id := uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO items (id, kind, parent_id, name, season, created)
		 VALUES ($1::uuid, 'season', $2::uuid, $3, $4::integer, $4::bigint)`,
		id, showID, name, num); err != nil {
		env.t.Fatal(err)
	}
	return id
}

func (env accessEnv) addEpisode(seasonID string, num int, name string) string {
	env.t.Helper()
	id := uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO items (id, kind, parent_id, name, episode, created)
		 VALUES ($1::uuid, 'episode', $2::uuid, $3, $4::integer, $4::bigint)`,
		id, seasonID, name, num); err != nil {
		env.t.Fatal(err)
	}
	return id
}

func (env accessEnv) addVersionSource(itemID, key string, lang string, addedAt time.Time) (sourceID, readingID string) {
	env.t.Helper()
	tracks, _ := json.Marshal(map[string]any{
		"picture": map[string]any{"codec": "h264", "width": 1920, "height": 1080, "hdr": "sdr"},
		"tracks": []map[string]any{
			{"kind": "audio", "codec": "aac", "language": lang, "channels": 2, "default": true},
		},
	})
	etag := "etag-" + key
	sourceID = uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, state, size, content_identity, added_at)
		 VALUES ($1::uuid, $2::uuid, 'films', $3, $4, $4, $4, 'present', 1000, '', $5)`,
		sourceID, itemID, key, etag, addedAt); err != nil {
		env.t.Fatal(err)
	}
	readingID = uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO readings (id, kind, media_source_id, state, token, tracks, chapters, length_ms, container, start_ms)
		 VALUES ($1::uuid, 'video', $2::uuid, 'read', $3, $4::jsonb, '[]'::jsonb, 120000, 'mkv', 0)`,
		readingID, sourceID, etag, tracks); err != nil {
		env.t.Fatal(err)
	}
	env.exec(`UPDATE media_sources SET reading_id = $2::uuid WHERE id = $1::uuid`, sourceID, readingID)
	return sourceID, readingID
}

func (env accessEnv) replaceSourceInPlace(sourceID, newKey string) string {
	env.t.Helper()
	tracks, _ := json.Marshal(map[string]any{
		"picture": map[string]any{"codec": "h264", "width": 1920, "height": 1080, "hdr": "sdr"},
		"tracks": []map[string]any{
			{"kind": "audio", "codec": "aac", "language": "eng", "channels": 2, "default": true},
		},
	})
	etag := "replaced-" + newKey
	newReadingID := uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO readings (id, kind, media_source_id, state, token, tracks, chapters, length_ms, container, start_ms)
		 VALUES ($1::uuid, 'video', $2::uuid, 'read', $3, $4::jsonb, '[]'::jsonb, 125000, 'mkv', 0)`,
		newReadingID, sourceID, etag, tracks); err != nil {
		env.t.Fatal(err)
	}
	env.exec(`UPDATE media_sources SET reading_id = $2::uuid, object_etag = $3, checked_token = $3, seen_token = $3 WHERE id = $1::uuid`,
		sourceID, newReadingID, etag)
	return newReadingID
}

func (env accessEnv) addMirrorCopy(itemID, key, readingID string) string {
	env.t.Helper()
	var token string
	if err := env.pool.QueryRow(context.Background(), `SELECT token FROM readings WHERE id = $1::uuid`, readingID).Scan(&token); err != nil {
		env.t.Fatal(err)
	}
	sourceID := uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, reading_id, state, size, content_identity)
		 VALUES ($1::uuid, $2::uuid, 'backup', $3, $4, $4, $4, $5::uuid, 'present', 1000, '')`,
		sourceID, itemID, key, token, readingID); err != nil {
		env.t.Fatal(err)
	}
	return sourceID
}

func (env accessEnv) addPlayback(deviceID, profileID, titleID, versionID string) string {
	env.t.Helper()
	secret := fmt.Sprintf("S-%s-%d", profileID[:8], time.Now().UnixNano())
	h := sha256.Sum256([]byte(secret))
	plan, _ := json.Marshal(playback.Plan{Delivery: "file"})
	var id string
	if err := env.pool.QueryRow(context.Background(),
		`INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms)
		 VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, 0, 1000, 1000) RETURNING id::text`,
		h[:], deviceID, profileID, titleID, versionID, plan).Scan(&id); err != nil {
		env.t.Fatal(err)
	}
	return id
}

func TestLimitedProfileEnforcesAllSurfacesAndNonLeakage(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	now := time.Now().UTC()

	accountID := env.addAccount("household-main", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	parentDev, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)

	parentV := finding.Viewer{AccountID: accountID, ProfileID: parentProfile, DeviceID: parentDev}
	childV := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	filmOK := env.addFilm("Harbor Lantern", 10, []string{"Adventure"})
	_, vOK := env.addVersionSource(filmOK, "harbor.mkv", "eng", now.Add(-2*time.Hour))
	filmHidden := env.addFilm("Shadow Signal", 20, []string{"Thriller"})
	_, vHidden := env.addVersionSource(filmHidden, "shadow.mkv", "jpn", now.Add(-time.Hour))
	filmOldOK := env.addFilm("Meadow Song", 5, []string{"Music"})
	env.addVersionSource(filmOldOK, "meadow.mkv", "fra", now.Add(-3*time.Hour))

	// Default-deny: brand-new limited profile sees nothing on every surface.
	if page, err := finding.List(ctx, env.pool, childV, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 50}); err != nil || len(page.Entries) != 0 {
		t.Fatalf("default-deny List(Films) = %d, %v; want 0, nil", len(page.Entries), err)
	}
	if letters, err := finding.Letters(ctx, env.pool, childV, finding.Films, "asc", finding.Filters{}); err != nil || len(letters) != 0 {
		t.Fatalf("default-deny Letters = %v, %v; want empty", letters, err)
	}
	if facets, err := finding.ListFacets(ctx, env.pool, childV, finding.Films); err != nil || len(facets.Genres) != 0 || len(facets.AudioLanguages) != 0 {
		t.Fatalf("default-deny ListFacets = %+v, %v; want empty", facets, err)
	}
	if found, err := finding.Search(ctx, env.pool, childV, "shadow", "", 20); err != nil || len(found.Entries) != 0 {
		t.Fatalf("default-deny Search = %d, %v; want 0", len(found.Entries), err)
	}
	if _, err := finding.Title(ctx, env.pool, childV, filmHidden); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("Title(hidden) = %v, want ErrNotFound", err)
	}
	if err := finding.SetTitleWatched(ctx, env.pool, childV, filmHidden, true); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("SetTitleWatched(hidden) = %v, want ErrNotFound", err)
	}
	if err := finding.RemoveFromContinueWatching(ctx, env.pool, childV, filmHidden); err != nil {
		t.Fatalf("RemoveFromContinueWatching(hidden) = %v, want nil (no-op)", err)
	}
	if err := finding.RemoveFromContinueWatching(ctx, env.pool, childV, "99999999-9999-4999-8999-999999999999"); err != nil {
		t.Fatalf("RemoveFromContinueWatching(unknown) = %v, want nil (no-op)", err)
	}

	// Unreviewed view lists all 3 films for the child profile.
	unrev, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, "film", "", 50)
	if err != nil || len(unrev.Entries) != 3 {
		t.Fatalf("ListUnreviewed(initial) = %d, %v; want 3", len(unrev.Entries), err)
	}

	// Multi-select approve two films at once.
	res, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{filmOK, filmOldOK}, peoplepkg.DecisionApprove)
	if err != nil || res.Updated != 2 {
		t.Fatalf("SetApprovals = %+v, %v; want updated=2", res, err)
	}
	// Parent sees all 3; child sees only the 2 approved.
	if page, err := finding.List(ctx, env.pool, parentV, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 50}); err != nil || len(page.Entries) != 3 {
		t.Fatalf("parent List(Films) = %d, %v; want 3", len(page.Entries), err)
	}
	if page, err := finding.List(ctx, env.pool, childV, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 50}); err != nil || len(page.Entries) != 2 {
		t.Fatalf("child List(Films) = %d, %v; want 2", len(page.Entries), err)
	}
	// Facets must never leak Thriller or jpn from filmHidden.
	facets, err := finding.ListFacets(ctx, env.pool, childV, finding.Films)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range facets.Genres {
		if g == "Thriller" {
			t.Fatalf("facets leaked unapproved genre Thriller: %+v", facets)
		}
	}
	for _, l := range facets.AudioLanguages {
		if l == "jpn" {
			t.Fatalf("facets leaked unapproved audio language jpn: %+v", facets)
		}
	}
	// Continue watching filters BEFORE paging.
	env.exec(`INSERT INTO places (profile_id, title_id, position_ms, moved_at) VALUES
		($1::uuid, $2::uuid, 5000, now() - interval '1 minute'),
		($1::uuid, $3::uuid, 5000, now() - interval '2 minutes'),
		($1::uuid, $4::uuid, 5000, now() - interval '3 minutes')`,
		childProfile, filmHidden, filmOK, filmOldOK)
	cw1, err := finding.ContinueWatching(ctx, env.pool, childV, "", 1)
	if err != nil || len(cw1.Entries) != 1 || cw1.Entries[0].Film == nil || cw1.Entries[0].Film.ID != filmOK || cw1.Next == "" {
		t.Fatalf("ContinueWatching page 1 = %+v, %v; want filmOK with next cursor", cw1, err)
	}
	cw2, err := finding.ContinueWatching(ctx, env.pool, childV, cw1.Next, 1)
	if err != nil || len(cw2.Entries) != 1 || cw2.Entries[0].Film == nil || cw2.Entries[0].Film.ID != filmOldOK || cw2.Next != "" {
		t.Fatalf("ContinueWatching page 2 = %+v, %v; want filmOldOK with empty next", cw2, err)
	}

	// Personal collections hide disallowed items from itemCount, GetCollection, and Reorder, and refuse AddCollectionItem with ErrNotFound.
	col, err := finding.CreateCollection(ctx, env.pool, childV, "Favorites")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := finding.AddCollectionItem(ctx, env.pool, childV, col.ID, filmHidden); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("AddCollectionItem(hidden) = %v, want ErrNotFound", err)
	}
	if _, err := finding.AddCollectionItem(ctx, env.pool, childV, col.ID, filmOK); err != nil {
		t.Fatal(err)
	}
	// Seed a previously-added disallowed row directly to simulate post-revocation.
	env.exec(`INSERT INTO profile_collection_items (collection_id, title_id, position) VALUES ($1::uuid, $2::uuid, 1)`, col.ID, filmHidden)
	cols, err := finding.ListCollections(ctx, env.pool, childV)
	if err != nil || len(cols) != 1 || cols[0].ItemCount != 1 {
		t.Fatalf("ListCollections = %+v, %v; want itemCount=1", cols, err)
	}
	gotCol, err := finding.GetCollection(ctx, env.pool, childV, col.ID)
	if err != nil || len(gotCol.Items) != 1 || gotCol.Items[0].ID != filmOK {
		t.Fatalf("GetCollection = %+v, %v; want [filmOK]", gotCol, err)
	}
	if _, err := finding.ReorderCollectionItems(ctx, env.pool, childV, col.ID, []string{filmOK}); err != nil {
		t.Fatalf("ReorderCollectionItems excluding disallowed failed: %v", err)
	}

	// PlaybackTitleAllowed allows approved version, denies unapproved film.
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, filmOK, vOK); err != nil || !ok {
		t.Fatalf("PlaybackTitleAllowed(filmOK) = %v, %v; want true", ok, err)
	}
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, filmHidden, vHidden); err != nil || ok {
		t.Fatalf("PlaybackTitleAllowed(filmHidden) = %v, %v; want false", ok, err)
	}

	// Unreviewed view now contains only filmHidden.
	unrev, err = finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, "film", "", 50)
	if err != nil || len(unrev.Entries) != 1 || unrev.Entries[0].TitleID != filmHidden {
		t.Fatalf("ListUnreviewed(after approve) = %+v, %v; want [filmHidden]", unrev.Entries, err)
	}

	// Revoking filmOK ends only filmOK's playback with access-changed, leaving filmOldOK's playback running.
	var vOld string
	if err := env.pool.QueryRow(ctx, `SELECT reading_id::text FROM media_sources WHERE item_id = $1::uuid`, filmOldOK).Scan(&vOld); err != nil {
		t.Fatal(err)
	}
	pbOK := env.addPlayback(childDev, childProfile, filmOK, vOK)
	pbOld := env.addPlayback(childDev, childProfile, filmOldOK, vOld)
	if _, err := finding.RevokeApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{filmOK}); err != nil {
		t.Fatal(err)
	}
	if err := playback.EndDisallowedForProfile(ctx, env.pool, childProfile, finding.PlaybackTitleAllowedTx, playback.AccessChanged); err != nil {
		t.Fatal(err)
	}
	var endedBecauseOK, endedBecauseOld *string
	if err := env.pool.QueryRow(ctx, `SELECT ended_because FROM playbacks WHERE id = $1::uuid`, pbOK).Scan(&endedBecauseOK); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT ended_because FROM playbacks WHERE id = $1::uuid`, pbOld).Scan(&endedBecauseOld); err != nil {
		t.Fatal(err)
	}
	if endedBecauseOK == nil || *endedBecauseOK != string(playback.AccessChanged) {
		t.Fatalf("revoked playback ended_because = %v, want %q", endedBecauseOK, playback.AccessChanged)
	}
	if endedBecauseOld != nil {
		t.Fatalf("still-approved playback ended_because = %v, want nil", *endedBecauseOld)
	}
}

func TestShowSeasonSpecialsBlockAndLaterEpisodes(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	now := time.Now().UTC()

	accountID := env.addAccount("show-account", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)
	childV := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	showID := env.addShow("Coastal Tales", 100, []string{"Mystery"})
	s1 := env.addSeason(showID, 1, "Season 1")
	s1e1 := env.addEpisode(s1, 1, "First Light")
	_, s1e1v1 := env.addVersionSource(s1e1, "s1e1.mkv", "eng", now.Add(-2*time.Hour))
	s0 := env.addSeason(showID, 0, "Specials")
	s0e1 := env.addEpisode(s0, 1, "Winter Extra")
	_, s0e1v1 := env.addVersionSource(s0e1, "s0e1.mkv", "eng", now.Add(-2*time.Hour))

	// Approve show: regular season visible, specials hidden and listed in unreviewed.
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{showID}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	details, err := finding.Title(ctx, env.pool, childV, showID)
	if err != nil || details.Show == nil || len(details.Show.Seasons) != 1 || details.Show.Seasons[0].ID != s1 {
		t.Fatalf("show details = %+v, %v; want only season 1", details.Show, err)
	}
	if _, err := finding.Title(ctx, env.pool, childV, s0e1); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("special episode should be hidden: %v", err)
	}
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, s0e1, s0e1v1); err != nil || ok {
		t.Fatalf("special episode playback should be denied: %v, %v", ok, err)
	}
	unrev, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, "season", "", 50)
	if err != nil || len(unrev.Entries) != 1 || unrev.Entries[0].TitleID != s0 || unrev.Entries[0].Reason != finding.ReasonSpecials {
		t.Fatalf("ListUnreviewed(season) = %+v, %v; want [s0 specials]", unrev.Entries, err)
	}

	// Add a LATER regular season 2 and episode 1 after show approval: automatically allowed!
	s2 := env.addSeason(showID, 2, "Season 2")
	s2e1 := env.addEpisode(s2, 1, "High Tide")
	_, s2e1v1 := env.addVersionSource(s2e1, "s2e1.mkv", "eng", time.Now().UTC())
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, s2e1, s2e1v1); err != nil || !ok {
		t.Fatalf("later regular episode should be allowed: %v, %v", ok, err)
	}

	// Add a SECOND version to existing episode s1e1: must be hidden until reviewed.
	_, s1e1v2 := env.addVersionSource(s1e1, "s1e1-directors.mkv", "eng", now)
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, s1e1, s1e1v1); err != nil || !ok {
		t.Fatalf("approved s1e1v1 should stay allowed: %v, %v", ok, err)
	}
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, s1e1, s1e1v2); err != nil || ok {
		t.Fatalf("new s1e1v2 should be denied until reviewed: %v, %v", ok, err)
	}
	unrevEp, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, "episode", "", 50)
	if err != nil || len(unrevEp.Entries) != 1 || unrevEp.Entries[0].TitleID != s1e1 || unrevEp.Entries[0].Reason != finding.ReasonNewVersion {
		t.Fatalf("ListUnreviewed(episode) = %+v, %v; want [s1e1 new-version]", unrevEp.Entries, err)
	}

	// Explicit block on season 1 wins over show approval.
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{s1}, peoplepkg.DecisionBlock); err != nil {
		t.Fatal(err)
	}
	if _, err := finding.Title(ctx, env.pool, childV, s1); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("blocked season 1 should be hidden: %v", err)
	}
	// Season 2 stays visible!
	details, err = finding.Title(ctx, env.pool, childV, showID)
	if err != nil || details.Show == nil || len(details.Show.Seasons) != 1 || details.Show.Seasons[0].ID != s2 {
		t.Fatalf("after blocking s1, show details = %+v, %v; want only s2", details.Show, err)
	}

	// Single-season approval on a separate show exposes only that season.
	otherShow := env.addShow("Bridge Runner", 200, nil)
	os1 := env.addSeason(otherShow, 1, "Season 1")
	os2 := env.addSeason(otherShow, 2, "Season 2")
	os1e1 := env.addEpisode(os1, 1, "Opening")
	env.addVersionSource(os1e1, "os1e1.mkv", "eng", now)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{os1}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	otherDetails, err := finding.Title(ctx, env.pool, childV, otherShow)
	if err != nil || otherDetails.Show == nil || len(otherDetails.Show.Seasons) != 1 || otherDetails.Show.Seasons[0].ID != os1 {
		t.Fatalf("single-season approval show details = %+v, %v; want only os1", otherDetails.Show, err)
	}
	if _, err := finding.Title(ctx, env.pool, childV, os2); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("unapproved os2 should be hidden: %v", err)
	}
}

func TestVersionReplacementCopyAndJoinRules(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	now := time.Now().UTC()

	accountID := env.addAccount("version-join-account", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)
	childV := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	film := env.addFilm("Signal Tower", 10, nil)
	src1, _ := env.addVersionSource(film, "tower-1080.mkv", "eng", now.Add(-2*time.Hour))
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{film}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}

	// Replace src1 in place: approval MUST be kept.
	replacedReading := env.replaceSourceInPlace(src1, "tower-1080-fixed.mkv")
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, film, replacedReading); err != nil || !ok {
		t.Fatalf("in-place replacement should stay allowed: %v, %v", ok, err)
	}

	// Add a mirror copy of the same replaced reading: approval MUST be kept.
	env.addMirrorCopy(film, "tower-backup.mkv", replacedReading)
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, film, replacedReading); err != nil || !ok {
		t.Fatalf("mirror copy should stay allowed: %v, %v", ok, err)
	}

	// Add a brand-new version: hidden from details, denied at playback, shown in unreviewed.
	_, v2 := env.addVersionSource(film, "tower-4k.mkv", "eng", now)
	details, err := finding.Title(ctx, env.pool, childV, film)
	if err != nil || details.Film == nil || len(details.Film.Versions) != 1 || details.Film.Versions[0].ID != replacedReading {
		t.Fatalf("Title versions = %+v, %v; want only [%s]", details.Film.Versions, err, replacedReading)
	}
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, film, v2); err != nil || ok {
		t.Fatalf("new version v2 should be denied: %v, %v", ok, err)
	}
	unrev, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, "film", "", 50)
	if err != nil || len(unrev.Entries) != 1 || unrev.Entries[0].TitleID != film || unrev.Entries[0].Reason != finding.ReasonNewVersion || unrev.Entries[0].UnreviewedVersionCount != 1 {
		t.Fatalf("ListUnreviewed(new-version) = %+v, %v; want [film new-version count=1]", unrev.Entries, err)
	}

	// Re-approve film to accept v2.
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{film}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProfile, film, v2); err != nil || !ok {
		t.Fatalf("re-approved v2 should be allowed: %v, %v", ok, err)
	}

	// Joining two titles: granted only if BOTH were granted.
	filmA := env.addFilm("North Pine", 20, nil)
	env.addVersionSource(filmA, "pine-a.mkv", "eng", now)
	filmB := env.addFilm("North Pine", 21, nil)
	env.addVersionSource(filmB, "pine-b.mkv", "eng", now)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{filmA}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	// Merge unapproved B into approved A: A is NO LONGER granted and appears in unreviewed as merged-title.
	env.exec(`UPDATE items SET merged_into = $1::uuid WHERE id = $2::uuid`, filmA, filmB)
	if _, err := finding.Title(ctx, env.pool, childV, filmA); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("merged title with unapproved member should be hidden: %v", err)
	}
	unrev, err = finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, "film", "", 50)
	if err != nil || len(unrev.Entries) != 1 || unrev.Entries[0].TitleID != filmA || unrev.Entries[0].Reason != finding.ReasonMergedTitle {
		t.Fatalf("ListUnreviewed(merged) = %+v, %v; want [filmA merged-title]", unrev.Entries, err)
	}
	// Re-approve A after join: grants both members and restores access.
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{filmA}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	if _, err := finding.Title(ctx, env.pool, childV, filmA); err != nil {
		t.Fatalf("re-approved merged title should be visible: %v", err)
	}
}

func TestManagementGatesAndNewAccountsSeeNothingAndPurge(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	now := time.Now().UTC()

	pinHash, err := peoplepkg.HashPin("2580")
	if err != nil {
		t.Fatal(err)
	}
	accountID := env.addAccount("gated-account", true, &pinHash)
	otherAccount := env.addAccount("other-account", true, nil)
	otherProfile := env.addProfile(otherAccount, "Stranger", true)

	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, childMgmt := env.addDevice(accountID, childProfile, peoplepkg.WebApp, false, nil)
	_, staleParentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	_, pinReqMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, true, nil)
	future := now.Add(10 * time.Minute)
	_, freshParentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, &future)

	film := env.addFilm("Quiet River", 1, nil)
	_, ver := env.addVersionSource(film, "river.mkv", "eng", now)

	// Limited profile cannot manage approvals.
	if _, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, childMgmt, childProfile, "", "", 10); !errors.Is(err, peoplepkg.LimitedProfile) {
		t.Fatalf("limited profile ListUnreviewed = %v, want LimitedProfile", err)
	}
	// PIN-required device cannot manage approvals.
	if _, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, pinReqMgmt, childProfile, "", "", 10); !errors.Is(err, peoplepkg.PinRequired) {
		t.Fatalf("pin_required ListUnreviewed = %v, want PinRequired", err)
	}
	// Missing fresh OIDC management window refused when PIN is enabled.
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, staleParentMgmt, childProfile, []string{film}, peoplepkg.DecisionApprove); !errors.Is(err, peoplepkg.ManagementRequired) {
		t.Fatalf("no mgmt window SetApprovals = %v, want ManagementRequired", err)
	}
	// Cross-account target profile refused.
	if _, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, freshParentMgmt, otherProfile, "", "", 10); !errors.Is(err, peoplepkg.NotAllowed) {
		t.Fatalf("cross-account ListUnreviewed = %v, want NotAllowed", err)
	}
	// Fresh management window succeeds.
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, freshParentMgmt, childProfile, []string{film}, peoplepkg.DecisionApprove); err != nil {
		t.Fatalf("fresh mgmt window SetApprovals failed: %v", err)
	}

	// Unapproved account sees nothing even on an unrestricted profile, and UnapproveAccount + EndForAccount stops live playback.
	newAcc := env.addAccount("new-unapproved", false, nil)
	newProf := env.addProfile(newAcc, "Owner", false)
	newDev, _ := env.addDevice(newAcc, newProf, "android-mobile", false, nil)
	newV := finding.Viewer{AccountID: newAcc, ProfileID: newProf, DeviceID: newDev}
	if page, err := finding.List(ctx, env.pool, newV, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 50}); err != nil || len(page.Entries) != 0 {
		t.Fatalf("unapproved account List(Films) = %d, %v; want 0", len(page.Entries), err)
	}
	if _, err := finding.Title(ctx, env.pool, newV, film); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("unapproved account Title = %v, want ErrNotFound", err)
	}
	if _, err := peoplepkg.ApproveAccount(ctx, env.pool, newAcc); err != nil {
		t.Fatal(err)
	}
	if page, err := finding.List(ctx, env.pool, newV, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 50}); err != nil || len(page.Entries) != 1 {
		t.Fatalf("approved account List(Films) = %d, %v; want 1", len(page.Entries), err)
	}
	pb := env.addPlayback(newDev, newProf, film, ver)
	if _, err := peoplepkg.UnapproveAccount(ctx, env.pool, newAcc); err != nil {
		t.Fatal(err)
	}
	if err := playback.EndForAccount(ctx, env.pool, newAcc, playback.AccessChanged); err != nil {
		t.Fatal(err)
	}
	var endedBecause *string
	if err := env.pool.QueryRow(ctx, `SELECT ended_because FROM playbacks WHERE id = $1::uuid`, pb).Scan(&endedBecause); err != nil {
		t.Fatal(err)
	}
	if endedBecause == nil || *endedBecause != string(playback.AccessChanged) {
		t.Fatalf("unapproved account playback ended_because = %v, want %q", endedBecause, playback.AccessChanged)
	}

	// Purge cascades approval rows.
	env.exec(`UPDATE profiles SET hidden_at = now() WHERE id = $1::uuid`, childProfile)
	if err := peoplepkg.Purge(ctx, env.pool, childProfile, playback.ForgetPersonIn); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	var count int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM profile_title_approvals WHERE profile_id = $1::uuid`, childProfile).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("profile_title_approvals after purge = %d, want 0", count)
	}
}

func TestUnapprovedAccountRefusedOnApprovalManagement(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	unapprovedAcc := env.addAccount("stranger-unapproved", false, nil)
	prof := env.addProfile(unapprovedAcc, "Owner", false)
	_, mgmt := env.addDevice(unapprovedAcc, prof, peoplepkg.WebApp, false, nil)
	secretFilm := env.addFilm("Vault Secret", 1, nil)
	env.addVersionSource(secretFilm, "vault.mkv", "eng", time.Now().UTC())

	if _, err := finding.ListApprovals(ctx, env.pool, env.peopleSvc, mgmt, prof, "", "", 10); !errors.Is(err, peoplepkg.NotAllowed) {
		t.Fatalf("ListApprovals(unapproved) = %v, want NotAllowed", err)
	}
	if _, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, mgmt, prof, "", "", 10); !errors.Is(err, peoplepkg.NotAllowed) {
		t.Fatalf("ListUnreviewed(unapproved) = %v, want NotAllowed", err)
	}
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, mgmt, prof, []string{secretFilm}, peoplepkg.DecisionApprove); !errors.Is(err, peoplepkg.NotAllowed) {
		t.Fatalf("SetApprovals(unapproved) = %v, want NotAllowed", err)
	}
	if _, err := finding.RevokeApprovals(ctx, env.pool, env.peopleSvc, mgmt, prof, []string{secretFilm}); !errors.Is(err, peoplepkg.NotAllowed) {
		t.Fatalf("RevokeApprovals(unapproved) = %v, want NotAllowed", err)
	}
}

func TestUnreviewedVersionDoesNotLeakIntoFacetsFiltersLettersDetailsOrContinueWatching(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	base := time.Now().UTC().Add(-2 * time.Hour)

	acc := env.addAccount("ver-leak-acc", true, nil)
	parentProf := env.addProfile(acc, "Parent", false)
	childProf := env.addProfile(acc, "Child", true)
	_, parentMgmt := env.addDevice(acc, parentProf, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(acc, childProf, "android-mobile", false, nil)
	childV := finding.Viewer{AccountID: acc, ProfileID: childProf, DeviceID: childDev}

	// Approved film V1: eng, 1080p SDR, 60000 ms.
	film := env.addFilm("Harbor Morning", 10, []string{"Family"})
	src1, v1 := env.addVersionSource(film, "harbor-v1.mkv", "eng", base)
	env.exec(`UPDATE readings SET length_ms = 60000 WHERE id = $1::uuid`, v1)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{film}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	_ = src1

	// Add unreviewed V2: jpn audio + spa subtitle, 4K HDR, 95000 ms.
	v2Tracks, _ := json.Marshal(map[string]any{
		"picture": map[string]any{"codec": "hevc", "width": 3840, "height": 2160, "transfer": "smpte2084"},
		"tracks": []map[string]any{
			{"kind": "audio", "codec": "aac", "language": "jpn", "channels": 2, "default": true},
			{"kind": "subtitle", "language": "spa", "text": true},
		},
	})
	src2 := uuid.NewString()
	v2 := uuid.NewString()
	env.exec(`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, state, size, content_identity, added_at)
		VALUES ($1::uuid, $2::uuid, 'films', 'harbor-v2.mkv', 'etag-v2', 'etag-v2', 'etag-v2', 'present', 2000, '', $3)`,
		src2, film, base.Add(time.Hour))
	env.exec(`INSERT INTO readings (id, kind, media_source_id, state, token, tracks, chapters, length_ms, container, start_ms)
		VALUES ($1::uuid, 'video', $2::uuid, 'read', 'etag-v2', $3::jsonb, '[]'::jsonb, 95000, 'mkv', 0)`,
		v2, src2, v2Tracks)
	env.exec(`UPDATE media_sources SET reading_id = $2::uuid WHERE id = $1::uuid`, src2, v2)

	// Facets, language filters, and letters must NOT expose jpn or spa.
	facets, err := finding.ListFacets(ctx, env.pool, childV, finding.Films)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range facets.AudioLanguages {
		if l == "jpn" {
			t.Fatalf("facets leaked unreviewed audio jpn: %+v", facets)
		}
	}
	for _, l := range facets.SubtitleLanguages {
		if l == "spa" {
			t.Fatalf("facets leaked unreviewed subtitle spa: %+v", facets)
		}
	}
	if page, err := finding.List(ctx, env.pool, childV, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 20, Filters: finding.Filters{AudioLanguages: []string{"jpn"}}}); err != nil || len(page.Entries) != 0 {
		t.Fatalf("audioLanguage=jpn leaked %+v, err=%v", page.Entries, err)
	}
	if page, err := finding.List(ctx, env.pool, childV, finding.Films, finding.Query{Sort: "name", Order: "asc", Limit: 20, Filters: finding.Filters{SubtitleLanguages: []string{"spa"}}}); err != nil || len(page.Entries) != 0 {
		t.Fatalf("subtitleLanguage=spa leaked %+v, err=%v", page.Entries, err)
	}
	if letters, err := finding.Letters(ctx, env.pool, childV, finding.Films, "asc", finding.Filters{AudioLanguages: []string{"jpn"}}); err != nil || len(letters) != 0 {
		t.Fatalf("letters(jpn) leaked %+v, err=%v", letters, err)
	}

	// getTitle(film) must report V1's 60000 ms, not V2's 95000 ms.
	details, err := finding.Title(ctx, env.pool, childV, film)
	if err != nil || details.Film == nil || details.Film.LengthMs == nil || *details.Film.LengthMs != 60000 {
		t.Fatalf("film LengthMs = %+v, err=%v; want 60000", details.Film, err)
	}
	// ContinueWatching must also report V1's 60000 ms.
	env.exec(`INSERT INTO places (profile_id, title_id, position_ms, moved_at) VALUES ($1::uuid, $2::uuid, 10000, now())`, childProf, film)
	cw, err := finding.ContinueWatching(ctx, env.pool, childV, "", 10)
	if err != nil || len(cw.Entries) != 1 || cw.Entries[0].LengthMs == nil || *cw.Entries[0].LengthMs != 60000 {
		t.Fatalf("ContinueWatching LengthMs = %+v, err=%v; want 60000", cw.Entries, err)
	}

	// Episode whose approved V1 is 'waiting' and unreviewed V2 is 'read' must
	// report ready=false on show details as well as episode details.
	show := env.addShow("Foggy Pier", 20, nil)
	s1 := env.addSeason(show, 1, "S1")
	ep := env.addEpisode(s1, 1, "First")
	_, epV1 := env.addVersionSource(ep, "ep-v1.mkv", "eng", base)
	env.exec(`UPDATE readings SET state = 'waiting' WHERE id = $1::uuid`, epV1)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{show}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	env.addVersionSource(ep, "ep-v2.mkv", "jpn", base.Add(time.Hour))
	sd, err := finding.Title(ctx, env.pool, childV, show)
	if err != nil || sd.Show == nil || len(sd.Show.Seasons) != 1 || len(sd.Show.Seasons[0].Episodes) != 1 {
		t.Fatalf("show details = %+v, err=%v", sd.Show, err)
	}
	if sd.Show.Seasons[0].Episodes[0].Ready {
		t.Fatalf("show details leaked ready=true from unreviewed episode V2")
	}
	if sf, err := finding.ListFacets(ctx, env.pool, childV, finding.Shows); err != nil {
		t.Fatal(err)
	} else {
		for _, l := range sf.AudioLanguages {
			if l == "jpn" {
				t.Fatalf("show facets leaked unreviewed jpn: %+v", sf)
			}
		}
	}
}

func TestSetTitleWatchedSkipsBlockedEpisodesAndSupportsPartialShow(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	now := time.Now().UTC()

	acc := env.addAccount("watch-acc", true, nil)
	parentProf := env.addProfile(acc, "Parent", false)
	childProf := env.addProfile(acc, "Child", true)
	_, parentMgmt := env.addDevice(acc, parentProf, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(acc, childProf, "android-mobile", false, nil)
	childV := finding.Viewer{AccountID: acc, ProfileID: childProf, DeviceID: childDev}

	show := env.addShow("Harbor Watch", 10, nil)
	s1 := env.addSeason(show, 1, "S1")
	s1e1 := env.addEpisode(s1, 1, "Allowed")
	s1e2 := env.addEpisode(s1, 2, "BlockedEp")
	s2 := env.addSeason(show, 2, "S2")
	s2e1 := env.addEpisode(s2, 1, "BlockedSeasonEp")
	for _, ep := range []string{s1e1, s1e2, s2e1} {
		env.addVersionSource(ep, ep+".mkv", "eng", now)
	}
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{show}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{s2, s1e2}, peoplepkg.DecisionBlock); err != nil {
		t.Fatal(err)
	}
	if err := finding.SetTitleWatched(ctx, env.pool, childV, show, true); err != nil {
		t.Fatalf("SetTitleWatched(show): %v", err)
	}
	var marked int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM place_watched_marks WHERE profile_id = $1::uuid AND title_id = ANY($2::uuid[])`,
		childProf, []string{s1e2, s2e1}).Scan(&marked); err != nil {
		t.Fatal(err)
	}
	if marked != 0 {
		t.Fatalf("SetTitleWatched wrote %d marks onto blocked episodes, want 0", marked)
	}
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM place_watched_marks WHERE profile_id = $1::uuid AND title_id = $2::uuid AND watched`,
		childProf, s1e1).Scan(&marked); err != nil {
		t.Fatal(err)
	}
	if marked != 1 {
		t.Fatalf("SetTitleWatched did not mark allowed episode s1e1")
	}

	// Partially-approved show (only S1 approved) can be marked watched without touching unapproved S2.
	pShow := env.addShow("Partial Show", 20, nil)
	ps1 := env.addSeason(pShow, 1, "S1")
	ps2 := env.addSeason(pShow, 2, "S2")
	ps1e1 := env.addEpisode(ps1, 1, "One")
	ps2e1 := env.addEpisode(ps2, 1, "Two")
	env.addVersionSource(ps1e1, "ps1e1.mkv", "eng", now)
	env.addVersionSource(ps2e1, "ps2e1.mkv", "eng", now)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{ps1}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	if err := finding.SetTitleWatched(ctx, env.pool, childV, pShow, true); err != nil {
		t.Fatalf("SetTitleWatched(partial show): %v", err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM place_watched_marks WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		childProf, ps2e1).Scan(&marked); err != nil {
		t.Fatal(err)
	}
	if marked != 0 {
		t.Fatalf("SetTitleWatched wrote mark onto unapproved episode ps2e1")
	}
}

func TestBlockedMergedIntoUnreviewedStaysVisibleInApprovals(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	now := time.Now().UTC()

	acc := env.addAccount("merge-block-acc", true, nil)
	parentProf := env.addProfile(acc, "Parent", false)
	childProf := env.addProfile(acc, "Child", true)
	_, parentMgmt := env.addDevice(acc, parentProf, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(acc, childProf, "android-mobile", false, nil)
	childV := finding.Viewer{AccountID: acc, ProfileID: childProf, DeviceID: childDev}

	m1 := env.addFilm("Mirror One", 1, nil)
	m2 := env.addFilm("Mirror Two", 2, nil)
	env.addVersionSource(m1, "m1.mkv", "eng", now)
	env.addVersionSource(m2, "m2.mkv", "eng", now)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{m1}, peoplepkg.DecisionBlock); err != nil {
		t.Fatal(err)
	}
	env.exec(`UPDATE items SET merged_into = $1::uuid WHERE id = $2::uuid`, m2, m1)

	if _, err := finding.Title(ctx, env.pool, childV, m2); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("merged blocked m2 should be hidden: %v", err)
	}
	apps, err := finding.ListApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, "", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(apps.Entries) != 1 || apps.Entries[0].TitleID != m2 || apps.Entries[0].Decision != peoplepkg.DecisionBlock {
		t.Fatalf("ListApprovals = %+v, want [{TitleID:%s Decision:block}]", apps.Entries, m2)
	}
	unrev, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, "film", "", 20)
	if err != nil || len(unrev.Entries) != 0 {
		t.Fatalf("ListUnreviewed = %+v, err=%v; want empty for blocked merged title", unrev.Entries, err)
	}
	// Revoking m2 removes block across merge group and returns m2 to unreviewed.
	if _, err := finding.RevokeApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{m2}); err != nil {
		t.Fatal(err)
	}
	unrev, err = finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, "film", "", 20)
	if err != nil || len(unrev.Entries) != 1 || unrev.Entries[0].TitleID != m2 || unrev.Entries[0].Reason != finding.ReasonNewTitle {
		t.Fatalf("ListUnreviewed after revoke = %+v, err=%v; want [m2 new-title]", unrev.Entries, err)
	}

	// Approved title merged into unreviewed canonical shows as merged-title.
	a1 := env.addFilm("Approved One", 3, nil)
	a2 := env.addFilm("Merged Target", 4, nil)
	env.addVersionSource(a1, "a1.mkv", "eng", now)
	env.addVersionSource(a2, "a2.mkv", "eng", now)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{a1}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	env.exec(`UPDATE items SET merged_into = $1::uuid WHERE id = $2::uuid`, a2, a1)
	unrev, err = finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, "film", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	foundMerged := false
	for _, e := range unrev.Entries {
		if e.TitleID == a2 && e.Reason == finding.ReasonMergedTitle {
			foundMerged = true
		}
	}
	if !foundMerged {
		t.Fatalf("approved alias merged into unreviewed target missing as merged-title: %+v", unrev.Entries)
	}
}

func TestApprovingNewVersionEpisodeAttachesToParentAndDeleteNeverPromotesV2(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)
	base := time.Now().UTC().Add(-2 * time.Hour)

	acc := env.addAccount("ep-snap-acc", true, nil)
	parentProf := env.addProfile(acc, "Parent", false)
	childProf := env.addProfile(acc, "Child", true)
	_, parentMgmt := env.addDevice(acc, parentProf, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(acc, childProf, "android-mobile", false, nil)
	childV := finding.Viewer{AccountID: acc, ProfileID: childProf, DeviceID: childDev}

	show := env.addShow("Tide Bell", 10, nil)
	s1 := env.addSeason(show, 1, "S1")
	ep := env.addEpisode(s1, 1, "First")
	src1, v1 := env.addVersionSource(ep, "ep-v1.mkv", "eng", base)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{show}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	_, v2 := env.addVersionSource(ep, "ep-v2.mkv", "eng", base.Add(time.Hour))

	// Hiding/removing V1 of pre-existing episode must NOT silently promote unreviewed V2.
	env.exec(`UPDATE media_sources SET state = 'hidden' WHERE id = $1::uuid`, src1)
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProf, ep, v2); err != nil || ok {
		t.Fatalf("deleting V1 silently promoted unreviewed V2: allowed=%v err=%v", ok, err)
	}
	unrev, err := finding.ListUnreviewed(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, "episode", "", 20)
	if err != nil || len(unrev.Entries) != 1 || unrev.Entries[0].TitleID != ep || unrev.Entries[0].Reason != finding.ReasonNewVersion {
		t.Fatalf("ListUnreviewed after V1 missing = %+v, err=%v; want [ep new-version]", unrev.Entries, err)
	}

	// Restore V1 and approve ep (new-version): must attach to show approval, NOT create standalone episode row.
	env.exec(`UPDATE media_sources SET state = 'present' WHERE id = $1::uuid`, src1)
	if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{ep}, peoplepkg.DecisionApprove); err != nil {
		t.Fatal(err)
	}
	var epRows int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM profile_title_approvals WHERE profile_id = $1::uuid AND title_id = $2::uuid`, childProf, ep).Scan(&epRows); err != nil {
		t.Fatal(err)
	}
	if epRows != 0 {
		t.Fatalf("expected no standalone episode approval row, got %d", epRows)
	}
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProf, ep, v2); err != nil || !ok {
		t.Fatalf("approved V2 should be playable: allowed=%v err=%v", ok, err)
	}
	// Revoking parent show must immediately revoke ep too!
	if _, err := finding.RevokeApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProf, []string{show}); err != nil {
		t.Fatal(err)
	}
	if _, err := finding.Title(ctx, env.pool, childV, ep); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("episode survived parent show revocation: %v", err)
	}
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProf, ep, v1); err != nil || ok {
		t.Fatalf("episode V1 survived parent show revocation: allowed=%v err=%v", ok, err)
	}
	if ok, err := finding.PlaybackTitleAllowed(ctx, env.pool, childProf, ep, v2); err != nil || ok {
		t.Fatalf("episode V2 survived parent show revocation: allowed=%v err=%v", ok, err)
	}
}

func TestAShowListsTheSeasonOfASinglyApprovedEpisode(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)

	accountID := env.addAccount("episode-account", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)
	childV := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	showID := env.addShow("Harbour Lights", 100, nil)
	s1 := env.addSeason(showID, 1, "Season 1")
	env.addEpisode(s1, 1, "Low Water")
	s1e2 := env.addEpisode(s1, 2, "Slack Tide")
	s2 := env.addSeason(showID, 2, "Season 2")
	env.addEpisode(s2, 1, "Spring Tide")
	s0 := env.addSeason(showID, 0, "Specials")
	s0e1 := env.addEpisode(s0, 1, "Winter Extra")
	env.addEpisode(s0, 2, "Summer Extra")

	decide := func(titleID, decision string) {
		t.Helper()
		if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{titleID}, decision); err != nil {
			t.Fatal(err)
		}
	}
	listed := func(want ...string) {
		t.Helper()
		details, err := finding.Title(ctx, env.pool, childV, showID)
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, season := range details.Show.Seasons {
			for _, episode := range season.Episodes {
				got = append(got, season.ID+"/"+episode.ID)
			}
			if len(season.Episodes) == 0 {
				got = append(got, season.ID+"/")
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("show lists %v, want %v", got, want)
		}
	}

	decide(s1e2, peoplepkg.DecisionApprove)
	listed(s1 + "/" + s1e2)
	decide(s0e1, peoplepkg.DecisionApprove)
	listed(s1+"/"+s1e2, s0+"/"+s0e1)
	// A block on the season wins over the approval of its episode.
	decide(s1, peoplepkg.DecisionBlock)
	listed(s0 + "/" + s0e1)
}

func TestAShowsFilterChoicesIncludeASinglyApprovedEpisode(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)

	accountID := env.addAccount("facet-account", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)
	childV := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	now := time.Now().UTC()
	genre := func(titleID, name string) {
		env.exec(`INSERT INTO title_enrichment (item_id, provider, facts) VALUES ($1::uuid, 'tmdb', jsonb_build_object('genres', jsonb_build_array($2::text)))`, titleID, name)
	}

	// One approved episode beside an unapproved one and an unapproved show.
	showID := env.addShow("Harbour Lights", 100, []string{"Mystery"})
	season := env.addSeason(showID, 1, "Season 1")
	episode := env.addEpisode(season, 1, "Low Water")
	genre(episode, "Comedy")
	env.addVersionSource(episode, "s1e1.mkv", "eng", now)
	sibling := env.addEpisode(season, 2, "Slack Tide")
	genre(sibling, "Thriller")
	env.addVersionSource(sibling, "s1e2.mkv", "deu", now)
	unapproved := env.addShow("Night Ferry", 200, []string{"Horror"})
	other := env.addEpisode(env.addSeason(unapproved, 1, "Season 1"), 1, "Crossing")
	env.addVersionSource(other, "other.mkv", "spa", now)

	// A show of which one season alone is approved.
	seasonShow := env.addShow("Bridge Runner", 300, []string{"Family"})
	approvedSeason := env.addSeason(seasonShow, 1, "Season 1")
	env.addVersionSource(env.addEpisode(approvedSeason, 1, "Opening"), "bridge.mkv", "swe", now)

	for _, titleID := range []string{episode, approvedSeason} {
		if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, []string{titleID}, peoplepkg.DecisionApprove); err != nil {
			t.Fatal(err)
		}
	}
	// A version added after the approval waits for review.
	env.addVersionSource(episode, "s1e1-dub.mkv", "fra", now.Add(time.Hour))

	facets, err := finding.ListFacets(ctx, env.pool, childV, finding.Shows)
	if err != nil || !slices.Equal(facets.Genres, []string{"Comedy", "Family", "Mystery"}) ||
		!slices.Equal(facets.AudioLanguages, []string{"eng", "swe"}) {
		t.Fatalf("ListFacets(Shows) = %+v, %v; want only the approved episode's and season's choices", facets, err)
	}
}

// Each title here has a genre and a language of its own, so the choices name
// exactly which titles were counted.
func TestAShowsFilterChoicesLeaveOutWhatIsBlockedOrNotApproved(t *testing.T) {
	ctx := context.Background()
	env := newAccessEnv(t)

	accountID := env.addAccount("facet-account", true, nil)
	parentProfile := env.addProfile(accountID, "Parent", false)
	childProfile := env.addProfile(accountID, "Child", true)
	_, parentMgmt := env.addDevice(accountID, parentProfile, peoplepkg.WebApp, false, nil)
	childDev, _ := env.addDevice(accountID, childProfile, "android-mobile", false, nil)
	childV := finding.Viewer{AccountID: accountID, ProfileID: childProfile, DeviceID: childDev}

	episode := func(season string, number int, genre, lang string) string {
		id := env.addEpisode(season, number, genre)
		env.exec(`INSERT INTO title_enrichment (item_id, provider, facts) VALUES ($1::uuid, 'tmdb', jsonb_build_object('genres', jsonb_build_array($2::text)))`, id, genre)
		env.addVersionSource(id, id+".mkv", lang, time.Now())
		return id
	}
	decide := func(decision string, titleIDs ...string) {
		t.Helper()
		if _, err := finding.SetApprovals(ctx, env.pool, env.peopleSvc, parentMgmt, childProfile, titleIDs, decision); err != nil {
			t.Fatal(err)
		}
	}

	whole := env.addShow("Whole", 1, []string{"Whole show"})
	wholeSeason := env.addSeason(whole, 1, "Season 1")
	episode(wholeSeason, 1, "Whole kept", "eng")
	blockedEpisode := episode(wholeSeason, 2, "Whole blocked episode", "deu")
	blockedSeason := env.addSeason(whole, 2, "Season 2")
	episode(blockedSeason, 1, "Whole blocked season", "fra")
	decide(peoplepkg.DecisionApprove, whole)
	decide(peoplepkg.DecisionBlock, blockedEpisode, blockedSeason)

	single := env.addSeason(env.addShow("Single", 2, []string{"Single show"}), 1, "Season 1")
	kept := episode(single, 1, "Single kept", "swe")
	episode(single, 2, "Single not approved", "spa")
	decide(peoplepkg.DecisionApprove, kept)

	// Approved, but with nothing left to watch: the show alone is still listed.
	emptied := env.addSeason(env.addShow("Emptied", 3, []string{"Emptied show"}), 1, "Season 1")
	only := episode(emptied, 1, "Emptied only episode", "ita")
	decide(peoplepkg.DecisionApprove, emptied)
	decide(peoplepkg.DecisionBlock, only)

	refusedShow := env.addShow("Refused", 4, []string{"Refused show"})
	inRefused := episode(env.addSeason(refusedShow, 1, "Season 1"), 1, "Refused show episode", "nld")
	decide(peoplepkg.DecisionApprove, inRefused)
	decide(peoplepkg.DecisionBlock, refusedShow)

	refusedSeason := env.addSeason(env.addShow("Refused season", 5, []string{"Refused season show"}), 1, "Season 1")
	inRefusedSeason := episode(refusedSeason, 1, "Refused season episode", "jpn")
	decide(peoplepkg.DecisionApprove, inRefusedSeason)
	decide(peoplepkg.DecisionBlock, refusedSeason)

	episode(env.addSeason(env.addShow("Unreviewed", 6, []string{"Unreviewed show"}), 1, "Season 1"), 1, "Unreviewed episode", "pol")

	facets, err := finding.ListFacets(ctx, env.pool, childV, finding.Shows)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Emptied show", "Single kept", "Single show", "Whole kept", "Whole show"}; !slices.Equal(facets.Genres, want) {
		t.Errorf("genres = %q, want %q", facets.Genres, want)
	}
	if want := []string{"eng", "swe"}; !slices.Equal(facets.AudioLanguages, want) {
		t.Errorf("audio languages = %q, want %q", facets.AudioLanguages, want)
	}
}

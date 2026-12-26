//go:build integration

package finding_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/dbtest"
	"jellyscale/internal/finding"
	peoplepkg "jellyscale/internal/people"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

const testPublicOrigin = "https://films.example.test"

type collectionEnv struct {
	t      *testing.T
	db     servertest.Database
	pool   *pgxpool.Pool
	server *httptest.Server
	client *http.Client
}

type testDevice struct {
	id         string
	accountID  string
	profileID  string
	credential string
	pageKey    string
	web        bool
}

func newCollectionEnv(t *testing.T) *collectionEnv {
	t.Helper()
	db := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", db.User, db.Password, host, port, db.Name)
	ctx := context.Background()
	pool, err := dbtest.OpenDSN(ctx, dsn)
	if err != nil {
		t.Fatalf("open migrated pool: %v", err)
	}
	t.Cleanup(pool.Close)

	peopleSvc, err := peoplepkg.New(pool, peoplepkg.Settings{
		Identity: config.Identity{
			Issuer:        "https://id.example.test",
			ClientID:      "jellyscale",
			GroupsScope:   "groups",
			GroupsClaim:   "groups",
			OperatorGroup: "operators",
		},
		PublicAddress: testPublicOrigin,
		ClientSecret:  "test-client-secret",
		SealKey:       []byte("01234567890123456789012345678901"),
	})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := contract.New(&contract.Dependencies{
		DB:            pool,
		People:        peopleSvc,
		PublicAddress: testPublicOrigin,
	})
	if err != nil {
		t.Fatal(err)
	}
	handler.Ready()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return &collectionEnv{
		t:      t,
		db:     db,
		pool:   pool,
		server: srv,
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

func randomCred(t *testing.T) (string, []byte) {
	t.Helper()
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	raw := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(raw))
	return raw, sum[:]
}

func (e *collectionEnv) addAccount(subject string) (string, string) {
	e.t.Helper()
	ctx := context.Background()
	var accountID, profileID string
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO accounts (issuer, subject, name, state, groups) VALUES ('https://id.example.test', $1, $2, 'active', '{}') RETURNING id::text`,
		subject, "Account "+subject).Scan(&accountID); err != nil {
		e.t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`,
		accountID, "Profile "+subject).Scan(&profileID); err != nil {
		e.t.Fatal(err)
	}
	return accountID, profileID
}

func (e *collectionEnv) addProfile(accountID, name string) string {
	e.t.Helper()
	var profileID string
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`,
		accountID, name).Scan(&profileID); err != nil {
		e.t.Fatal(err)
	}
	return profileID
}

func (e *collectionEnv) addNativeDevice(accountID, profileID string) testDevice {
	e.t.Helper()
	raw, hash := randomCred(e.t)
	var id string
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash)
		VALUES ($1::uuid, $2::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', $3)
		RETURNING id::text`,
		accountID, profileID, hash).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return testDevice{id: id, accountID: accountID, profileID: profileID, credential: raw}
}

func (e *collectionEnv) addWebDevice(accountID, profileID string) testDevice {
	e.t.Helper()
	sessionRaw, _ := randomCred(e.t)
	sessionSum := sha256.Sum256([]byte("web sign-in\x00" + sessionRaw))
	pageKeyRaw, pageKeyHash := randomCred(e.t)
	var id string
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, page_key_hash)
		VALUES ($1::uuid, $2::uuid, 'web', 'https://id.example.test', 'jellyscale', $3, $4)
		RETURNING id::text`,
		accountID, profileID, sessionSum[:], pageKeyHash).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return testDevice{id: id, accountID: accountID, profileID: profileID, credential: sessionRaw, pageKey: pageKeyRaw, web: true}
}

func (e *collectionEnv) addTitle(kind, name string, year *int, parentID string) string {
	e.t.Helper()
	var id string
	var parent any
	if parentID != "" {
		parent = parentID
	}
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO items (id, kind, name, year, parent_id) VALUES (gen_random_uuid(), $1, $2, $3, $4::uuid) RETURNING id::text`,
		kind, name, year, parent).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *collectionEnv) addMediaSource(itemID, key string) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state)
		VALUES (gen_random_uuid(), $1::uuid, 'films', $2, 'etag', 'seen', 1024, 'id', 'key', 'present')`,
		itemID, key); err != nil {
		e.t.Fatal(err)
	}
}

type apiReply struct {
	status int
	body   []byte
	header http.Header
}

func (r apiReply) json(t *testing.T, into any) {
	t.Helper()
	if err := json.Unmarshal(r.body, into); err != nil {
		t.Fatalf("unmarshal %q: %v", string(r.body), err)
	}
}

func (r apiReply) wantRefusal(t *testing.T, status int, reason, action string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("status %d, want %d: %s", r.status, status, string(r.body))
	}
	var got struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
		Action  string `json:"action"`
	}
	r.json(t, &got)
	if got.Service != "jellyscale" || got.Reason != reason || got.Action != action {
		t.Fatalf("refusal = %+v, want service=jellyscale reason=%s action=%s", got, reason, action)
	}
}

func (e *collectionEnv) do(dev *testDevice, origin, secFetchSite, method, path string, payload any) apiReply {
	e.t.Helper()
	var body io.Reader
	if payload != nil {
		switch v := payload.(type) {
		case string:
			body = bytes.NewBufferString(v)
		default:
			encoded, err := json.Marshal(v)
			if err != nil {
				e.t.Fatal(err)
			}
			body = bytes.NewReader(encoded)
		}
	}
	req, err := http.NewRequest(method, e.server.URL+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if dev != nil {
		if dev.web {
			req.AddCookie(&http.Cookie{Name: "__Host-jellyscale", Value: dev.credential})
			req.Header.Set("Jellyscale-Page-Key", dev.pageKey)
			if secFetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", secFetchSite)
			}
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
		} else {
			req.Header.Set("Authorization", "Bearer "+dev.credential)
		}
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return apiReply{status: resp.StatusCode, body: data, header: resp.Header}
}

type colSummary struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	ItemCount int    `json:"itemCount"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

type colDetail struct {
	colSummary
	Items []struct {
		Film *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Year *int   `json:"year"`
		} `json:"film"`
		Show *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Year *int   `json:"year"`
		} `json:"show"`
	} `json:"items"`
}

func (c colDetail) itemIDs(t *testing.T) []string {
	t.Helper()
	ids := make([]string, len(c.Items))
	for i, item := range c.Items {
		if (item.Film == nil) == (item.Show == nil) {
			t.Fatalf("item %d must have exactly one of film or show: %+v", i, item)
		}
		if item.Film != nil {
			ids[i] = item.Film.ID
		} else {
			ids[i] = item.Show.ID
		}
	}
	return ids
}

func intPtr(v int) *int { return &v }

func TestPersonalCollectionsLifecycleAcrossDevicesAndMediaUntouched(t *testing.T) {
	env := newCollectionEnv(t)
	_ = testenv.DatabaseURL(t)

	// Migration must remain strictly additive: minimum_revision stays below current revision.
	rev, minRev := servertest.Mark(t, env.db.Name)
	if rev < 59 || minRev >= rev {
		t.Fatalf("schema mark = (revision=%d, minimum_revision=%d), want additive revision >= 59 with minimum_revision < revision", rev, minRev)
	}

	accountID, profileID := env.addAccount("alpha")
	deviceA := env.addNativeDevice(accountID, profileID)
	deviceB := env.addWebDevice(accountID, profileID)

	filmOne := env.addTitle("film", "Signal One", intPtr(1999), "")
	filmTwo := env.addTitle("film", "Signal Two", intPtr(2004), "")
	showOne := env.addTitle("show", "Harbour Watch", intPtr(2020), "")
	seasonOne := env.addTitle("season", "Season 1", nil, showOne)
	episodeOne := env.addTitle("episode", "Pilot", nil, seasonOne)
	env.addMediaSource(filmOne, "films/signal-one.mkv")
	env.addMediaSource(filmTwo, "films/signal-two.mkv")

	snapshotItems := func() string {
		t.Helper()
		var out string
		if err := env.pool.QueryRow(context.Background(),
			`SELECT COALESCE(json_agg(row_to_json(t) ORDER BY t.id)::text, '[]') FROM (SELECT id, kind, name, year, hidden_since, merged_into FROM items) t`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		var sources string
		if err := env.pool.QueryRow(context.Background(),
			`SELECT COALESCE(json_agg(row_to_json(s) ORDER BY s.id)::text, '[]') FROM (SELECT id, item_id, store_key, location, state FROM media_sources) s`).Scan(&sources); err != nil {
			t.Fatal(err)
		}
		return out + "|" + sources
	}
	beforeMedia := snapshotItems()

	// Empty list at start.
	reply := env.do(&deviceA, "", "", http.MethodGet, "/api/v1/collections", nil)
	if reply.status != http.StatusOK {
		t.Fatalf("list empty: status %d: %s", reply.status, reply.body)
	}
	if got := reply.header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var emptyList struct {
		Collections []colSummary `json:"collections"`
	}
	reply.json(t, &emptyList)
	if emptyList.Collections == nil || len(emptyList.Collections) != 0 {
		t.Fatalf("expected empty JSON array, got %s", reply.body)
	}

	// Create on device A (native) with surrounding whitespace and a 128-rune name accepted.
	reply = env.do(&deviceA, "", "", http.MethodPost, "/api/v1/collections", map[string]string{"name": "  Weekend Picks \n"})
	if reply.status != http.StatusCreated {
		t.Fatalf("create: status %d: %s", reply.status, reply.body)
	}
	var created colSummary
	reply.json(t, &created)
	if created.Name != "Weekend Picks" || created.ItemCount != 0 {
		t.Fatalf("created = %+v", created)
	}

	// Exact 128 multi-byte code point name succeeds; 129 fails.
	maxName := strings.Repeat("é", finding.MaxCollectionNameRunes)
	if r := env.do(&deviceA, "", "", http.MethodPost, "/api/v1/collections", map[string]string{"name": maxName}); r.status != http.StatusCreated {
		t.Fatalf("128-rune name: status %d: %s", r.status, r.body)
	} else {
		var second colSummary
		r.json(t, &second)
		if r := env.do(&deviceA, "", "", http.MethodDelete, "/api/v1/collections/"+second.ID, nil); r.status != http.StatusNoContent {
			t.Fatalf("delete second: status %d: %s", r.status, r.body)
		}
	}

	// Add filmOne, showOne, filmTwo on device A.
	for _, tid := range []string{filmOne, showOne, filmTwo} {
		r := env.do(&deviceA, "", "", http.MethodPost, "/api/v1/collections/"+created.ID+"/items", map[string]string{"titleId": tid})
		if r.status != http.StatusOK {
			t.Fatalf("add %s: status %d: %s", tid, r.status, r.body)
		}
	}

	// Duplicate add is idempotent and preserves order.
	r := env.do(&deviceA, "", "", http.MethodPost, "/api/v1/collections/"+created.ID+"/items", map[string]string{"titleId": strings.ToUpper(filmOne)})
	if r.status != http.StatusOK {
		t.Fatalf("duplicate add: status %d: %s", r.status, r.body)
	}
	var detail colDetail
	r.json(t, &detail)
	if !slices.Equal(detail.itemIDs(t), []string{filmOne, showOne, filmTwo}) || detail.ItemCount != 3 {
		t.Fatalf("after duplicate add: ids=%v itemCount=%d", detail.itemIDs(t), detail.ItemCount)
	}

	// Seasons and episodes cannot be added directly.
	for _, nonCard := range []string{seasonOne, episodeOne} {
		env.do(&deviceA, "", "", http.MethodPost, "/api/v1/collections/"+created.ID+"/items", map[string]string{"titleId": nonCard}).
			wantRefusal(t, http.StatusNotFound, "title-not-found", "reload")
	}

	// Device B (web session with valid origin) reads the same collection and order.
	r = env.do(&deviceB, testPublicOrigin, "same-origin", http.MethodGet, "/api/v1/collections/"+created.ID, nil)
	if r.status != http.StatusOK {
		t.Fatalf("web get: status %d: %s", r.status, r.body)
	}
	detail = colDetail{}
	r.json(t, &detail)
	if !slices.Equal(detail.itemIDs(t), []string{filmOne, showOne, filmTwo}) {
		t.Fatalf("web get order = %v, want [%s %s %s]", detail.itemIDs(t), filmOne, showOne, filmTwo)
	}
	if detail.Items[0].Film == nil || detail.Items[0].Film.Name != "Signal One" || detail.Items[1].Show == nil || detail.Items[1].Show.Name != "Harbour Watch" {
		t.Fatalf("unexpected card shapes: %s", r.body)
	}

	// Reorder on device B (web), confirm persisted on device A (native).
	reordered := []string{filmTwo, filmOne, showOne}
	r = env.do(&deviceB, testPublicOrigin, "same-origin", http.MethodPut, "/api/v1/collections/"+created.ID+"/items/order", map[string][]string{"titleIds": reordered})
	if r.status != http.StatusOK {
		t.Fatalf("reorder: status %d: %s", r.status, r.body)
	}
	r = env.do(&deviceA, "", "", http.MethodGet, "/api/v1/collections/"+created.ID, nil)
	if r.status != http.StatusOK {
		t.Fatalf("get after reorder: status %d: %s", r.status, r.body)
	}
	detail = colDetail{}
	r.json(t, &detail)
	if !slices.Equal(detail.itemIDs(t), reordered) {
		t.Fatalf("order on device A = %v, want %v", detail.itemIDs(t), reordered)
	}

	// Rename on device B (web), confirm persisted on device A (native) list.
	r = env.do(&deviceB, testPublicOrigin, "same-origin", http.MethodPut, "/api/v1/collections/"+created.ID+"/name", map[string]string{"name": "Late Night Picks"})
	if r.status != http.StatusOK {
		t.Fatalf("rename: status %d: %s", r.status, r.body)
	}
	var renamed colSummary
	r.json(t, &renamed)
	if renamed.Name != "Late Night Picks" || renamed.ItemCount != 3 {
		t.Fatalf("renamed = %+v", renamed)
	}
	r = env.do(&deviceA, "", "", http.MethodGet, "/api/v1/collections", nil)
	var listResp struct {
		Collections []colSummary `json:"collections"`
	}
	r.json(t, &listResp)
	if len(listResp.Collections) != 1 || listResp.Collections[0].Name != "Late Night Picks" || listResp.Collections[0].ItemCount != 3 {
		t.Fatalf("list on device A = %+v", listResp.Collections)
	}

	// Remove middle item on device A; confirm order compacted and idempotent second delete.
	if r := env.do(&deviceA, "", "", http.MethodDelete, "/api/v1/collections/"+created.ID+"/items/"+filmOne, nil); r.status != http.StatusNoContent {
		t.Fatalf("remove item: status %d: %s", r.status, r.body)
	}
	if r := env.do(&deviceA, "", "", http.MethodDelete, "/api/v1/collections/"+created.ID+"/items/"+filmOne, nil); r.status != http.StatusNoContent {
		t.Fatalf("idempotent remove item: status %d: %s", r.status, r.body)
	}
	r = env.do(&deviceB, testPublicOrigin, "same-origin", http.MethodGet, "/api/v1/collections/"+created.ID, nil)
	detail = colDetail{}
	r.json(t, &detail)
	if !slices.Equal(detail.itemIDs(t), []string{filmTwo, showOne}) || detail.ItemCount != 2 {
		t.Fatalf("after remove: ids=%v itemCount=%d", detail.itemIDs(t), detail.ItemCount)
	}

	// Delete collection on device B; verify gone on device A.
	if r := env.do(&deviceB, testPublicOrigin, "same-origin", http.MethodDelete, "/api/v1/collections/"+created.ID, nil); r.status != http.StatusNoContent {
		t.Fatalf("delete: status %d: %s", r.status, r.body)
	}
	env.do(&deviceA, "", "", http.MethodGet, "/api/v1/collections/"+created.ID, nil).
		wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")

	// Media and library tables are completely untouched.
	if afterMedia := snapshotItems(); afterMedia != beforeMedia {
		t.Fatalf("media/library tables changed during collection operations:\nbefore: %s\nafter:  %s", beforeMedia, afterMedia)
	}
}

func TestPersonalCollectionsStrictCrossProfileIsolationAndCSRF(t *testing.T) {
	env := newCollectionEnv(t)

	accountA, profileA1 := env.addAccount("account-a")
	profileA2 := env.addProfile(accountA, "Second Profile")
	accountB, profileB1 := env.addAccount("account-b")

	owner := env.addNativeDevice(accountA, profileA1)
	sameAcctOtherProfile := env.addNativeDevice(accountA, profileA2)
	otherAcct := env.addNativeDevice(accountB, profileB1)
	ownerWeb := env.addWebDevice(accountA, profileA1)

	filmOne := env.addTitle("film", "Alpha Film", intPtr(2011), "")
	filmTwo := env.addTitle("film", "Beta Film", intPtr(2012), "")

	// Owner creates a collection and populates it.
	r := env.do(&owner, "", "", http.MethodPost, "/api/v1/collections", map[string]string{"name": "Private List"})
	if r.status != http.StatusCreated {
		t.Fatalf("create: status %d: %s", r.status, r.body)
	}
	var owned colSummary
	r.json(t, &owned)
	if r := env.do(&owner, "", "", http.MethodPost, "/api/v1/collections/"+owned.ID+"/items", map[string]string{"titleId": filmOne}); r.status != http.StatusOK {
		t.Fatalf("add item: status %d: %s", r.status, r.body)
	}

	// Both same-account different profile AND different-account profile are completely isolated.
	for label, intruder := range map[string]*testDevice{
		"same-account-other-profile": &sameAcctOtherProfile,
		"other-account":              &otherAcct,
	} {
		t.Run(label, func(t *testing.T) {
			listReply := env.do(intruder, "", "", http.MethodGet, "/api/v1/collections", nil)
			if listReply.status != http.StatusOK {
				t.Fatalf("list: status %d: %s", listReply.status, listReply.body)
			}
			var listed struct {
				Collections []colSummary `json:"collections"`
			}
			listReply.json(t, &listed)
			if len(listed.Collections) != 0 {
				t.Fatalf("intruder saw collections: %+v", listed.Collections)
			}

			env.do(intruder, "", "", http.MethodGet, "/api/v1/collections/"+owned.ID, nil).
				wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")
			env.do(intruder, "", "", http.MethodPut, "/api/v1/collections/"+owned.ID+"/name", map[string]string{"name": "Hijacked"}).
				wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")
			env.do(intruder, "", "", http.MethodDelete, "/api/v1/collections/"+owned.ID, nil).
				wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")
			// Adding even a nonexistent titleId must return collection-not-found, never title-not-found.
			env.do(intruder, "", "", http.MethodPost, "/api/v1/collections/"+owned.ID+"/items", map[string]string{"titleId": "99999999-9999-4999-8999-999999999999"}).
				wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")
			env.do(intruder, "", "", http.MethodPost, "/api/v1/collections/"+owned.ID+"/items", map[string]string{"titleId": filmTwo}).
				wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")
			env.do(intruder, "", "", http.MethodDelete, "/api/v1/collections/"+owned.ID+"/items/"+filmOne, nil).
				wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")
			env.do(intruder, "", "", http.MethodPut, "/api/v1/collections/"+owned.ID+"/items/order", map[string][]string{"titleIds": {filmOne}}).
				wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")
		})
	}

	// Owner's collection is completely unchanged.
	check := env.do(&owner, "", "", http.MethodGet, "/api/v1/collections/"+owned.ID, nil)
	var detail colDetail
	check.json(t, &detail)
	if detail.Name != "Private List" || !slices.Equal(detail.itemIDs(t), []string{filmOne}) {
		t.Fatalf("owner collection mutated after cross-profile attempts: %+v", detail)
	}

	// Unauthenticated requests are rejected with 401 not-signed-in.
	for _, call := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/collections", nil},
		{http.MethodPost, "/api/v1/collections", map[string]string{"name": "Anon"}},
		{http.MethodGet, "/api/v1/collections/" + owned.ID, nil},
		{http.MethodPut, "/api/v1/collections/" + owned.ID + "/name", map[string]string{"name": "Anon"}},
		{http.MethodDelete, "/api/v1/collections/" + owned.ID, nil},
		{http.MethodPost, "/api/v1/collections/" + owned.ID + "/items", map[string]string{"titleId": filmOne}},
		{http.MethodDelete, "/api/v1/collections/" + owned.ID + "/items/" + filmOne, nil},
		{http.MethodPut, "/api/v1/collections/" + owned.ID + "/items/order", map[string][]string{"titleIds": {filmOne}}},
	} {
		env.do(nil, "", "", call.method, call.path, call.body).
			wantRefusal(t, http.StatusUnauthorized, "not-signed-in", "sign-in")
	}

	// Bad Origin and missing Origin/Sec-Fetch-Site on web cookie mutations are rejected with 403 wrong-origin.
	for _, call := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/collections", nil},
		{http.MethodPost, "/api/v1/collections", map[string]string{"name": "CSRF"}},
		{http.MethodPut, "/api/v1/collections/" + owned.ID + "/name", map[string]string{"name": "CSRF"}},
		{http.MethodDelete, "/api/v1/collections/" + owned.ID, nil},
		{http.MethodPost, "/api/v1/collections/" + owned.ID + "/items", map[string]string{"titleId": filmTwo}},
		{http.MethodDelete, "/api/v1/collections/" + owned.ID + "/items/" + filmOne, nil},
		{http.MethodPut, "/api/v1/collections/" + owned.ID + "/items/order", map[string][]string{"titleIds": {filmOne}}},
	} {
		env.do(&ownerWeb, "https://evil.example.test", "cross-site", call.method, call.path, call.body).
			wantRefusal(t, http.StatusForbidden, "wrong-origin", "ask-operator")
		env.do(&ownerWeb, "", "", call.method, call.path, call.body).
			wantRefusal(t, http.StatusForbidden, "wrong-origin", "update-app")
	}

	// Switching the active profile on a device immediately switches which collections it sees.
	if r := env.do(&owner, "", "", http.MethodPut, "/api/v1/profiles/selected", map[string]string{"profileId": profileA2}); r.status != http.StatusNoContent {
		t.Fatalf("switch profile: status %d: %s", r.status, r.body)
	}
	env.do(&owner, "", "", http.MethodGet, "/api/v1/collections/"+owned.ID, nil).
		wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")

	// Removing and purging a profile cascades its collections and items cleanly.
	ctx := context.Background()
	if _, err := env.pool.Exec(ctx, `UPDATE profiles SET hidden_at = now() WHERE id = $1::uuid`, profileA1); err != nil {
		t.Fatal(err)
	}
	if err := peoplepkg.Purge(ctx, env.pool, profileA1); err != nil {
		t.Fatalf("purge profile: %v", err)
	}
	if got := servertest.CountRows(t, env.db.Name, `SELECT COUNT(*) FROM profile_collections WHERE id = $1::uuid`, owned.ID); got != 0 {
		t.Fatalf("purged profile's collection remained (%d rows)", got)
	}
	if got := servertest.CountRows(t, env.db.Name, `SELECT COUNT(*) FROM profile_collection_items WHERE collection_id = $1::uuid`, owned.ID); got != 0 {
		t.Fatalf("purged profile's collection items remained (%d rows)", got)
	}
}

func TestPersonalCollectionsHiddenRemovedMergedAndValidationAndBounds(t *testing.T) {
	env := newCollectionEnv(t)
	ctx := context.Background()
	accountID, profileID := env.addAccount("gamma")
	device := env.addNativeDevice(accountID, profileID)

	filmA := env.addTitle("film", "Film A", intPtr(2001), "")
	filmB := env.addTitle("film", "Film B", intPtr(2002), "")
	filmC := env.addTitle("film", "Film C", intPtr(2003), "")
	filmD := env.addTitle("film", "Film D", intPtr(2004), "")
	filmAlias := env.addTitle("film", "Film B Alias", intPtr(2002), "")

	r := env.do(&device, "", "", http.MethodPost, "/api/v1/collections", map[string]string{"name": "Curated"})
	var col colSummary
	r.json(t, &col)

	for _, tid := range []string{filmA, filmB, filmC, filmD} {
		if r := env.do(&device, "", "", http.MethodPost, "/api/v1/collections/"+col.ID+"/items", map[string]string{"titleId": tid}); r.status != http.StatusOK {
			t.Fatalf("add %s: status %d: %s", tid, r.status, r.body)
		}
	}

	// Hide filmB and delete filmC from items: reads succeed, omit both, and decrement itemCount.
	if _, err := env.pool.Exec(ctx, `UPDATE items SET hidden_since = now() WHERE id = $1::uuid`, filmB); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `DELETE FROM items WHERE id = $1::uuid`, filmC); err != nil {
		t.Fatal(err)
	}

	r = env.do(&device, "", "", http.MethodGet, "/api/v1/collections/"+col.ID, nil)
	if r.status != http.StatusOK {
		t.Fatalf("get with hidden/removed: status %d: %s", r.status, r.body)
	}
	var detail colDetail
	r.json(t, &detail)
	if !slices.Equal(detail.itemIDs(t), []string{filmA, filmD}) || detail.ItemCount != 2 {
		t.Fatalf("got ids=%v itemCount=%d, want [%s %s] count=2", detail.itemIDs(t), detail.ItemCount, filmA, filmD)
	}

	var listResp struct {
		Collections []colSummary `json:"collections"`
	}
	env.do(&device, "", "", http.MethodGet, "/api/v1/collections", nil).json(t, &listResp)
	if listResp.Collections[0].ItemCount != 2 {
		t.Fatalf("list itemCount = %d, want 2 (must not leak hidden/removed)", listResp.Collections[0].ItemCount)
	}

	// Reordering visible items works and preserves the hidden row behind them.
	r = env.do(&device, "", "", http.MethodPut, "/api/v1/collections/"+col.ID+"/items/order", map[string][]string{"titleIds": {filmD, filmA}})
	if r.status != http.StatusOK {
		t.Fatalf("reorder with hidden/removed: status %d: %s", r.status, r.body)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE items SET hidden_since = NULL WHERE id = $1::uuid`, filmB); err != nil {
		t.Fatal(err)
	}
	detail = colDetail{}
	env.do(&device, "", "", http.MethodGet, "/api/v1/collections/"+col.ID, nil).json(t, &detail)
	if !slices.Equal(detail.itemIDs(t), []string{filmD, filmA, filmB}) {
		t.Fatalf("after unhide: ids=%v, want [%s %s %s]", detail.itemIDs(t), filmD, filmA, filmB)
	}

	// Removing a deleted title row succeeds cleanly.
	if r := env.do(&device, "", "", http.MethodDelete, "/api/v1/collections/"+col.ID+"/items/"+filmC, nil); r.status != http.StatusNoContent {
		t.Fatalf("remove deleted title: status %d: %s", r.status, r.body)
	}
	if got := servertest.CountRows(t, env.db.Name, `SELECT COUNT(*) FROM profile_collection_items WHERE collection_id = $1::uuid AND title_id = $2::uuid`, col.ID, filmC); got != 0 {
		t.Fatalf("deleted title row still in collection")
	}

	// Merged titles: adding alias resolves to canonical filmB and deduplicates.
	if _, err := env.pool.Exec(ctx, `UPDATE items SET merged_into = $1::uuid WHERE id = $2::uuid`, filmB, filmAlias); err != nil {
		t.Fatal(err)
	}
	r = env.do(&device, "", "", http.MethodPost, "/api/v1/collections/"+col.ID+"/items", map[string]string{"titleId": filmAlias})
	if r.status != http.StatusOK {
		t.Fatalf("add merged alias: status %d: %s", r.status, r.body)
	}
	detail = colDetail{}
	r.json(t, &detail)
	if !slices.Equal(detail.itemIDs(t), []string{filmD, filmA, filmB}) || detail.ItemCount != 3 {
		t.Fatalf("merged alias duplicated or moved item: ids=%v itemCount=%d", detail.itemIDs(t), detail.ItemCount)
	}

	// Validation errors.
	env.do(&device, "", "", http.MethodPost, "/api/v1/collections", map[string]string{"name": "   "}).
		wantRefusal(t, http.StatusBadRequest, "invalid-request", "update-app")
	env.do(&device, "", "", http.MethodPost, "/api/v1/collections", map[string]string{"name": strings.Repeat("x", finding.MaxCollectionNameRunes+1)}).
		wantRefusal(t, http.StatusBadRequest, "invalid-request", "update-app")
	env.do(&device, "", "", http.MethodPost, "/api/v1/collections/"+col.ID+"/items", map[string]string{"titleId": "99999999-9999-4999-8999-999999999999"}).
		wantRefusal(t, http.StatusNotFound, "title-not-found", "reload")
	env.do(&device, "", "", http.MethodGet, "/api/v1/collections/not-a-uuid", nil).
		wantRefusal(t, http.StatusNotFound, "collection-not-found", "reload")
	// Reorder with stale/mismatched membership returns 409 collection-changed (reload);
	// duplicate IDs in the request remain 400 invalid-request (update-app).
	env.do(&device, "", "", http.MethodPut, "/api/v1/collections/"+col.ID+"/items/order", map[string][]string{"titleIds": {filmD, filmA}}).
		wantRefusal(t, http.StatusConflict, "collection-changed", "reload")
	env.do(&device, "", "", http.MethodPut, "/api/v1/collections/"+col.ID+"/items/order", map[string][]string{"titleIds": {filmD, filmA, filmB, "99999999-9999-4999-8999-999999999999"}}).
		wantRefusal(t, http.StatusConflict, "collection-changed", "reload")
	env.do(&device, "", "", http.MethodPut, "/api/v1/collections/"+col.ID+"/items/order", map[string][]string{"titleIds": {filmD, filmD, filmA}}).
		wantRefusal(t, http.StatusBadRequest, "invalid-request", "update-app")

	// Cross-device stale reorder: deviceB adds a title after deviceA reads the collection;
	// deviceA's stale reorder answers 409 collection-changed with zero state change.
	deviceB := env.addNativeDevice(accountID, profileID)
	staleFilm := env.addTitle("film", "Cross Device Film", intPtr(2024), "")
	if r := env.do(&deviceB, "", "", http.MethodPost, "/api/v1/collections/"+col.ID+"/items", map[string]string{"titleId": staleFilm}); r.status != http.StatusOK {
		t.Fatalf("deviceB add: status %d: %s", r.status, r.body)
	}
	env.do(&device, "", "", http.MethodPut, "/api/v1/collections/"+col.ID+"/items/order", map[string][]string{"titleIds": {filmB, filmA, filmD}}).
		wantRefusal(t, http.StatusConflict, "collection-changed", "reload")
	detail = colDetail{}
	env.do(&device, "", "", http.MethodGet, "/api/v1/collections/"+col.ID, nil).json(t, &detail)
	if !slices.Equal(detail.itemIDs(t), []string{filmD, filmA, filmB, staleFilm}) {
		t.Fatalf("stale reorder mutated collection: ids=%v", detail.itemIDs(t))
	}
	if r := env.do(&device, "", "", http.MethodDelete, "/api/v1/collections/"+col.ID+"/items/"+staleFilm, nil); r.status != http.StatusNoContent {
		t.Fatalf("remove staleFilm: status %d: %s", r.status, r.body)
	}

	// Bounds: 50 collections per profile (1 already exists).
	for i := 1; i < finding.MaxCollectionsPerProfile; i++ {
		if r := env.do(&device, "", "", http.MethodPost, "/api/v1/collections", map[string]string{"name": fmt.Sprintf("List %d", i)}); r.status != http.StatusCreated {
			t.Fatalf("create %d: status %d: %s", i, r.status, r.body)
		}
	}
	env.do(&device, "", "", http.MethodPost, "/api/v1/collections", map[string]string{"name": "One Too Many"}).
		wantRefusal(t, http.StatusConflict, "too-many-collections", "reload")

	// Bounds: 500 items per collection (3 already exist).
	extraFilm := env.addTitle("film", "Overflow Film", intPtr(2025), "")
	if _, err := env.pool.Exec(ctx,
		`INSERT INTO profile_collection_items (collection_id, title_id, position)
		SELECT $1::uuid, gen_random_uuid(), g FROM generate_series(10, $2::int) AS g`,
		col.ID, 10+(finding.MaxItemsPerCollection-3)-1); err != nil {
		t.Fatal(err)
	}
	env.do(&device, "", "", http.MethodPost, "/api/v1/collections/"+col.ID+"/items", map[string]string{"titleId": extraFilm}).
		wantRefusal(t, http.StatusConflict, "collection-full", "reload")
}

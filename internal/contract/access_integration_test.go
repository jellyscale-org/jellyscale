//go:build integration

package contract_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

func TestApprovedTitlesHTTPFlowAndRevocation(t *testing.T) {
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	sealKey := bytes.Repeat([]byte{0x51}, 32)
	peopleSvc, err := people.New(pool, people.Settings{
		Identity:      config.Identity{Issuer: "https://id.example.test", ClientID: "jellyscale"},
		PublicAddress: "https://media.example.test",
		ClientSecret:  "secret",
		SealKey:       sealKey,
		EndDevicePlaybacks: func(ctx context.Context, deviceID, reason string) error {
			return playback.EndForDevice(ctx, pool, deviceID, playback.Refusal(reason))
		},
		EndProfilePlaybacks: func(ctx context.Context, profileID, reason string) error {
			return playback.EndForProfile(ctx, pool, profileID, playback.Refusal(reason))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	playbackSvc := &playback.Service{Pool: pool, Silence: playback.Silence}
	api, err := contract.New(&contract.Dependencies{
		DB:            pool,
		People:        peopleSvc,
		Playback:      playbackSvc,
		PublicAddress: "https://media.example.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	api.Ready()

	pinHash, err := people.HashPin("1357")
	if err != nil {
		t.Fatal(err)
	}
	var accountID, parentID, childID string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name, pin_hash) VALUES ('https://id.example.test', 'http-access-sub', 'Parent', $1) RETURNING id::text`, pinHash).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, 'Parent', false) RETURNING id::text`, accountID).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, 'Child', true) RETURNING id::text`, accountID).Scan(&childID); err != nil {
		t.Fatal(err)
	}

	makeNative := func(profileID, tag string) (deviceID, bearer string) {
		raw := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{tag[0]}, 32))
		h := sha256.Sum256([]byte(raw))
		if err := pool.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash)
			VALUES ($1::uuid, $2::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', $3) RETURNING id::text`,
			accountID, profileID, h[:]).Scan(&deviceID); err != nil {
			t.Fatal(err)
		}
		return deviceID, raw
	}
	makeWeb := func(profileID, tag string, mgmtUntil *time.Time) (deviceID, cookieVal, pageKey string) {
		cookieVal = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte(tag), 16))
		pageKey = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte(tag+"k"), 12)[:32])
		cookieHash := sha256.Sum256([]byte("web sign-in\x00" + cookieVal))
		keyHash := sha256.Sum256([]byte(pageKey))
		if err := pool.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, page_key_hash, management_until)
			VALUES ($1::uuid, $2::uuid, 'web', 'https://id.example.test', 'jellyscale', $3, $4, $5) RETURNING id::text`,
			accountID, profileID, cookieHash[:], keyHash[:], mgmtUntil).Scan(&deviceID); err != nil {
			t.Fatal(err)
		}
		return deviceID, cookieVal, pageKey
	}

	childDev, childBearer := makeNative(childID, "c")
	_, parentNoMgmtCookie, parentNoMgmtKey := makeWeb(parentID, "pn", nil)
	future := time.Now().UTC().Add(10 * time.Minute)
	_, parentMgmtCookie, parentMgmtKey := makeWeb(parentID, "pm", &future)
	_, childWebCookie, childWebKey := makeWeb(childID, "cw", &future)

	// Seed two films with checked ready versions.
	seedFilm := func(name string, order int64) (titleID, readingID string) {
		titleID = uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, added_order, created)
			VALUES ($1::uuid, 'film', $2, 2025, $3, $4, 'A', $5, $5)`,
			titleID, name, "film|"+collection.Fold(name)+"|2025|", collection.Fold(name), order); err != nil {
			t.Fatal(err)
		}
		tracks, _ := json.Marshal(map[string]any{
			"picture": map[string]any{"codec": "h264", "width": 1280, "height": 720, "hdr": "sdr"},
			"tracks":  []map[string]any{{"kind": "audio", "codec": "aac", "language": "eng", "channels": 2, "default": true}},
		})
		etag := "etag-" + name
		sourceID := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, state, size, content_identity)
			VALUES ($1::uuid, $2::uuid, 'films', $3, $4, $4, $4, 'present', 1000, '')`,
			sourceID, titleID, name+".mp4", etag); err != nil {
			t.Fatal(err)
		}
		readingID = uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO readings (id, kind, media_source_id, state, token, tracks, chapters, length_ms, container, start_ms)
			VALUES ($1::uuid, 'video', $2::uuid, 'read', $3, $4::jsonb, '[]'::jsonb, 60000, 'mp4', 0)`,
			readingID, sourceID, etag, tracks); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE media_sources SET reading_id = $2::uuid WHERE id = $1::uuid`, sourceID, readingID); err != nil {
			t.Fatal(err)
		}
		return titleID, readingID
	}
	filmOne, verOne := seedFilm("Lantern Harbor", 1)
	filmTwo, _ := seedFilm("Cedar Crossing", 2)

	call := func(method, path string, body any, bearer, cookieVal, pageKey string) *httptest.ResponseRecorder {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, "https://media.example.test"+path, r)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if cookieVal != "" {
			req.AddCookie(&http.Cookie{Name: "__Host-jellyscale", Value: cookieVal})
			req.Header.Set("Jellyscale-Page-Key", pageKey)
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			req.Header.Set("Origin", "https://media.example.test")
		}
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		return rec
	}

	readReason := func(rec *httptest.ResponseRecorder) string {
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		s, _ := m["reason"].(string)
		return s
	}

	// Non-leakage: hidden title returns identical 404 title-not-found to missing UUID.
	const missingID = "99999999-9999-4999-8999-999999999999"
	deviceStmt := map[string]any{
		"delivery": []string{"file"},
		"video":    []map[string]any{{"codec": "h264", "maxWidth": 1920, "maxHeight": 1080}},
		"audio":    []map[string]any{{"codec": "aac", "maxChannels": 2}},
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": true},
	}
	for _, tc := range []struct {
		name   string
		method string
		path   func(string) string
		body   func(string) any
	}{
		{"getTitle", http.MethodGet, func(id string) string { return "/api/v1/titles/" + id }, func(string) any { return nil }},
		{"getTitlePlayability", http.MethodPost, func(id string) string { return "/api/v1/titles/" + id + "/playability" }, func(string) any { return map[string]any{"device": deviceStmt} }},
		{"startPlayback", http.MethodPost, func(string) string { return "/api/v1/playbacks" }, func(id string) any { return map[string]any{"titleId": id, "device": deviceStmt} }},
	} {
		hiddenRec := call(tc.method, tc.path(filmOne), tc.body(filmOne), childBearer, "", "")
		missingRec := call(tc.method, tc.path(missingID), tc.body(missingID), childBearer, "", "")
		if hiddenRec.Code != http.StatusNotFound || missingRec.Code != http.StatusNotFound || readReason(hiddenRec) != "title-not-found" || readReason(missingRec) != "title-not-found" {
			t.Fatalf("%s leakage check: hidden=(%d %s) missing=(%d %s)", tc.name, hiddenRec.Code, hiddenRec.Body.String(), missingRec.Code, missingRec.Body.String())
		}
	}

	// Management gates: limited profile -> 403 limited-profile; no fresh OIDC window -> 403 management-required.
	if rec := call(http.MethodGet, "/api/v1/profiles/"+childID+"/approvals/unreviewed", nil, "", childWebCookie, childWebKey); rec.Code != http.StatusForbidden || readReason(rec) != "limited-profile" {
		t.Fatalf("limited unreviewed = %d %s, want 403 limited-profile", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodGet, "/api/v1/profiles/"+childID+"/approvals/unreviewed", nil, "", parentNoMgmtCookie, parentNoMgmtKey); rec.Code != http.StatusForbidden || readReason(rec) != "management-required" {
		t.Fatalf("no mgmt window unreviewed = %d %s, want 403 management-required", rec.Code, rec.Body.String())
	}

	// Parent with fresh management window sees both unreviewed films and multi-select approves both.
	unrevRec := call(http.MethodGet, "/api/v1/profiles/"+childID+"/approvals/unreviewed", nil, "", parentMgmtCookie, parentMgmtKey)
	if unrevRec.Code != http.StatusOK {
		t.Fatalf("unreviewed = %d %s", unrevRec.Code, unrevRec.Body.String())
	}
	var unrevBody struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(unrevRec.Body.Bytes(), &unrevBody); err != nil || len(unrevBody.Entries) != 2 {
		t.Fatalf("unreviewed entries = %+v, err=%v; want 2", unrevBody.Entries, err)
	}
	appRec := call(http.MethodPost, "/api/v1/profiles/"+childID+"/approvals", map[string]any{
		"titleIds": []string{filmOne, filmTwo},
		"decision": "approve",
	}, "", parentMgmtCookie, parentMgmtKey)
	if appRec.Code != http.StatusOK {
		t.Fatalf("setProfileApprovals = %d %s", appRec.Code, appRec.Body.String())
	}

	// Child now sees filmOne in listFilms and can fetch details.
	if rec := call(http.MethodGet, "/api/v1/titles/"+filmOne, nil, childBearer, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("child getTitle(approved) = %d %s", rec.Code, rec.Body.String())
	}

	// Start a live playback row for child on filmOne, then revoke approval and confirm 410 access-changed + OpenLink Ended.
	linkSecret := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x77}, 32))
	linkHash := sha256.Sum256([]byte(linkSecret))
	planBytes, _ := json.Marshal(playback.Plan{Delivery: "file"})
	var playbackID string
	if err := pool.QueryRow(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms)
		VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, 0, 1000, 1000) RETURNING id::text`,
		linkHash[:], childDev, childID, filmOne, verOne, planBytes).Scan(&playbackID); err != nil {
		t.Fatal(err)
	}
	if _, err := playbackSvc.OpenLink(ctx, linkSecret); err != nil {
		t.Fatalf("OpenLink before revoke: %v", err)
	}
	revRec := call(http.MethodPost, "/api/v1/profiles/"+childID+"/approvals/revoke", map[string]any{
		"titleIds": []string{filmOne},
	}, "", parentMgmtCookie, parentMgmtKey)
	if revRec.Code != http.StatusOK {
		t.Fatalf("revokeProfileApprovals = %d %s", revRec.Code, revRec.Body.String())
	}
	repRec := call(http.MethodPost, "/api/v1/playbacks/"+playbackID+"/reports", map[string]any{
		"positionMs": 2000,
		"paused":     false,
	}, childBearer, "", "")
	if repRec.Code != http.StatusGone || readReason(repRec) != "access-changed" {
		t.Fatalf("reportPlayback after revoke = %d %s, want 410 access-changed", repRec.Code, repRec.Body.String())
	}
	if _, err := playbackSvc.OpenLink(ctx, linkSecret); err == nil {
		t.Fatalf("OpenLink after revoke succeeded, want Ended")
	}

	// Single delete of filmTwo approval returns 204 and hides filmTwo.
	delRec := call(http.MethodDelete, "/api/v1/profiles/"+childID+"/approvals/"+filmTwo, nil, "", parentMgmtCookie, parentMgmtKey)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("removeProfileApproval = %d %s, want 204", delRec.Code, delRec.Body.String())
	}
	if rec := call(http.MethodGet, "/api/v1/titles/"+filmTwo, nil, childBearer, "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("child getTitle(filmTwo after delete) = %d, want 404", rec.Code)
	}

	// removeFromContinueWatching answers 204 on both unknown and disallowed UUIDs.
	for _, target := range []string{missingID, filmTwo} {
		if rec := call(http.MethodDelete, "/api/v1/continue-watching/"+target, nil, childBearer, "", ""); rec.Code != http.StatusNoContent {
			t.Fatalf("removeFromContinueWatching(%s) = %d %s, want 204", target, rec.Code, rec.Body.String())
		}
	}

	// Self-heal: deleting approval directly in DB (simulating concurrent startPlayback
	// race or swallowed EndDisallowedForProfile error) still ends reportPlayback with
	// 410 access-changed and never advances places.
	if rec := call(http.MethodPost, "/api/v1/profiles/"+childID+"/approvals", map[string]any{
		"titleIds": []string{filmOne},
		"decision": "approve",
	}, "", parentMgmtCookie, parentMgmtKey); rec.Code != http.StatusOK {
		t.Fatalf("re-approve filmOne = %d %s", rec.Code, rec.Body.String())
	}
	raceSecret := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x88}, 32))
	raceHash := sha256.Sum256([]byte(raceSecret))
	var racePB string
	if err := pool.QueryRow(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms)
		VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, 0, 1000, 1000) RETURNING id::text`,
		raceHash[:], childDev, childID, filmOne, verOne, planBytes).Scan(&racePB); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM profile_title_approvals WHERE profile_id = $1::uuid AND title_id = $2::uuid`, childID, filmOne); err != nil {
		t.Fatal(err)
	}
	raceRep := call(http.MethodPost, "/api/v1/playbacks/"+racePB+"/reports", map[string]any{
		"positionMs": 25000,
		"paused":     false,
	}, childBearer, "", "")
	if raceRep.Code != http.StatusGone || readReason(raceRep) != "access-changed" {
		t.Fatalf("self-heal reportPlayback = %d %s, want 410 access-changed", raceRep.Code, raceRep.Body.String())
	}
	var placesCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM places WHERE profile_id = $1::uuid AND title_id = $2::uuid`, childID, filmOne).Scan(&placesCount); err != nil {
		t.Fatal(err)
	}
	if placesCount != 0 {
		t.Fatalf("revoked playback report advanced places (%d rows), want 0", placesCount)
	}

	// Unreviewed specials season uses the parent show's ID in its poster URL.
	showID := uuid.NewString()
	s0ID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, added_order, created, picture_location, picture_key, picture_version)
		VALUES ($1::uuid, 'show', 'Artwork Show', 2025, 'show|artwork show|2025|', 'artwork show', 'A', 10, 10, 'shows', 'poster.jpg', 'v1')`, showID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, season, created)
		VALUES ($1::uuid, 'season', $2::uuid, 'Specials', 0, 0)`, s0ID, showID); err != nil {
		t.Fatal(err)
	}
	if rec := call(http.MethodPost, "/api/v1/profiles/"+childID+"/approvals", map[string]any{
		"titleIds": []string{showID},
		"decision": "approve",
	}, "", parentMgmtCookie, parentMgmtKey); rec.Code != http.StatusOK {
		t.Fatalf("approve show = %d %s", rec.Code, rec.Body.String())
	}
	specRec := call(http.MethodGet, "/api/v1/profiles/"+childID+"/approvals/unreviewed?kind=season", nil, "", parentMgmtCookie, parentMgmtKey)
	if specRec.Code != http.StatusOK {
		t.Fatalf("unreviewed season = %d %s", specRec.Code, specRec.Body.String())
	}
	var specBody struct {
		Entries []struct {
			TitleID string  `json:"titleId"`
			ShowID  string  `json:"showId"`
			Poster  *string `json:"poster"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(specRec.Body.Bytes(), &specBody); err != nil || len(specBody.Entries) != 1 {
		t.Fatalf("unreviewed season entries = %+v, err=%v", specBody.Entries, err)
	}
	wantPrefix := "/api/stream/v1/pictures/" + showID + "/poster/"
	if specBody.Entries[0].Poster == nil || len(*specBody.Entries[0].Poster) <= len(wantPrefix) || (*specBody.Entries[0].Poster)[:len(wantPrefix)] != wantPrefix {
		t.Fatalf("specials poster = %v, want prefix %q", specBody.Entries[0].Poster, wantPrefix)
	}

	// Unapproved account is refused 403 not-allowed on all 5 approval management endpoints.
	var unappAcc, unappProf string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name, approved) VALUES ('https://id.example.test', 'unapp-http-sub', 'New', false) RETURNING id::text`).Scan(&unappAcc); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, 'Default', false) RETURNING id::text`, unappAcc).Scan(&unappProf); err != nil {
		t.Fatal(err)
	}
	unappCookie := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("ua"), 16))
	unappKey := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("uk"), 16))
	uch := sha256.Sum256([]byte("web sign-in\x00" + unappCookie))
	ukh := sha256.Sum256([]byte(unappKey))
	if _, err := pool.Exec(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, page_key_hash, management_until)
		VALUES ($1::uuid, $2::uuid, 'web', 'https://id.example.test', 'jellyscale', $3, $4, $5)`,
		unappAcc, unappProf, uch[:], ukh[:], future); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/profiles/" + unappProf + "/approvals", nil},
		{http.MethodGet, "/api/v1/profiles/" + unappProf + "/approvals/unreviewed", nil},
		{http.MethodPost, "/api/v1/profiles/" + unappProf + "/approvals", map[string]any{"titleIds": []string{filmOne}, "decision": "approve"}},
		{http.MethodPost, "/api/v1/profiles/" + unappProf + "/approvals/revoke", map[string]any{"titleIds": []string{filmOne}}},
		{http.MethodDelete, "/api/v1/profiles/" + unappProf + "/approvals/" + filmOne, nil},
	} {
		rec := call(tc.method, tc.path, tc.body, "", unappCookie, unappKey)
		if rec.Code != http.StatusForbidden || readReason(rec) != "not-allowed" {
			t.Fatalf("unapproved %s %s = %d %s, want 403 not-allowed", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

//go:build integration

package people_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/testenv/servertest"
)

// A request carrying a web session cookie with a wrong or missing page key must
// never refresh last_used_at; otherwise a service on another port that receives
// only the cookie could keep an idle web sign-in alive past its 14-day limit.
func TestWrongOrMissingPageKeyDoesNotExtendWebIdleTime(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, done := web.signIn(visitor, "idle-guard-viewer", "Chrome")
	deviceID := stringField(t, done.object(t)["device"].(map[string]any), "id")
	sessionHeader := loopbackSessionCookie + "=" + visitor.holds(loopbackSessionCookie)

	// Move last_used_at past the 5-minute write threshold so any premature
	// refresh before the page key compare writes now() to the row.
	setLastUsed(t, web.deploy, deviceID, "10 minutes")
	if storedWithin(t, web.deploy, deviceID, "5 minutes") {
		t.Fatal("setup: last_used_at should be older than 5 minutes before sending requests")
	}

	wrongKeyHeader := visitor.sameOrigin(http.MethodGet, randomToken(t, 32))
	wrongKeyHeader.Set("Cookie", sessionHeader)
	wantNotSignedIn(t, "cookie with wrong page key", webSend(t, appClient, http.MethodGet, web.base+"/api/v1/me", wrongKeyHeader, nil))
	if storedWithin(t, web.deploy, deviceID, "5 minutes") {
		t.Fatal("a request with the session cookie and a wrong page key refreshed last_used_at")
	}

	missingKeyHeader := visitor.sameOrigin(http.MethodGet, "")
	missingKeyHeader.Set("Cookie", sessionHeader)
	wantNotSignedIn(t, "cookie with missing page key", webSend(t, appClient, http.MethodGet, web.base+"/api/v1/me", missingKeyHeader, nil))
	if storedWithin(t, web.deploy, deviceID, "5 minutes") {
		t.Fatal("a request with the session cookie and no page key refreshed last_used_at")
	}

	// Confirm the row's age actually triggers a refresh once both halves match.
	if got := tab.me(); got.status != http.StatusOK {
		t.Fatalf("cookie with matching page key: status %d, want 200: %s", got.status, got.body)
	}
	if !storedWithin(t, web.deploy, deviceID, "5 minutes") {
		t.Fatal("a valid web request past the 5-minute threshold did not refresh last_used_at")
	}
}

// During a rolling upgrade, an older replica's CreateDevice query checks only
// code_hash and challenge (without app <> 'web'). The web: prefix on stored
// web code challenges ensures an older replica can never turn a web code and
// page key into a native bearer credential.
func TestWebCodeChallengePrefixStopsOldReplicaCreateDevice(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	got := web.reach(visitor, "rolling-upgrade-viewer", "/")

	codeHash := sha256.Sum256([]byte(got.code))
	verifierChallenge := got.tab.challenge()

	conn := servertest.Connect(t, web.deploy.db.Name)
	defer conn.Close(context.Background())

	// Exact DELETE an earlier replica's CreateDevice executes (no app <> 'web' filter).
	var app string
	var sealed []byte
	err := conn.QueryRow(context.Background(),
		`DELETE FROM sign_in_codes WHERE code_hash = $1 AND challenge = $2 AND expires_at > now() RETURNING app, refresh_sealed`,
		codeHash[:], verifierChallenge).Scan(&app, &sealed)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an older replica's CreateDevice query matched the web code (app=%q, err=%v): missing web: challenge prefix", app, err)
	}

	// Current replica's createDevice endpoint also refuses the web code and consumes nothing.
	status, body, postErr := postDevice(web.base, got.code, got.tab.key)
	if postErr != nil {
		t.Fatalf("createDevice with web code: %v", postErr)
	}
	if status != http.StatusUnauthorized || body["reason"] != "sign-in-ended" {
		t.Fatalf("createDevice with web code: status %d body %v, want 401 sign-in-ended", status, body)
	}

	if done := got.tab.finish(got.code, "Firefox"); done.status != http.StatusCreated {
		t.Fatalf("finishWebSignIn after old-replica and createDevice attempts: status %d, want 201: %s", done.status, done.body)
	}
}

//go:build integration

package people_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/dbtest"
	"jellyscale/internal/people"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

type protectionEnv struct {
	t             *testing.T
	dbName        string
	pool          *pgxpool.Pool
	issuer        *scriptedIssuer
	base          string
	activePlaying atomic.Bool

	mu            sync.Mutex
	endedDevices  []string
	endedProfiles []string
}

func newProtectionEnv(t *testing.T) *protectionEnv {
	t.Helper()
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	parsedURL, err := url.Parse(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	parsedURL.Path = "/" + database.Name
	pool, err := dbtest.OpenDSN(ctx, parsedURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	issuer := newScriptedIssuer(t)
	env := &protectionEnv{t: t, dbName: database.Name, pool: pool, issuer: issuer}

	var srv *httptest.Server
	deps := &contract.Dependencies{DB: pool}
	handler, err := contract.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	srv = httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	env.base = srv.URL

	peopleSvc, err := people.New(pool, people.Settings{
		Identity: config.Identity{
			Issuer:    issuer.URL,
			ClientID:  "jellyscale",
			Operators: []string{"parent-sub"},
			NameClaim: "name",
		},
		PublicAddress: srv.URL,
		ClientSecret:  "test-secret",
		SealKey:       make([]byte, 32),
		ActivePlayback: func(context.Context, string) (bool, error) {
			return env.activePlaying.Load(), nil
		},
		EndDevicePlaybacks: func(_ context.Context, deviceID, reason string) error {
			env.mu.Lock()
			env.endedDevices = append(env.endedDevices, deviceID+":"+reason)
			env.mu.Unlock()
			return nil
		},
		EndProfilePlaybacks: func(_ context.Context, profileID, reason string) error {
			env.mu.Lock()
			env.endedProfiles = append(env.endedProfiles, profileID+":"+reason)
			env.mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	deps.People = peopleSvc
	deps.PublicAddress = srv.URL
	handler.Ready()
	return env
}

func (env *protectionEnv) resetEndings() {
	env.mu.Lock()
	env.endedDevices = nil
	env.endedProfiles = nil
	env.mu.Unlock()
}

func (env *protectionEnv) takeEndedDevices() []string {
	env.mu.Lock()
	out := append([]string(nil), env.endedDevices...)
	env.endedDevices = nil
	env.mu.Unlock()
	return out
}

func (env *protectionEnv) takeEndedProfiles() []string {
	env.mu.Lock()
	out := append([]string(nil), env.endedProfiles...)
	env.endedProfiles = nil
	env.mu.Unlock()
	return out
}

func (env *protectionEnv) signInWeb(subject string) *webTab {
	env.t.Helper()
	visitor := &webBrowser{t: env.t, base: env.base, client: browser(env.t)}
	tab := visitor.tab()
	_, asked := tab.start("/")
	tag := randomToken(env.t, 12)
	claims := env.issuer.claimsFor(subject, asked.nonce, nil)
	claims["auth_time"] = time.Now().Unix()
	env.issuer.on(tag, env.issuer.grants(tag, claims))
	back := tab.providerReturn(asked, tag)
	if back.status != http.StatusFound {
		env.t.Fatalf("web return: %d %s", back.status, back.body)
	}
	code := fragmentOf(env.t, back.location).Get("code")
	finished := tab.finish(code, "Parent Browser")
	if finished.status != http.StatusCreated {
		env.t.Fatalf("finishWebSignIn: %d %s", finished.status, finished.body)
	}
	return tab
}

func (env *protectionEnv) manageProof(tab *webTab) string {
	env.t.Helper()
	challenge := base64.RawURLEncoding.EncodeToString(func() []byte {
		s := sha256.Sum256([]byte(tab.key))
		return s[:]
	}())
	state := randomToken(env.t, 32)
	query := url.Values{"challenge": {challenge}, "state": {state}, "return": {"/settings"}, "purpose": {"manage"}}.Encode()
	start := tab.startWith(query, tab.navigation())
	if start.status != http.StatusFound {
		env.t.Fatalf("manage webSignIn: %d %s", start.status, start.body)
	}
	asked := parseAuthorize(env.t, start.location)
	tag := randomToken(env.t, 12)
	claims := env.issuer.claimsFor("parent-sub", asked.nonce, nil)
	claims["auth_time"] = time.Now().Unix()
	env.issuer.on(tag, env.issuer.grants(tag, claims))
	back := tab.providerReturn(asked, tag)
	if back.status != http.StatusFound {
		env.t.Fatalf("manage return: %d %s", back.status, back.body)
	}
	proof := fragmentOf(env.t, back.location).Get("proof")
	if proof == "" {
		env.t.Fatalf("missing management proof in %q", back.location)
	}
	return proof
}

func (tab *webTab) json(method, path string, body any) webReply {
	tab.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		tab.t.Fatal(err)
	}
	header := tab.browser.sameOrigin(method, tab.key)
	header.Set("Content-Type", "application/json")
	return webSend(tab.t, tab.browser.client, method, tab.browser.base+path, header, raw)
}

func (env *protectionEnv) openManagement(tab *webTab) webReply {
	env.t.Helper()
	proof := env.manageProof(tab)
	return tab.json(http.MethodPost, "/api/v1/protection/management-session", map[string]any{"proof": proof})
}

func (env *protectionEnv) signInNative(subject, name, app string) string {
	env.t.Helper()
	return signInNamed(env.t, env.issuer.fakeProvider, env.base, subject, name, app)
}

func (env *protectionEnv) deviceID(credential string) string {
	env.t.Helper()
	sum := sha256.Sum256([]byte(credential))
	var id string
	if err := env.pool.QueryRow(context.Background(), `SELECT id::text FROM devices WHERE credential_hash = $1`, sum[:]).Scan(&id); err != nil {
		env.t.Fatalf("lookup device id: %v", err)
	}
	return id
}

func TestProfileProtectionPinGuardLifecycle(t *testing.T) {
	env := newProtectionEnv(t)
	ctx := context.Background()

	// 1. Fresh web sign-in (no PIN yet): gets a 15-minute management period.
	tab := env.signInWeb("parent-sub")
	prot := tab.request(http.MethodGet, "/api/v1/protection")
	if prot.status != http.StatusOK {
		t.Fatalf("getProtection: %d %s", prot.status, prot.body)
	}
	var protObj map[string]any
	if err := json.Unmarshal(prot.body, &protObj); err != nil {
		t.Fatal(err)
	}
	if protObj["pinEnabled"] != false || protObj["pinRequired"] != false || protObj["limited"] != false {
		t.Fatalf("unexpected initial protection status: %s", prot.body)
	}
	guard, _ := protObj["householdGuard"].(string)
	if !strings.Contains(strings.ToLower(guard), "household guard") || !strings.Contains(strings.ToLower(guard), "not authentication") {
		t.Fatalf("householdGuard wording missing: %q", guard)
	}

	// 2. Without a PIN enabled, new profiles start unrestricted; marking one
	// limited keeps it limited without enabling a PIN.
	created := tab.json(http.MethodPost, "/api/v1/profiles", map[string]any{"name": "Kids"})
	if created.status != http.StatusCreated {
		t.Fatalf("createProfile without PIN: %d %s", created.status, created.body)
	}
	var kidsObj map[string]any
	_ = json.Unmarshal(created.body, &kidsObj)
	kidsID := kidsObj["id"].(string)
	if kidsObj["limited"] != false || kidsObj["protected"] != false {
		t.Fatalf("new profile without PIN must start unrestricted: %s", created.body)
	}
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+kidsID+"/limits", map[string]any{"limited": true}); res.status != http.StatusOK {
		t.Fatalf("mark kids limited: %d %s", res.status, res.body)
	}
	var parentID string
	if err := env.pool.QueryRow(ctx, `SELECT id::text FROM profiles WHERE limited = false LIMIT 1`).Scan(&parentID); err != nil {
		t.Fatal(err)
	}

	// 3. Sign in a native phone before enabling PIN (starts on parent profile).
	phone := env.signInNative("parent-sub", "Parent", "android-mobile")
	phoneDeviceID := env.deviceID(phone)

	// Native phone cannot enable PIN (management period is browser-only).
	wantRefusal(t, "native setProtectionPin", send(t, appClient, http.MethodPut, env.base+"/api/v1/protection/pin", bearer(phone), map[string]any{"pin": "4829"}),
		http.StatusForbidden, "management-required", "sign-in-again")

	// Invalid PIN formats refused.
	if res := tab.json(http.MethodPut, "/api/v1/protection/pin", map[string]any{"pin": "12"}); res.status != http.StatusBadRequest || !strings.Contains(string(res.body), "pin-not-valid") {
		t.Fatalf("short PIN: %d %s", res.status, res.body)
	}
	if res := tab.json(http.MethodPut, "/api/v1/protection/pin", map[string]any{"pin": "12ab"}); res.status != http.StatusBadRequest || !strings.Contains(string(res.body), "pin-not-valid") {
		t.Fatalf("alpha PIN: %d %s", res.status, res.body)
	}

	// 4. Enable PIN from fresh web session. Because an eligible limited profile
	// exists, the phone falls back to limited (never stranded on pinRequired)
	// and its live playbacks end.
	if res := tab.json(http.MethodPut, "/api/v1/protection/pin", map[string]any{"pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("setProtectionPin: %d %s", res.status, res.body)
	}
	var storedHash string
	if err := env.pool.QueryRow(ctx, `SELECT pin_hash FROM accounts WHERE subject = 'parent-sub'`).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(storedHash, "$argon2id$") || strings.Contains(storedHash, "4829") {
		t.Fatalf("stored pin_hash invalid: %q", storedHash)
	}

	phoneProt := send(t, appClient, http.MethodGet, env.base+"/api/v1/protection", bearer(phone), nil).object(t)
	if phoneProt["pinEnabled"] != true || phoneProt["limited"] != true || phoneProt["pinRequired"] != false {
		t.Fatalf("phone should fall back to limited profile on initial PIN enable: %v", phoneProt)
	}
	if got := env.takeEndedDevices(); len(got) != 1 || got[0] != phoneDeviceID+":access-changed" {
		t.Fatalf("endedDevices = %v, want [%s:access-changed]", got, phoneDeviceID)
	}

	// With PIN enabled, new profiles start limited.
	pinKids := tab.json(http.MethodPost, "/api/v1/profiles", map[string]any{"name": "Little Ones"})
	if pinKids.status != http.StatusCreated {
		t.Fatalf("createProfile with PIN: %d %s", pinKids.status, pinKids.body)
	}
	var pinKidsObj map[string]any
	_ = json.Unmarshal(pinKids.body, &pinKidsObj)
	if pinKidsObj["limited"] != true || pinKidsObj["protected"] != false {
		t.Fatalf("new profile with PIN enabled must start limited: %s", pinKids.body)
	}

	// Mark phone pin_required on the unrestricted profile to verify the
	// signed-in-device router gate blocks protected endpoints while keeping
	// safe session/profile endpoints open.
	servertest.RunSQL(t, env.dbName, "UPDATE devices SET profile_id = '"+parentID+"', pin_required = true WHERE id = '"+phoneDeviceID+"'")
	for _, blocked := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/titles/00000000-0000-0000-0000-000000000001/match", nil},
		{http.MethodGet, "/api/v1/films", nil},
		{http.MethodGet, "/api/v1/preferences/languages", nil},
		{http.MethodPut, "/api/v1/preferences/languages", map[string]any{"audioMode": "original", "subtitleMode": "off"}},
		{http.MethodGet, "/api/v1/titles/00000000-0000-0000-0000-000000000001/track-picks", nil},
		{http.MethodPut, "/api/v1/titles/00000000-0000-0000-0000-000000000001/track-picks", map[string]any{}},
		{http.MethodGet, "/api/v1/continue-watching", nil},
		{http.MethodGet, "/api/v1/devices", nil},
		{http.MethodPost, "/api/v1/collections", map[string]any{"name": "Blocked"}},
	} {
		wantRefusal(t, blocked.method+" "+blocked.path+" while pinRequired",
			send(t, appClient, blocked.method, env.base+blocked.path, bearer(phone), blocked.body),
			http.StatusForbidden, "pin-required", "enter-pin")
	}
	// Safe session/profile endpoints remain reachable while pinRequired.
	if res := me(t, env.base, phone); res.status != http.StatusOK {
		t.Fatalf("me while pinRequired: %d %s", res.status, res.body)
	}
	if res := send(t, appClient, http.MethodGet, env.base+"/api/v1/profiles", bearer(phone), nil); res.status != http.StatusOK {
		t.Fatalf("listProfiles while pinRequired: %d %s", res.status, res.body)
	}

	// 5. Verify PIN unlocks the phone (still on limited profile until switched).
	if res := send(t, appClient, http.MethodPost, env.base+"/api/v1/protection/pin/verify", bearer(phone), map[string]any{"pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("verifyProtectionPin: %d %s", res.status, res.body)
	}
	// Switching from parent to limited ends disallowed playbacks on phone.
	if res := send(t, appClient, http.MethodPut, env.base+"/api/v1/profiles/selected", bearer(phone), map[string]any{"profileId": parentID, "pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("selectProfile(parent): %d %s", res.status, res.body)
	}
	env.resetEndings()
	if res := selectProfileAt(t, env.base, phone, kidsID); res.status != http.StatusNoContent {
		t.Fatalf("selectProfile(kids): %d %s", res.status, res.body)
	}
	if got := env.takeEndedDevices(); len(got) != 1 || got[0] != phoneDeviceID+":access-changed" {
		t.Fatalf("switching to limited endedDevices = %v, want [%s:access-changed]", got, phoneDeviceID)
	}

	// 6. Power separation: limited profile NEVER carries operator or management powers.
	meLimited := me(t, env.base, phone).object(t)
	if meLimited["isOperator"] != false {
		t.Fatalf("limited profile reported isOperator=true: %v", meLimited)
	}
	wantRefusal(t, "limited operator route", send(t, appClient, http.MethodGet, env.base+"/api/v1/titles/00000000-0000-0000-0000-000000000001/match", bearer(phone), nil),
		http.StatusForbidden, "limited-profile", "switch-profile")
	wantRefusal(t, "limited createProfile", send(t, appClient, http.MethodPost, env.base+"/api/v1/profiles", bearer(phone), map[string]any{"name": "Sneaky"}),
		http.StatusForbidden, "limited-profile", "switch-profile")
	wantRefusal(t, "limited listDevices", send(t, appClient, http.MethodGet, env.base+"/api/v1/devices", bearer(phone), nil),
		http.StatusForbidden, "limited-profile", "switch-profile")

	// 7. New sign-in with PIN enabled lands on limited profile, never protected.
	newPhone := env.signInNative("parent-sub", "Parent", "apple-mobile")
	newPhoneProt := send(t, appClient, http.MethodGet, env.base+"/api/v1/protection", bearer(newPhone), nil).object(t)
	if newPhoneProt["limited"] != true || newPhoneProt["pinRequired"] != false {
		t.Fatalf("new sign-in should land on limited profile without pinRequired: %v", newPhoneProt)
	}

	// 8. Selecting protected profile without PIN fails; bounded rate limit + fresh Web OIDC reset.
	wantRefusal(t, "select protected without pin", selectProfileAt(t, env.base, newPhone, parentID),
		http.StatusForbidden, "pin-required", "enter-pin")
	for range 4 {
		res := send(t, appClient, http.MethodPut, env.base+"/api/v1/profiles/selected", bearer(newPhone), map[string]any{"profileId": parentID, "pin": "0000"})
		wantRefusal(t, "wrong pin attempt", res, http.StatusForbidden, "pin-invalid", "enter-pin")
	}
	locked := send(t, appClient, http.MethodPut, env.base+"/api/v1/profiles/selected", bearer(newPhone), map[string]any{"profileId": parentID, "pin": "4829"})
	wantRefusal(t, "rate limited", locked, http.StatusTooManyRequests, "pin-rate-limited", "retry")

	// Fresh Web OIDC management session resets the lockout immediately.
	if openRes := env.openManagement(tab); openRes.status != http.StatusOK {
		t.Fatalf("openManagementSession: %d %s", openRes.status, openRes.body)
	}
	if res := send(t, appClient, http.MethodPut, env.base+"/api/v1/profiles/selected", bearer(newPhone), map[string]any{"profileId": parentID, "pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("select protected after OIDC reset: %d %s", res.status, res.body)
	}

	// 9. Management window covers multiple edits, then ends on timeout.
	newPhoneID := env.deviceID(newPhone)
	if res := tab.json(http.MethodPut, "/api/v1/devices/"+newPhoneID+"/shared", map[string]any{"shared": true}); res.status != http.StatusOK {
		t.Fatalf("setDeviceShared: %d %s", res.status, res.body)
	}
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+kidsID+"/name", map[string]any{"name": "Children"}); res.status != http.StatusOK {
		t.Fatalf("renameProfile inside window: %d %s", res.status, res.body)
	}
	servertest.RunSQL(t, env.dbName, "UPDATE devices SET management_until = now() - interval '1 second' WHERE app = 'web'")
	if res := tab.json(http.MethodPost, "/api/v1/profiles", map[string]any{"name": "After"}); res.status != http.StatusForbidden || !strings.Contains(string(res.body), "management-required") {
		t.Fatalf("expired management window: %d %s", res.status, res.body)
	}

	// 10. Shared device idle fallback respects active playback exemption.
	servertest.RunSQL(t, env.dbName, "UPDATE devices SET last_active_at = now() - interval '31 minutes' WHERE id = '"+newPhoneID+"'")
	env.activePlaying.Store(true)
	stillProtected := send(t, appClient, http.MethodGet, env.base+"/api/v1/protection", bearer(newPhone), nil).object(t)
	if stillProtected["limited"] != false {
		t.Fatalf("shared device dropped during active playback: %v", stillProtected)
	}
	servertest.RunSQL(t, env.dbName, "UPDATE devices SET last_active_at = now() - interval '31 minutes' WHERE id = '"+newPhoneID+"'")
	env.activePlaying.Store(false)
	env.resetEndings()
	dropped := send(t, appClient, http.MethodGet, env.base+"/api/v1/protection", bearer(newPhone), nil).object(t)
	if dropped["limited"] != true {
		t.Fatalf("shared device failed to drop to limited after idle: %v", dropped)
	}
	if got := env.takeEndedDevices(); len(got) != 1 || got[0] != newPhoneID+":access-changed" {
		t.Fatalf("idle drop endedDevices = %v, want [%s:access-changed]", got, newPhoneID)
	}

	// 11. TV approval defaults to limited when PIN is enabled; protected requires PIN or management.
	tv1 := newTV(t, env.base)
	tv1.start("Family TV")
	wantRefusal(t, "limited profile approving TV", send(t, appClient, http.MethodPost, env.base+"/api/v1/tv-approvals/"+tv1.code, bearer(newPhone), map[string]any{}),
		http.StatusForbidden, "limited-profile", "switch-profile")
	if res := send(t, appClient, http.MethodPut, env.base+"/api/v1/profiles/selected", bearer(phone), map[string]any{"profileId": parentID, "pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("unlock phone back to parent: %d %s", res.status, res.body)
	}
	if res := send(t, appClient, http.MethodPost, env.base+"/api/v1/tv-approvals/"+tv1.code, bearer(phone), map[string]any{}); res.status != http.StatusNoContent {
		t.Fatalf("phone approving TV with default limited profile: %d %s", res.status, res.body)
	}
	tv1Cred := tv1.signedIn("tv1")
	tv1Prot := send(t, appClient, http.MethodGet, env.base+"/api/v1/protection", bearer(tv1Cred), nil).object(t)
	if tv1Prot["limited"] != true {
		t.Fatalf("approved TV should default to limited profile when PIN enabled: %v", tv1Prot)
	}

	tv2 := newTV(t, env.base)
	tv2.start("Bedroom TV")
	wantRefusal(t, "tv protected without pin", send(t, appClient, http.MethodPost, env.base+"/api/v1/tv-approvals/"+tv2.code, bearer(phone), map[string]any{"profileId": parentID}),
		http.StatusForbidden, "pin-required", "enter-pin")
	if res := send(t, appClient, http.MethodPost, env.base+"/api/v1/tv-approvals/"+tv2.code, bearer(phone), map[string]any{"profileId": parentID, "pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("tv protected with pin: %d %s", res.status, res.body)
	}
	tv2Cred := tv2.signedIn("tv2")
	tv2Prot := send(t, appClient, http.MethodGet, env.base+"/api/v1/protection", bearer(tv2Cred), nil).object(t)
	if tv2Prot["limited"] != false || tv2Prot["pinRequired"] != false {
		t.Fatalf("tv2 approved with PIN should be unlocked on parent: %v", tv2Prot)
	}

	// 12. Last unrestricted profile cannot be removed or limited; removing an
	// extra unrestricted profile falling back to limited ends its playbacks.
	if openRes := env.openManagement(tab); openRes.status != http.StatusOK {
		t.Fatalf("reopen management: %d %s", openRes.status, openRes.body)
	}
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+parentID+"/limits", map[string]any{"limited": true}); res.status != http.StatusForbidden || !strings.Contains(string(res.body), "not-allowed") {
		t.Fatalf("limiting last unrestricted profile: %d %s, want 403 not-allowed", res.status, res.body)
	}
	if res := tab.request(http.MethodDelete, "/api/v1/profiles/"+parentID); res.status != http.StatusForbidden || !strings.Contains(string(res.body), "not-allowed") {
		t.Fatalf("removing last unrestricted profile: %d %s, want 403 not-allowed", res.status, res.body)
	}
	createdSecond := tab.json(http.MethodPost, "/api/v1/profiles", map[string]any{"name": "Second Parent"})
	var secondObj map[string]any
	_ = json.Unmarshal(createdSecond.body, &secondObj)
	secondParent := secondObj["id"].(string)
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+secondParent+"/limits", map[string]any{"limited": false}); res.status != http.StatusOK {
		t.Fatalf("promote second parent: %d %s", res.status, res.body)
	}
	// Move phone onto secondParent, then remove secondParent so phone falls back
	// to kids (limited) and its live playbacks are ended.
	if res := send(t, appClient, http.MethodPut, env.base+"/api/v1/profiles/selected", bearer(phone), map[string]any{"profileId": secondParent, "pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("select second parent: %d %s", res.status, res.body)
	}
	env.resetEndings()
	if res := tab.request(http.MethodDelete, "/api/v1/profiles/"+secondParent); res.status != http.StatusNoContent {
		t.Fatalf("remove second parent: %d %s", res.status, res.body)
	}
	if got := env.takeEndedDevices(); len(got) != 1 || got[0] != phoneDeviceID+":access-changed" {
		t.Fatalf("removing unrestricted profile endedDevices = %v, want [%s:access-changed]", got, phoneDeviceID)
	}
	// Rotating the PIN also locks other unlocked devices on protected profiles.
	if res := send(t, appClient, http.MethodPut, env.base+"/api/v1/profiles/selected", bearer(phone), map[string]any{"profileId": parentID, "pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("unlock phone on parent before rotation: %d %s", res.status, res.body)
	}
	env.resetEndings()
	if res := tab.json(http.MethodPut, "/api/v1/protection/pin", map[string]any{"pin": "9137"}); res.status != http.StatusNoContent {
		t.Fatalf("rotate PIN: %d %s", res.status, res.body)
	}
	phoneAfterRotate := send(t, appClient, http.MethodGet, env.base+"/api/v1/protection", bearer(phone), nil).object(t)
	if phoneAfterRotate["pinRequired"] != true {
		t.Fatalf("phone should be pinRequired after PIN rotation: %v", phoneAfterRotate)
	}
	tv2DeviceID := env.deviceID(tv2Cred)
	if got := env.takeEndedDevices(); len(got) != 2 {
		t.Fatalf("PIN rotation endedDevices = %v, want both %s and %s ended", got, phoneDeviceID, tv2DeviceID)
	} else {
		wantPhone, wantTV2 := phoneDeviceID+":access-changed", tv2DeviceID+":access-changed"
		if (got[0] != wantPhone || got[1] != wantTV2) && (got[0] != wantTV2 || got[1] != wantPhone) {
			t.Fatalf("PIN rotation endedDevices = %v, want {%s, %s}", got, wantPhone, wantTV2)
		}
	}
	if res := send(t, appClient, http.MethodPost, env.base+"/api/v1/protection/pin/verify", bearer(phone), map[string]any{"pin": "9137"}); res.status != http.StatusNoContent {
		t.Fatalf("verify rotated PIN: %d %s", res.status, res.body)
	}
	// Tightening an unrestricted profile to limited ends its live playbacks,
	// whereas repeating limited=true or saving an already-limited profile does not.
	createdThird := tab.json(http.MethodPost, "/api/v1/profiles", map[string]any{"name": "Third Parent"})
	var thirdObj map[string]any
	_ = json.Unmarshal(createdThird.body, &thirdObj)
	thirdParent := thirdObj["id"].(string)
	env.resetEndings()
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+thirdParent+"/limits", map[string]any{"limited": true}); res.status != http.StatusOK {
		t.Fatalf("save already-limited profile: %d %s", res.status, res.body)
	}
	if got := env.takeEndedProfiles(); len(got) != 0 {
		t.Fatalf("saving already-limited profile ended playbacks: %v", got)
	}
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+thirdParent+"/limits", map[string]any{"limited": false}); res.status != http.StatusOK {
		t.Fatalf("promote third parent: %d %s", res.status, res.body)
	}
	env.resetEndings()
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+thirdParent+"/limits", map[string]any{"limited": true}); res.status != http.StatusOK {
		t.Fatalf("tighten third parent to limited: %d %s", res.status, res.body)
	}
	if got := env.takeEndedProfiles(); len(got) != 1 || got[0] != thirdParent+":access-changed" {
		t.Fatalf("endedProfiles = %v, want [%s:access-changed]", got, thirdParent)
	}
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+thirdParent+"/limits", map[string]any{"limited": true}); res.status != http.StatusOK {
		t.Fatalf("repeat limited=true: %d %s", res.status, res.body)
	}
	if got := env.takeEndedProfiles(); len(got) != 0 {
		t.Fatalf("repeating limited=true ended playbacks: %v", got)
	}

	// 13. Profile switch ends browser management period.
	if res := tab.json(http.MethodPut, "/api/v1/profiles/selected", map[string]any{"profileId": kidsID}); res.status != http.StatusNoContent {
		t.Fatalf("tab switch to kids: %d %s", res.status, res.body)
	}
	var tabProt map[string]any
	_ = json.Unmarshal(tab.request(http.MethodGet, "/api/v1/protection").body, &tabProt)
	if _, hasMgmt := tabProt["managementUntil"]; hasMgmt {
		t.Fatalf("managementUntil persisted after profile switch: %v", tabProt)
	}

	// 14. Forgotten-PIN recovery: fresh manage proof removes PIN even while on a limited profile.
	recoverProof := env.manageProof(tab)
	if res := tab.json(http.MethodDelete, "/api/v1/protection/pin", map[string]any{"proof": recoverProof}); res.status != http.StatusNoContent {
		t.Fatalf("removeProtectionPin with fresh proof: %d %s", res.status, res.body)
	}
	var afterRemove map[string]any
	_ = json.Unmarshal(tab.request(http.MethodGet, "/api/v1/protection").body, &afterRemove)
	if afterRemove["pinEnabled"] != false {
		t.Fatalf("PIN still enabled after recovery removal: %v", afterRemove)
	}
	// Even without a PIN enabled, the last unrestricted profile cannot be limited.
	if res := tab.json(http.MethodPut, "/api/v1/profiles/selected", map[string]any{"profileId": parentID}); res.status != http.StatusNoContent {
		t.Fatalf("switch tab back to parent without PIN: %d %s", res.status, res.body)
	}
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+parentID+"/limits", map[string]any{"limited": true}); res.status != http.StatusForbidden || !strings.Contains(string(res.body), "not-allowed") {
		t.Fatalf("limiting last unrestricted profile without PIN: %d %s, want 403 not-allowed", res.status, res.body)
	}
}

func TestInitialPinEnableWithoutLimitedProfileMarksDevicesPinRequired(t *testing.T) {
	env := newProtectionEnv(t)
	tab := env.signInWeb("parent-sub")
	phone := env.signInNative("parent-sub", "Parent", "android-mobile")
	phoneDeviceID := env.deviceID(phone)

	if res := tab.json(http.MethodPut, "/api/v1/protection/pin", map[string]any{"pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("setProtectionPin: %d %s", res.status, res.body)
	}
	phoneProt := send(t, appClient, http.MethodGet, env.base+"/api/v1/protection", bearer(phone), nil).object(t)
	if phoneProt["pinEnabled"] != true || phoneProt["pinRequired"] != true || phoneProt["limited"] != false {
		t.Fatalf("phone without eligible limited profile should be pinRequired: %v", phoneProt)
	}
	if got := env.takeEndedDevices(); len(got) != 1 || got[0] != phoneDeviceID+":access-changed" {
		t.Fatalf("endedDevices = %v, want [%s:access-changed]", got, phoneDeviceID)
	}
}

func TestNonSharedActivitySkippedAndPassivePollingDoesNotPostponeIdle(t *testing.T) {
	env := newProtectionEnv(t)
	ctx := context.Background()
	tab := env.signInWeb("parent-sub")
	kids := tab.json(http.MethodPost, "/api/v1/profiles", map[string]any{"name": "Kids"})
	var kidsObj map[string]any
	_ = json.Unmarshal(kids.body, &kidsObj)
	kidsID := kidsObj["id"].(string)
	if res := tab.json(http.MethodPut, "/api/v1/profiles/"+kidsID+"/limits", map[string]any{"limited": true}); res.status != http.StatusOK {
		t.Fatalf("mark kids limited: %d %s", res.status, res.body)
	}
	if res := tab.json(http.MethodPut, "/api/v1/protection/pin", map[string]any{"pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("setProtectionPin: %d %s", res.status, res.body)
	}

	phone := env.signInNative("parent-sub", "Parent", "android-mobile")
	phoneID := env.deviceID(phone)
	var parentID string
	if err := env.pool.QueryRow(ctx, `SELECT id::text FROM profiles WHERE limited = false LIMIT 1`).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	if res := send(t, appClient, http.MethodPut, env.base+"/api/v1/profiles/selected", bearer(phone), map[string]any{"profileId": parentID, "pin": "4829"}); res.status != http.StatusNoContent {
		t.Fatalf("select parent: %d %s", res.status, res.body)
	}

	// Non-shared device with stale last_active_at performs no activity write on active requests.
	stale := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	if _, err := env.pool.Exec(ctx, `UPDATE devices SET last_active_at = $2 WHERE id = $1::uuid`, phoneID, stale); err != nil {
		t.Fatal(err)
	}
	if res := send(t, appClient, http.MethodGet, env.base+"/api/v1/films", bearer(phone), nil); res.status != http.StatusOK {
		t.Fatalf("listFilms non-shared: %d %s", res.status, res.body)
	}
	var afterNonShared time.Time
	if err := env.pool.QueryRow(ctx, `SELECT last_active_at FROM devices WHERE id = $1::uuid`, phoneID).Scan(&afterNonShared); err != nil {
		t.Fatal(err)
	}
	if !afterNonShared.Equal(stale) {
		t.Fatalf("non-shared device updated last_active_at from %v to %v", stale, afterNonShared)
	}

	// Shared device: passive polling endpoints must not advance last_active_at.
	if res := tab.json(http.MethodPut, "/api/v1/devices/"+phoneID+"/shared", map[string]any{"shared": true}); res.status != http.StatusOK {
		t.Fatalf("mark shared: %d %s", res.status, res.body)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE devices SET last_active_at = $2 WHERE id = $1::uuid`, phoneID, stale); err != nil {
		t.Fatal(err)
	}
	for _, passive := range []string{"/api/v1/me", "/api/v1/protection", "/api/v1/profiles", "/api/v1/devices"} {
		if res := send(t, appClient, http.MethodGet, env.base+passive, bearer(phone), nil); res.status != http.StatusOK {
			t.Fatalf("passive %s: %d %s", passive, res.status, res.body)
		}
	}
	var afterPassive time.Time
	if err := env.pool.QueryRow(ctx, `SELECT last_active_at FROM devices WHERE id = $1::uuid`, phoneID).Scan(&afterPassive); err != nil {
		t.Fatal(err)
	}
	if !afterPassive.Equal(stale) {
		t.Fatalf("passive polling advanced last_active_at from %v to %v", stale, afterPassive)
	}

	// Active request on shared stale device advances last_active_at.
	if res := send(t, appClient, http.MethodGet, env.base+"/api/v1/films", bearer(phone), nil); res.status != http.StatusOK {
		t.Fatalf("listFilms shared: %d %s", res.status, res.body)
	}
	var afterActive time.Time
	if err := env.pool.QueryRow(ctx, `SELECT last_active_at FROM devices WHERE id = $1::uuid`, phoneID).Scan(&afterActive); err != nil {
		t.Fatal(err)
	}
	if !afterActive.After(stale) {
		t.Fatalf("active request on shared device did not advance last_active_at (still %v)", afterActive)
	}
}

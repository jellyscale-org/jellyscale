//go:build integration

package people_test

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/testenv/pocketid"
)

// A device's credential is read from the Authorization header only, and a
// device answers with the provider down: the server sends the provider nothing
// while it answers the device's requests.
func TestDeviceAnswersOnlyTheHeaderCredentialAndNeedsNoProvider(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	inLink := send(t, appClient, http.MethodGet, base+"/api/v1/me?credential="+url.QueryEscape(credential), nil, nil)
	inCookie := send(t, appClient, http.MethodGet, base+"/api/v1/me", map[string]string{"Cookie": "credential=" + credential}, nil)
	for label, answer := range map[string]reply{"a link": inLink, "a cookie": inCookie} {
		if answer.status != http.StatusUnauthorized || !strings.Contains(string(answer.body), `"not-signed-in"`) {
			t.Fatalf("the credential in %s: status %d, want 401 not-signed-in: %s", label, answer.status, answer.body)
		}
	}
	proxy := deploy.provider.Proxy()
	before := len(proxy.Requests())
	proxy.Down(true)
	defer proxy.Down(false)
	for range 3 {
		if got := me(t, base, credential); got.status != http.StatusOK {
			t.Fatalf("the header credential with the provider down: status %d, want 200: %s", got.status, got.body)
		}
	}
	if sent := len(proxy.Requests()) - before; sent != 0 {
		t.Fatalf("the server sent the provider %d requests for three device requests", sent)
	}
}

// Ending a device, by its own sign-out or by the operator turning its account
// off, ends it at once on every replica. A turned-off account is refused a new
// sign-in, and turning it back on signs nobody in.
func TestSignOutAndAccountOffEndDevicesAtOnceOnEveryReplica(t *testing.T) {
	deploy := newDeployment(t)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	rows := []struct {
		name  string
		end   func(t *testing.T, deploy *deployment, base, credential, subject string)
		after func(t *testing.T, deploy *deployment, base, credential, subject string)
	}{
		{name: "viewer-signed-out", end: endBySignOut},
		{name: "viewer-turned-off", end: endByAccountOff, after: signInAfterAccountOff},
	}
	for _, row := range rows {
		subject := deploy.viewer(row.name)
		credential, _ := signIn(t, base1, deploy.provider.Person(subject))
		if got := me(t, base2, credential); got.status != http.StatusOK {
			t.Fatalf("%s: before the device ends, the other replica: status %d, want 200: %s", row.name, got.status, got.body)
		}
		row.end(t, deploy, base1, credential, subject)
		for _, base := range []string{base1, base2} {
			if got := me(t, base, credential); got.status != http.StatusUnauthorized {
				t.Fatalf("%s: after the device ended, %s: status %d, want 401: %s", row.name, base, got.status, got.body)
			}
		}
		if row.after != nil {
			row.after(t, deploy, base1, credential, subject)
		}
	}
}

// endBySignOut is the device's own sign-out.
func endBySignOut(t *testing.T, _ *deployment, base, credential, _ string) {
	t.Helper()
	out := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(credential), nil)
	if out.status != http.StatusNoContent {
		t.Fatalf("sign-out: status %d, want 204: %s", out.status, out.body)
	}
}

// endByAccountOff is the operator turning the device's account off.
func endByAccountOff(t *testing.T, deploy *deployment, _, _, subject string) {
	t.Helper()
	if out, code := deploy.operate("account", "off", "--account", deploy.accountOf(subject)["id"]); code != 0 {
		t.Fatalf("account off exited %d:\n%s", code, out)
	}
}

// signInAfterAccountOff checks that a turned-off account is refused a new
// sign-in, and that turning it on signs nobody in.
func signInAfterAccountOff(t *testing.T, deploy *deployment, base, credential, subject string) {
	t.Helper()
	ph := newPhone(t, base)
	start := ph.open()
	landing := deploy.provider.Person(subject).Authorize(t, start.location, allScopes)
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	if reason := queryParam(t, back.location, "reason"); reason != "account-off" {
		t.Fatalf("a sign-in to a turned-off account: reason %q, want account-off: %s", reason, back.location)
	}
	if out, code := deploy.operate("account", "on", "--account", deploy.accountOf(subject)["id"]); code != 0 {
		t.Fatalf("account on exited %d:\n%s", code, out)
	}
	if got := me(t, base, credential); got.status != http.StatusUnauthorized {
		t.Fatalf("turning the account on signed the ended device in again: status %d: %s", got.status, got.body)
	}
}

// signInKeepingSecrets signs a phone in and returns the values a check looks
// for in the database: the credential, the sign-in's code and its verifier.
func signInKeepingSecrets(t *testing.T, base string, person *pocketid.Person) (credential, code, verifier string) {
	t.Helper()
	ph := newPhone(t, base)
	start := ph.open()
	landing := person.Authorize(t, start.location, allScopes)
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	code = queryParam(t, back.location, "code")
	created := ph.exchange(code)
	if created.status != http.StatusCreated {
		t.Fatalf("the app's device request: status %d, want 201: %s", created.status, created.body)
	}
	return stringField(t, created.object(t), "credential"), code, ph.verifier
}

// needles are the forms a secret can take in a stored value: as written, in hex
// (either case) and in base64; and for a base64url secret, also its decoded bytes,
// raw and in hex.
func needles(secret string) [][]byte {
	raw := []byte(secret)
	forms := [][]byte{
		raw,
		[]byte(hex.EncodeToString(raw)),
		[]byte(strings.ToUpper(hex.EncodeToString(raw))),
		[]byte(base64.StdEncoding.EncodeToString(raw)),
		[]byte(base64.RawURLEncoding.EncodeToString(raw)),
		[]byte(base64.RawStdEncoding.EncodeToString(raw)),
	}
	if decoded, err := base64.RawURLEncoding.DecodeString(secret); err == nil && len(decoded) > 0 {
		forms = append(forms, decoded, []byte(hex.EncodeToString(decoded)), []byte(strings.ToUpper(hex.EncodeToString(decoded))))
	}
	return forms
}

// What the server keeps holds no secret in any form, and nothing it keeps signs
// anyone in: a stored device value, a stored code, a stored provider token, and
// a username with a password all fail. The provider's refresh token is the one
// the provider issued, read at the proxy.
func TestStoredRowsHoldNoSecretAndSignNobodyIn(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	credential, code, verifier := signInKeepingSecrets(t, base, person)
	refreshes := deploy.provider.Proxy().RefreshTokens()
	if len(refreshes) == 0 {
		t.Fatalf("the provider issued no refresh token to the sign-in")
	}
	// A sign-in left at its return keeps its code until the app uses it.
	ph := newPhone(t, base)
	start := ph.open()
	landing := person.Authorize(t, start.location, allScopes)
	pending := queryParam(t, send(t, ph.browser, http.MethodGet, landing.Address, nil, nil).location, "code")
	secrets := []string{credential, code, verifier, pending, ph.verifier, refreshes[0], deploy.secret}

	for _, table := range deploy.tableNames() {
		for _, value := range deploy.storedValues(table) {
			for _, secret := range secrets {
				for _, form := range needles(secret) {
					if bytes.Contains(value, form) {
						t.Fatalf("table %s holds a secret, in the form %q", table, form)
					}
				}
			}
		}
	}

	if got := me(t, base, deploy.row("select credential_hash::text from devices limit 1")); got.status == http.StatusOK {
		t.Fatalf("the stored device value signed a device in: %s", got.body)
	}
	if stored := ph.exchange(deploy.row("select code_hash::text from sign_in_codes limit 1")); stored.status == http.StatusCreated {
		t.Fatalf("the stored code value exchanged for a credential: %s", stored.body)
	}
	sealed := deploy.row("select refresh_sealed::text from provider_grants limit 1")
	if status, body := deploy.provider.Refresh(deploy.client, deploy.secret, sealed); status == http.StatusOK {
		t.Fatalf("the stored provider token refreshed at the provider: %s", body)
	}
	password := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil,
		map[string]string{"username": "viewer-a", "password": "anything"})
	if password.status == http.StatusCreated {
		t.Fatalf("a username and password made a device: %s", password.body)
	}
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("the real device after the attempts: status %d: %s", got.status, got.body)
	}
}

// The provider hears only the server's sign-in and refresh requests: each one is
// to an endpoint the discovery document names, and device requests reach it not at all.
func TestProviderHearsOnlySignInAndRefreshRequests(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	proxy := deploy.provider.Proxy()
	before := len(proxy.Requests())
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	me(t, base, credential)
	me(t, base, credential)

	allowed := []string{"/.well-known/openid-configuration"}
	discovery := deploy.provider.Discovery(t)
	for _, key := range []string{"token_endpoint", "userinfo_endpoint", "jwks_uri"} {
		if address, ok := discovery[key].(string); ok {
			allowed = append(allowed, mustPath(t, address))
		}
	}
	sent := proxy.Requests()[before:]
	if len(sent) == 0 {
		t.Fatalf("the server sent the provider nothing during a sign-in")
	}
	for _, request := range sent {
		if !slices.Contains(allowed, request.Path) {
			t.Fatalf("the server sent the provider %s %s; it may send only sign-in and refresh requests (%v)", request.Method, request.Path, allowed)
		}
	}
}

// mustPath is the path of an absolute address.
func mustPath(t *testing.T, address string) string {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Path
}

// tableNames are the tables of the deployment's database.
func (deploy *deployment) tableNames() []string {
	deploy.t.Helper()
	return deploy.texts("select table_name::text from information_schema.tables where table_schema = 'public' and table_type = 'BASE TABLE'")
}

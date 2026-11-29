//go:build integration

package people_test

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// A device's credential is read from the Authorization header only: in a link
// or a cookie it signs nobody in.
func TestCredentialTravelsOnlyInTheAuthorizationHeader(t *testing.T) {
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
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("the credential in the header: status %d, want 200: %s", got.status, got.body)
	}
}

// A signed-in device keeps working while the provider is down, and the server
// sends the provider nothing while it answers the device's requests.
func TestSignedInDeviceAnswersWithoutTheProvider(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	proxy := deploy.provider.Proxy()
	before := len(proxy.Requests())
	proxy.Down(true)
	defer proxy.Down(false)
	for range 3 {
		if got := me(t, base, credential); got.status != http.StatusOK {
			t.Fatalf("the device with the provider down: status %d, want 200: %s", got.status, got.body)
		}
	}
	if sent := len(proxy.Requests()) - before; sent != 0 {
		t.Fatalf("the server sent the provider %d requests for three device requests", sent)
	}
}

// Sign-out ends the device at once on every replica.
func TestSignOutEndsTheDeviceOnEveryReplica(t *testing.T) {
	deploy := newDeployment(t)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	credential, _ := signIn(t, base1, deploy.provider.Person(deploy.viewer("viewer-a")))
	if got := me(t, base2, credential); got.status != http.StatusOK {
		t.Fatalf("before sign-out, the other replica: status %d, want 200: %s", got.status, got.body)
	}
	out := send(t, appClient, http.MethodPost, base1+"/api/v1/sign-out", bearer(credential), nil)
	if out.status != http.StatusNoContent {
		t.Fatalf("sign-out: status %d, want 204: %s", out.status, out.body)
	}
	for _, base := range []string{base1, base2} {
		if got := me(t, base, credential); got.status != http.StatusUnauthorized {
			t.Fatalf("after sign-out, %s: status %d, want 401: %s", base, got.status, got.body)
		}
	}
}

// An operator turns an account off: its devices end on every replica, a new
// sign-in is refused, and turning it back on signs nobody in.
func TestAccountOffEndsItsDevicesAndStaysOff(t *testing.T) {
	deploy := newDeployment(t)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	subject := deploy.viewer("viewer-a")
	person := deploy.provider.Person(subject)
	credential, _ := signIn(t, base1, person)
	accountID := deploy.accountID(subject)

	if out, code := deploy.operate("account", "off", "--account", accountID); code != 0 {
		t.Fatalf("account off exited %d:\n%s", code, out)
	}
	for _, base := range []string{base1, base2} {
		if got := me(t, base, credential); got.status != http.StatusUnauthorized {
			t.Fatalf("after account off, %s: status %d, want 401: %s", base, got.status, got.body)
		}
	}
	ph := newPhone(t, base1)
	start := ph.open()
	landing := person.Authorize(t, start.location, allScopes)
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	if reason := queryParam(t, back.location, "reason"); reason != "account-off" {
		t.Fatalf("a sign-in to a turned-off account: reason %q, want account-off: %s", reason, back.location)
	}
	if out, code := deploy.operate("account", "on", "--account", accountID); code != 0 {
		t.Fatalf("account on exited %d:\n%s", code, out)
	}
	if got := me(t, base1, credential); got.status != http.StatusUnauthorized {
		t.Fatalf("turning the account on signed the device in again: status %d: %s", got.status, got.body)
	}
}

// What the server keeps can't sign anyone in: a stored device value, a stored
// sign-in code, a stored provider token, and a password all fail.
func TestStoredValuesCannotSignAnyoneIn(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	credential, _ := signIn(t, base, deploy.provider.Person(subject))

	storedDevice := deploy.row("select credential_hash::text from devices limit 1")
	if got := me(t, base, storedDevice); got.status != http.StatusUnauthorized {
		t.Fatalf("the stored device value as a credential: status %d, want 401: %s", got.status, got.body)
	}

	ph := newPhone(t, base)
	start := ph.open()
	landing := deploy.provider.Person(subject).Authorize(t, start.location, allScopes)
	send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	storedCode := deploy.row("select code_hash::text from sign_in_codes limit 1")
	if got := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil, map[string]string{"code": storedCode, "verifier": ph.verifier}); got.status == http.StatusCreated {
		t.Fatalf("the stored code value exchanged for a credential: %s", got.body)
	}

	sealed := deploy.row("select refresh_sealed::text from provider_grants limit 1")
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {sealed}}
	request, err := http.NewRequest(http.MethodPost, deploy.provider.Issuer+"/api/oidc/token", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.SetBasicAuth(deploy.clientID(), deploy.secret)
	response, err := appClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusOK {
		t.Fatalf("the stored provider token refreshed at the provider")
	}

	password := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil, map[string]string{"username": "viewer-a", "password": "anything"})
	if password.status == http.StatusCreated {
		t.Fatalf("a username and password made a device: %s", password.body)
	}
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("the real device after the attempts: status %d: %s", got.status, got.body)
	}
}

// The provider hears only the server's sign-in and refresh requests: nothing
// the server sends it names a device, a film or a viewing.
func TestProviderHearsOnlySignInAndRefreshRequests(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	before := len(deploy.provider.Proxy().Requests())
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	me(t, base, credential)
	me(t, base, credential)

	discovery := deploy.provider.Discovery(t)
	allowed := []string{"/.well-known/openid-configuration"}
	for _, key := range []string{"token_endpoint", "userinfo_endpoint", "jwks_uri"} {
		if address, ok := discovery[key].(string); ok {
			allowed = append(allowed, mustPath(t, address))
		}
	}
	sent := deploy.provider.Proxy().Requests()[before:]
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

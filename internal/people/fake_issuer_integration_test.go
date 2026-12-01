//go:build integration

package people_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// fakeClientID is the client the fake deployments sign in as: the default the shared settings give.
const fakeClientID = "jellyscale"

// fakeKeyID names the key the fake publishes and signs with.
const fakeKeyID = "fake-key"

// fakeProvider is an issuer that serves what a sign-in reads: its discovery
// document, its keys, and its token endpoint. A check queues each token answer
// before the request that gets it, and signs the answer's ID token with a key
// the check chooses. Only these checks use it: PocketID gives none of these
// answers, so its checks reach them only here.
type fakeProvider struct {
	t             *testing.T
	URL           string
	key           *rsa.PrivateKey
	mu            sync.Mutex
	queued        []fakeTokenAnswer
	calls         int
	presented     []string // the refresh tokens the server presented, in order
	newestRefresh string
	refuseOlder   bool
}

type fakeTokenAnswer struct {
	body         []byte
	refreshToken string
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	provider := &fakeProvider{t: t, key: key}
	server := httptest.NewServer(provider)
	t.Cleanup(server.Close)
	provider.URL = server.URL
	return provider
}

// ServeHTTP implements http.Handler.
func (provider *fakeProvider) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	switch request.URL.Path {
	case "/.well-known/openid-configuration":
		writeJSON(writer, provider.discovery())
	case "/jwks":
		writeJSON(writer, provider.keys())
	case "/token":
		provider.answerToken(writer, request)
	default:
		http.NotFound(writer, request)
	}
}

func writeJSON(writer http.ResponseWriter, value any) {
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(value)
}

func (provider *fakeProvider) discovery() map[string]any {
	return map[string]any{
		"issuer":                                provider.URL,
		"authorization_endpoint":                provider.URL + "/authorize",
		"token_endpoint":                        provider.URL + "/token",
		"jwks_uri":                              provider.URL + "/jwks",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
	}
}

func (provider *fakeProvider) keys() map[string]any {
	return map[string]any{"keys": []map[string]any{{
		"kty": "RSA", "use": "sig", "alg": "RS256", "kid": fakeKeyID,
		"n": base64.RawURLEncoding.EncodeToString(provider.key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(provider.key.E)).Bytes()),
	}}}
}

// answerToken gives the next queued answer. A token request with none queued is
// a failure of the check's own setup, and answers 500.
func (provider *fakeProvider) answerToken(writer http.ResponseWriter, request *http.Request) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.calls++
	_ = request.ParseForm()
	if refresh := request.PostForm.Get("refresh_token"); refresh != "" {
		provider.presented = append(provider.presented, refresh)
		if provider.refuseOlder && refresh != provider.newestRefresh {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
	}
	if len(provider.queued) == 0 {
		http.Error(writer, "no token answer is queued for this request", http.StatusInternalServerError)
		return
	}
	answer := provider.queued[0]
	provider.queued = provider.queued[1:]
	provider.newestRefresh = answer.refreshToken
	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(answer.body)
}

// tokenCalls is how many token requests the server has sent the fake.
func (provider *fakeProvider) tokenCalls() int {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return provider.calls
}

// queue makes the next token request get a token answer named name: its access
// token is "access-" and its refresh token "refresh-" followed by the name, and its
// ID token carries claims, signed with signer.
func (provider *fakeProvider) queue(name string, claims map[string]any, signer *rsa.PrivateKey) {
	provider.t.Helper()
	answer, err := json.Marshal(map[string]any{
		"access_token":  "access-" + name,
		"token_type":    "Bearer",
		"expires_in":    300,
		"refresh_token": "refresh-" + name,
		"scope":         "openid profile email offline_access groups",
		"id_token":      signedToken(provider.t, signer, claims),
	})
	if err != nil {
		provider.t.Fatal(err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.queued = append(provider.queued, fakeTokenAnswer{body: answer, refreshToken: "refresh-" + name})
}

// refuseOlderRefreshTokens makes the provider reject every refresh token but the
// newest one it has issued, as when every older sign-in has passed its lifetime.
func (provider *fakeProvider) refuseOlderRefreshTokens() {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.refuseOlder = true
}

// presentedRefreshTokens are the refresh tokens the server has presented, in order.
func (provider *fakeProvider) presentedRefreshTokens() []string {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return slices.Clone(provider.presented)
}

// signedToken is a compact JWT with these claims, signed RS256 with key.
func signedToken(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	header := encodeSegment(t, map[string]any{"alg": "RS256", "typ": "JWT", "kid": fakeKeyID})
	payload := encodeSegment(t, claims)
	digest := sha256.Sum256([]byte(header + "." + payload))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func encodeSegment(t *testing.T, value map[string]any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(data)
}

// idClaims are the claims a right provider gives an ID token for a sign-in.
// nonce is left out of the claims when empty, as a refresh's token leaves it out.
func idClaims(issuer, subject, nonce string, expires time.Time) map[string]any {
	claims := map[string]any{
		"iss": issuer, "aud": fakeClientID, "sub": subject,
		"iat": time.Now().Unix(), "exp": expires.Unix(), "email": subject + "@example.test",
	}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	return claims
}

// newFakeDeployment is a server that signs in through the fake provider. It
// starts without PocketID, so these checks start in seconds.
func newFakeDeployment(t *testing.T, provider *fakeProvider) *deployment {
	t.Helper()
	db := servertest.NewDatabase(t)
	listen := fmt.Sprintf("127.0.0.1:%d", servertest.ClosedPort(t))
	deploy := &deployment{t: t, db: db, env: servertest.Env(db.Password), publicAddress: "http://" + listen, members: map[string][]string{}}
	deploy.lines = servertest.Settings(t, db, listen)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "publicAddress", deploy.publicAddress)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "identity.issuer", provider.URL)
	deploy.config = servertest.ConfigFile(t, deploy.lines)
	return deploy
}

// signIn runs one app sign-in through the fake provider and returns its credential.
func (provider *fakeProvider) signIn(t *testing.T, base, subject, app string) string {
	t.Helper()
	ph := newPhone(t, base)
	start := ph.openAs(app)
	if start.status != http.StatusFound {
		t.Fatalf("starting a fake sign-in for %s: status %d, want a redirect to the provider: %s", app, start.status, start.body)
	}
	nonce := queryParam(t, start.location, "nonce")
	state := queryParam(t, start.location, "state")
	provider.queue(subject+"-"+app, idClaims(provider.URL, subject, nonce, time.Now().Add(5*time.Minute)), provider.key)
	back := send(t, ph.browser, http.MethodGet,
		base+"/api/v1/sign-in/return?code=fake-code&state="+url.QueryEscape(state), nil, nil)
	created := ph.exchange(queryParam(t, back.location, "code"))
	if created.status != http.StatusCreated {
		t.Fatalf("the fake sign-in's device request for %s: status %d, want 201: %s", app, created.status, created.body)
	}
	return stringField(t, created.object(t), "credential")
}

// A provider that sends a refused person back to the server, rather than
// keeping them on its own page, gets the app's words: no access, and whoever
// runs the server can give it.
func TestProviderThatRedirectsARefusalSaysNoAccess(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	ph := newPhone(t, base)
	start := ph.open()
	if start.status != http.StatusFound {
		t.Fatalf("starting the sign-in: status %d, want a redirect to the provider: %s", start.status, start.body)
	}
	state := queryParam(t, start.location, "state")
	back := send(t, ph.browser, http.MethodGet,
		deploy.publicAddress+"/api/v1/sign-in/return?error=access_denied&state="+url.QueryEscape(state), nil, nil)
	if reason := queryParam(t, back.location, "reason"); reason != "no-access" {
		t.Fatalf("the refusal's reason is %q, want no-access: %s", reason, back.location)
	}
	if action := queryParam(t, back.location, "action"); action != "ask-operator" {
		t.Fatalf("the refusal's action is %q, want ask-operator", action)
	}
}

// The server signs a person in only on an ID token that the provider's key
// signed for this sign-in: a right token is let in, and each forged, foreign,
// unbound or stale one is refused, with no code and no account. The reason is
// named where the design names one.
func TestIDTokenChecksRefuseForgedAndStaleTokens(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const subject = "fake-subject-1"
	rows := []struct {
		name    string
		mutate  func(claims map[string]any)
		signer  *rsa.PrivateKey // nil signs with the provider's key
		refused bool
		reason  string // the refusal the design names, or empty for any refusal
	}{
		{name: "a right token signs in"},
		{name: "a token signed by another key", signer: otherKey, refused: true},
		{name: "a token from another issuer", refused: true, reason: "provider-refused",
			mutate: func(claims map[string]any) { claims["iss"] = provider.URL + "/other" }},
		{name: "a token for another client", refused: true, reason: "provider-refused",
			mutate: func(claims map[string]any) { claims["aud"] = "someone-else" }},
		{name: "a token for another sign-in", refused: true,
			mutate: func(claims map[string]any) { claims["nonce"] = "someone-elses-nonce" }},
		{name: "an expired token", refused: true,
			mutate: func(claims map[string]any) { claims["exp"] = time.Now().Add(-time.Hour).Unix() }},
	}
	for _, row := range rows {
		ph := newPhone(t, base)
		start := ph.open()
		nonce := queryParam(t, start.location, "nonce")
		state := queryParam(t, start.location, "state")
		claims := idClaims(provider.URL, subject, nonce, time.Now().Add(5*time.Minute))
		if row.mutate != nil {
			row.mutate(claims)
		}
		signer := provider.key
		if row.signer != nil {
			signer = row.signer
		}
		provider.queue(row.name, claims, signer)
		back := send(t, ph.browser, http.MethodGet,
			deploy.publicAddress+"/api/v1/sign-in/return?code=fake-code&state="+url.QueryEscape(state), nil, nil)
		if !row.refused {
			created := ph.exchange(queryParam(t, back.location, "code"))
			if created.status != http.StatusCreated {
				t.Fatalf("%s: the device request: status %d, want 201: %s", row.name, created.status, created.body)
			}
			continue
		}
		if strings.Contains(back.location, "code=") {
			t.Fatalf("%s: the browser was sent a code: %s", row.name, back.location)
		}
		reason := queryParam(t, back.location, "reason")
		if row.reason != "" && reason != row.reason {
			t.Fatalf("%s: the refusal's reason is %q, want %q: %s", row.name, reason, row.reason, back.location)
		}
	}
	if !deploy.hasAccount(subject) {
		t.Fatalf("the right token made no account for %s", subject)
	}
}

// A provider whose refresh answer names another person does not move the
// account or end the devices: the server keeps the first person's account.
func TestSubjectChangedOnRefreshKeepsTheAccount(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	const subject, other = "fake-subject-1", "fake-subject-2"
	ph := newPhone(t, base)
	start := ph.open()
	nonce := queryParam(t, start.location, "nonce")
	state := queryParam(t, start.location, "state")
	// The sign-in names its groups: a claim that is present, even empty, is known
	// to the server. Without it the server can't tell who is an operator, so it makes the grant due at once and
	// the server's first check, which can run at any time, renews it before the
	// answer below is queued or after this check has made it due itself.
	firstClaims := idClaims(provider.URL, subject, nonce, time.Now().Add(5*time.Minute))
	firstClaims["groups"] = []string{}
	provider.queue("first", firstClaims, provider.key)
	back := send(t, ph.browser, http.MethodGet,
		deploy.publicAddress+"/api/v1/sign-in/return?code=fake-code&state="+url.QueryEscape(state), nil, nil)
	created := ph.exchange(queryParam(t, back.location, "code"))
	if created.status != http.StatusCreated {
		t.Fatalf("the device request: status %d, want 201: %s", created.status, created.body)
	}
	credential := stringField(t, created.object(t), "credential")

	otherClaims := idClaims(provider.URL, other, "", time.Now().Add(5*time.Minute))
	otherClaims["groups"] = []string{"operators"}
	provider.queue("other-person", otherClaims, provider.key)
	deploy.makeChecksDue()
	waitFor(t, "the periodic check to reach the provider", func() bool {
		return provider.tokenCalls() >= 2 && deploy.checksSettled()
	})
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("after a refresh for another person: status %d, want 200: %s", got.status, got.body)
	}
	if got := me(t, base, credential).object(t)["isOperator"]; got != false {
		t.Fatalf("after a refresh that names the operators group for another person, isOperator is %v, want false", got)
	}
	if presented := provider.presentedRefreshTokens(); !slices.Equal(presented, []string{"refresh-first"}) {
		t.Fatalf("the server presented refresh tokens %v, want the one it was given: [refresh-first]", presented)
	}
	if !deploy.hasAccount(subject) || deploy.hasAccount(other) {
		t.Fatalf("after a refresh for another person, the operator's list is:\n%s", deploy.listedAccounts())
	}
}

// Only a phone's app value starts a sign-in: the TV's is refused, and the
// design names no other value that starts one.
func TestSignInStartsOnlyForPhoneAppValues(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	for _, app := range []string{"android-mobile", "apple-mobile"} {
		if start := newPhone(t, base).openAs(app); start.status != http.StatusFound {
			t.Fatalf("starting a sign-in for %s: status %d, want a redirect to the provider: %s", app, start.status, start.body)
		}
	}
	tv := newPhone(t, base).openAs("android-tv")
	if tv.status != http.StatusBadRequest || tv.object(t)["reason"] != "invalid-request" {
		t.Fatalf("starting a sign-in for the TV app: status %d, want 400 invalid-request: %s", tv.status, tv.body)
	}
}

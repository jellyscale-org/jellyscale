//go:build integration

package people_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/people"
	"jellyscale/internal/testenv/servertest"
)

// returnAddress is where both phone apps are returned to.
const returnAddress = "cloud.jellyscale.octave:/sign-in"

// appStateWithEveryMark holds each unreserved mark, which a return must not change.
var appStateWithEveryMark = strings.Repeat("aB3.-_~", 7)

// assertReturned checks a redirect back to the app: the published address, the
// state the app sent, and each value wanted.
func assertReturned(t *testing.T, label string, answer reply, appState string, want map[string]string) url.Values {
	t.Helper()
	address, query, _ := strings.Cut(answer.location, "?")
	if answer.status != http.StatusFound || address != returnAddress {
		t.Fatalf("%s: status %d to %q, want a redirect to %s: %s", label, answer.status, answer.location, returnAddress, answer.body)
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		t.Fatalf("%s: %q: %v", label, query, err)
	}
	if got := values["state"]; len(got) != 1 || got[0] != appState {
		t.Fatalf("%s: the state returned is %q, want %q", label, got, appState)
	}
	for name, value := range want {
		if values.Get(name) != value {
			t.Fatalf("%s: %s is %q, want %q: %s", label, name, values.Get(name), value, answer.location)
		}
	}
	return values
}

// finishAtFake completes at the fake provider the sign-in that start began, as
// the person allowing it does.
func finishAtFake(t *testing.T, deploy *deployment, provider *fakeProvider, ph *phone, start reply) reply {
	t.Helper()
	provider.queue("returned", idClaims(provider.URL, "fake-subject", queryParam(t, start.location, "nonce"), time.Now().Add(5*time.Minute)), provider.key)
	return send(t, ph.browser, http.MethodGet,
		deploy.publicAddress+"/api/v1/sign-in/return?code=fake-code&state="+url.QueryEscape(queryParam(t, start.location, "state")), nil, nil)
}

func phoneWithState(t *testing.T, base, appState string) *phone {
	t.Helper()
	ph := newPhone(t, base)
	ph.appState = appState
	return ph
}

// Every redirect back to the app, a success and each kind of refusal, carries
// the state the app sent, unchanged. The provider is never sent it.
func TestEveryReturnCarriesTheAppsState(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()

	ph := phoneWithState(t, base, appStateWithEveryMark)
	start := ph.open()
	asked, err := url.Parse(start.location)
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range asked.Query() {
		if strings.Contains(strings.Join(values, " "), appStateWithEveryMark) {
			t.Fatalf("the provider is sent the app's state, in %s", name)
		}
	}
	done := assertReturned(t, "a success", finishAtFake(t, deploy, provider, ph, start), appStateWithEveryMark, nil)
	if done.Get("code") == "" {
		t.Fatalf("a successful return carries no code: %v", done)
	}

	refused := phoneWithState(t, base, appStateWithEveryMark)
	start = refused.open()
	answer := send(t, refused.browser, http.MethodGet,
		deploy.publicAddress+"/api/v1/sign-in/return?error=access_denied&state="+url.QueryEscape(queryParam(t, start.location, "state")), nil, nil)
	assertReturned(t, "a provider refusal", answer, appStateWithEveryMark, map[string]string{"reason": "no-access", "action": "ask-operator"})

	late := phoneWithState(t, base, appStateWithEveryMark)
	start = late.open()
	answer = send(t, appClient, http.MethodGet,
		deploy.publicAddress+"/api/v1/sign-in/return?code=fake-code&state="+url.QueryEscape(queryParam(t, start.location, "state")),
		map[string]string{"Cookie": deploy.expiredCookie(late)}, nil)
	assertReturned(t, "an expired sign-in", answer, appStateWithEveryMark, map[string]string{"reason": "sign-in-ended", "action": "sign-in"})

	down := newFakeDeployment(t, provider)
	down.lines = servertest.WithSetting(t, down.lines, "identity.issuer", fmt.Sprintf("http://127.0.0.1:%d", servertest.ClosedPort(t)))
	down.config = servertest.ConfigFile(t, down.lines)
	downBase, _ := down.serve()
	assertReturned(t, "a provider that is down", phoneWithState(t, downBase, appStateWithEveryMark).open(),
		appStateWithEveryMark, map[string]string{"reason": "provider-unavailable", "action": "retry"})
}

// expiredCookie is the pending sign-in a phone's browser holds, run out.
func (deploy *deployment) expiredCookie(ph *phone) string {
	deploy.t.Helper()
	address, err := url.Parse(deploy.publicAddress + "/api/v1/sign-in/return")
	if err != nil {
		deploy.t.Fatal(err)
	}
	cookies := ph.browser.Jar.Cookies(address)
	if len(cookies) != 1 {
		deploy.t.Fatalf("the browser holds %d cookies, want the pending sign-in", len(cookies))
	}
	return cookies[0].Name + "=" + deploy.expired(cookies[0].Value)
}

// expired is a sealed pending sign-in, run out.
func (deploy *deployment) expired(sealed string) string {
	deploy.t.Helper()
	var key []byte
	for _, entry := range deploy.env {
		if encoded, found := strings.CutPrefix(entry, "JELLYSCALE_IDENTITY_SEAL_KEY="); found {
			decoded, err := base64.RawURLEncoding.DecodeString(encoded)
			if err != nil {
				deploy.t.Fatal(err)
			}
			key = decoded
		}
	}
	sealer, err := people.New(nil, people.Settings{SealKey: key})
	if err != nil {
		deploy.t.Fatal(err)
	}
	expired, err := sealer.Expired(sealed)
	if err != nil {
		deploy.t.Fatal(err)
	}
	return expired
}

// Two sign-ins each get their own state back.
func TestEachSignInGetsItsOwnStateBack(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	first, second := newPhone(t, base), newPhone(t, base)
	firstStart, secondStart := first.open(), second.open()
	assertReturned(t, "the second sign-in", finishAtFake(t, deploy, provider, second, secondStart), second.appState, nil)
	assertReturned(t, "the first sign-in", finishAtFake(t, deploy, provider, first, firstStart), first.appState, nil)
}

// A request that reached another host is sent once to the public address with
// the app's state, which the return then carries.
func TestStateSurvivesTheRedirectToThePublicAddress(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	ph := phoneWithState(t, base, appStateWithEveryMark)
	request, err := http.NewRequest(http.MethodGet, base+"/api/v1/sign-in?app=android-mobile&challenge="+ph.challenge()+"&state="+url.QueryEscape(ph.appState), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = "another-name.example.test"
	response, err := ph.browser.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	moved := response.Header.Get("Location")
	if !strings.HasPrefix(moved, deploy.publicAddress+"/api/v1/sign-in?") || queryParam(t, moved, "state") != ph.appState {
		t.Fatalf("sent to %q, want the public address with the app's state", moved)
	}
	start := send(t, ph.browser, http.MethodGet, moved, nil, nil)
	assertReturned(t, "after the redirect", finishAtFake(t, deploy, provider, ph, start), ph.appState, nil)
}

// A sign-in without one well-formed state is refused where it is: no redirect,
// nothing echoed and no cookie.
func TestSignInNeedsOneWellFormedState(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	ph := newPhone(t, base)
	signInAddress := base + "/api/v1/sign-in?app=android-mobile&challenge=" + ph.challenge()
	good := strings.Repeat("a", 43)
	rows := map[string]string{
		"no state":            "",
		"42 characters":       "&state=" + strings.Repeat("a", 42),
		"129 characters":      "&state=" + strings.Repeat("a", 129),
		"a character outside": "&state=" + url.QueryEscape(strings.Repeat("a", 43)+"!"),
		"a state given twice": "&state=" + good + "&state=" + good,
		"twice, in capitals":  "&state=" + good + "&STATE=" + good,
	}
	for name, query := range rows {
		response, err := appClient.Get(signInAddress + query)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		var refusal struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(body, &refusal); err != nil || response.StatusCode != http.StatusBadRequest || refusal.Reason != "invalid-request" {
			t.Errorf("%s: status %d, want 400 invalid-request: %s", name, response.StatusCode, body)
		}
		if response.Header.Get("Location") != "" || len(response.Cookies()) != 0 {
			t.Errorf("%s: redirected to %q with %d cookies, want neither", name, response.Header.Get("Location"), len(response.Cookies()))
		}
	}
	for _, length := range []int{43, 128} {
		if got := send(t, appClient, http.MethodGet, signInAddress+"&state="+strings.Repeat("a", length), nil, nil); got.status != http.StatusFound {
			t.Errorf("a state of %d characters: status %d, want a redirect: %s", length, got.status, got.body)
		}
	}
}

// The earlier app values start nothing, nor does a TV's.
func TestEarlierAndTVAppValuesStartNothing(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	for _, app := range []string{"android-phone", "apple", "android-tv"} {
		if got := newPhone(t, base).openAs(app); got.status != http.StatusBadRequest || got.object(t)["reason"] != "invalid-request" {
			t.Errorf("starting a sign-in for %s: status %d, want 400 invalid-request: %s", app, got.status, got.body)
		}
	}
}

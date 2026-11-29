//go:build integration

package people_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

// A failed sign-in says why and names no one: an unknown code and a real code
// with the wrong verifier get the same answer, and a return with no pending
// sign-in gets the plain-text line.
func TestFailedSignInNamesNothingAboutAnyoneElse(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	ph := newPhone(t, base)
	start := ph.open()
	landing := deploy.provider.Person(deploy.viewer("viewer-a")).Authorize(t, start.location, allScopes)
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	code := queryParam(t, back.location, "code")

	unknown := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil,
		map[string]string{"code": randomToken(t, 32), "verifier": ph.verifier})
	wrong := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil,
		map[string]string{"code": code, "verifier": randomToken(t, 32)})
	for label, answer := range map[string]reply{"an unknown code": unknown, "a wrong verifier": wrong} {
		if answer.status != http.StatusUnauthorized || answer.object(t)["reason"] != "sign-in-ended" {
			t.Fatalf("%s: status %d, want 401 sign-in-ended: %s", label, answer.status, answer.body)
		}
	}
	if !bytes.Equal(unknown.body, wrong.body) {
		t.Fatalf("the two failures answer differently: %s and %s", unknown.body, wrong.body)
	}

	stranger := send(t, appClient, http.MethodGet, landing.Address, nil, nil)
	const line = "This sign-in has ended. Go back to Octave and start again."
	if stranger.status != http.StatusBadRequest || strings.TrimSpace(string(stranger.body)) != line {
		t.Fatalf("a return with no pending sign-in: status %d, body %q", stranger.status, stranger.body)
	}
}

// Sign-ins nobody finishes store nothing lasting and lock no one out: a real
// person still signs in after many of them.
func TestUnfinishedSignInsLockNobodyOut(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	before := deploy.listedAccounts()
	for range 30 {
		if start := newPhone(t, base).open(); start.status != http.StatusFound {
			t.Fatalf("starting a sign-in: status %d: %s", start.status, start.body)
		}
	}
	for range 30 {
		got := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil,
			map[string]string{"code": randomToken(t, 32), "verifier": randomToken(t, 32)})
		if got.status != http.StatusUnauthorized {
			t.Fatalf("a made-up code: status %d, want 401: %s", got.status, got.body)
		}
	}
	if after := deploy.listedAccounts(); after != before {
		t.Fatalf("unfinished sign-ins changed the operator's list:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	credential, _ := signIn(t, base, deploy.provider.Person(subject))
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("the real person after the attempts: status %d: %s", got.status, got.body)
	}
}

// Another site's browser can't finish a sign-in it did not start, and a wrong
// verifier deletes nothing: the browser and verifier that started it still finish.
func TestOtherSiteCannotFinishAStartedSignIn(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	ph := newPhone(t, base)
	start := ph.open()
	landing := deploy.provider.Person(deploy.viewer("viewer-a")).Authorize(t, start.location, allScopes)

	other := send(t, appClient, http.MethodGet, landing.Address, nil, nil)
	if other.status != http.StatusBadRequest || other.location != "" {
		t.Fatalf("another site's browser: status %d, location %q; want a plain-text refusal", other.status, other.location)
	}
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	code := queryParam(t, back.location, "code")
	wrong := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil,
		map[string]string{"code": code, "verifier": randomToken(t, 32)})
	if wrong.status != http.StatusUnauthorized {
		t.Fatalf("a wrong verifier: status %d, want 401: %s", wrong.status, wrong.body)
	}
	if created := ph.exchange(code); created.status != http.StatusCreated {
		t.Fatalf("the right verifier after a wrong one: status %d, want 201: %s", created.status, created.body)
	}
}

// A sign-in a posing app begins, which the person allows, is a second device
// the operator can sign out with the account's other devices.
func TestPosingSignInShowsAsANewDeviceTheOperatorCanEnd(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	person := deploy.provider.Person(subject)
	first, _ := signIn(t, base, person)
	second, _ := signIn(t, base, person)
	if got := me(t, base, second); got.status != http.StatusOK {
		t.Fatalf("the second device: status %d, want 200: %s", got.status, got.body)
	}
	if out, code := deploy.operate("account", "sign-out", "--account", deploy.accountID(subject)); code != 0 {
		t.Fatalf("account sign-out exited %d:\n%s", code, out)
	}
	for _, credential := range []string{first, second} {
		if got := me(t, base, credential); got.status != http.StatusUnauthorized {
			t.Fatalf("after the operator signed the account out: status %d, want 401: %s", got.status, got.body)
		}
	}
	again, _ := signIn(t, base, person)
	if got := me(t, base, again); got.status != http.StatusOK {
		t.Fatalf("after the operator signed the account out, the person signing in again: status %d: %s", got.status, got.body)
	}
}

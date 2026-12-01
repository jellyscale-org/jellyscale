//go:build integration

package people_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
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

// Another site's browser can't finish a sign-in it did not start, an answer with
// a changed state ends nothing on the browser that began the sign-in, and a wrong
// verifier deletes nothing: the browser and verifier that started it still finish.
func TestOtherSiteCannotFinishAStartedSignIn(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	ph := newPhone(t, base)
	start := ph.open()
	landing := deploy.provider.Person(subject).Authorize(t, start.location, allScopes)

	other := send(t, appClient, http.MethodGet, landing.Address, nil, nil)
	if other.status != http.StatusBadRequest || other.location != "" {
		t.Fatalf("another site's browser: status %d, location %q; want a plain-text refusal", other.status, other.location)
	}

	alteredPhone := newPhone(t, base)
	alteredStart := alteredPhone.open()
	alteredLanding := deploy.provider.Person(subject).Authorize(t, alteredStart.location, allScopes)
	altered := send(t, alteredPhone.browser, http.MethodGet, withQuery(t, alteredLanding.Address, "state", "changed-state-value-0001"), nil, nil)
	const ended = "This sign-in has ended. Go back to Octave and start again."
	if altered.status != http.StatusBadRequest || altered.location != "" || strings.TrimSpace(string(altered.body)) != ended {
		t.Fatalf("a changed state: status %d, location %q, body %q; want 400, no redirect and %q",
			altered.status, altered.location, altered.body, ended)
	}
	unaltered := send(t, alteredPhone.browser, http.MethodGet, alteredLanding.Address, nil, nil)
	if made := alteredPhone.exchange(queryParam(t, unaltered.location, "code")); made.status != http.StatusCreated {
		t.Fatalf("the real answer after a changed state: status %d, want 201: %s", made.status, made.body)
	}
	alteredReal := send(t, alteredPhone.browser, http.MethodGet, alteredLanding.Address, nil, nil)
	_ = queryParam(t, alteredReal.location, "code")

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

// A sign-in a posing app begins, which the person allows, is a second device. The
// operator signs the account out, which ends both devices and their provider grants.
// The person signs in again and signs that device out, and each time the grants
// reach zero.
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
	if deploy.grants() == 0 {
		t.Fatalf("the sign-ins kept no provider grant")
	}
	if out, code := deploy.operate("account", "sign-out", "--account", deploy.accountOf(subject)["id"], "--all"); code != 0 {
		t.Fatalf("account sign-out exited %d:\n%s", code, out)
	}
	for _, credential := range []string{first, second} {
		if got := me(t, base, credential); got.status != http.StatusUnauthorized {
			t.Fatalf("after the operator signed the account out: status %d, want 401: %s", got.status, got.body)
		}
	}
	waitFor(t, "the provider grants to reach zero after the operator's sign-out", func() bool {
		return deploy.grants() == 0
	})

	again, _ := signIn(t, base, person)
	if got := me(t, base, again); got.status != http.StatusOK {
		t.Fatalf("after the operator signed the account out, signing in again: status %d: %s", got.status, got.body)
	}
	if got := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(again), nil); got.status != http.StatusNoContent {
		t.Fatalf("the device's own sign-out: status %d, want 204: %s", got.status, got.body)
	}
	waitFor(t, "the provider grants to reach zero after the last device signed out", func() bool {
		return deploy.grants() == 0
	})
}

// A sign-in code makes at most one device, and none once it has expired or the
// operator has stopped the account. Each refusal makes no device and names no secret.
func TestCodeGivesAtMostOneDeviceAndOnlyWhileTheAccountMayUseIt(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	rows := []struct {
		name   string
		stop   func(t *testing.T, deploy *deployment, ph *phone, code, subject string)
		want   int
		reason string
	}{
		{"used twice", func(t *testing.T, _ *deployment, ph *phone, code, _ string) {
			if first := ph.exchange(code); first.status != http.StatusCreated {
				t.Fatalf("the first use of the code: status %d, want 201: %s", first.status, first.body)
			}
		}, http.StatusUnauthorized, "sign-in-ended"},
		{"expired", func(t *testing.T, deploy *deployment, _ *phone, _, _ string) {
			servertest.RunSQL(t, deploy.db.Name, "update sign_in_codes set expires_at = now() - interval '1 second'")
		}, http.StatusUnauthorized, "sign-in-ended"},
		{"account turned off", func(t *testing.T, deploy *deployment, _ *phone, _, subject string) {
			if out, code := deploy.operate("account", "off", "--account", deploy.accountOf(subject)["id"]); code != 0 {
				t.Fatalf("account off exited %d:\n%s", code, out)
			}
		}, http.StatusUnauthorized, "sign-in-ended"},
		{"account signed out", func(t *testing.T, deploy *deployment, _ *phone, _, subject string) {
			if out, code := deploy.operate("account", "sign-out", "--account", deploy.accountOf(subject)["id"], "--all"); code != 0 {
				t.Fatalf("account sign-out exited %d:\n%s", code, out)
			}
		}, http.StatusUnauthorized, "sign-in-ended"},
	}
	for index, row := range rows {
		subject := deploy.viewer(fmt.Sprintf("viewer-%d", index))
		ph, code := codeFor(t, base, deploy, subject)
		row.stop(t, deploy, ph, code, subject)
		got := ph.exchange(code)
		if got.status != row.want || got.object(t)["reason"] != row.reason || strings.Contains(string(got.body), "credential") {
			t.Fatalf("%s: the exchange: status %d, want %d with reason %s and no credential: %s",
				row.name, got.status, row.want, row.reason, got.body)
		}
	}
}

// codeFor runs a phone's sign-in as far as the server's return. It returns the
// phone and the code the return gave, not yet exchanged.
func codeFor(t *testing.T, base string, deploy *deployment, subject string) (*phone, string) {
	t.Helper()
	ph := newPhone(t, base)
	start := ph.open()
	landing := deploy.provider.Person(subject).Authorize(t, start.location, allScopes)
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	return ph, queryParam(t, back.location, "code")
}

// withQuery is the address with one query parameter set to value.
func withQuery(t *testing.T, address, key, value string) string {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set(key, value)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

//go:build integration

package people_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// grants is how many provider grants the database holds.
func (deploy *deployment) grants() int {
	return deploy.count("select count(*)::text from provider_grants")
}

// assertSignedIn fails the check unless each credential still answers as signed in.
func assertSignedIn(t *testing.T, base, label string, credentials ...string) {
	t.Helper()
	for _, credential := range credentials {
		if got := me(t, base, credential); got.status != http.StatusOK {
			t.Fatalf("%s: a signed-in device: status %d, want 200: %s", label, got.status, got.body)
		}
	}
}

// A person removed from the provider's group, and one shut out there, lose their
// devices at the next periodic check, with nothing done in jellyscale.
func TestRemovedPersonLosesAccessAtTheNextCheck(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	removed, shutOut := deploy.viewer("viewer-a"), deploy.viewer("viewer-b")
	removedCredential, _ := signIn(t, base, deploy.provider.Person(removed))
	shutOutCredential, _ := signIn(t, base, deploy.provider.Person(shutOut))
	deploy.leave(deploy.viewers, removed)
	deploy.provider.UpdateUser(shutOut, "viewer-b", "viewer-b@example.test", true)
	deploy.makeChecksDue()
	waitFor(t, "the removed person's device to end", func() bool {
		return me(t, base, removedCredential).status == http.StatusUnauthorized
	})
	waitFor(t, "the shut-out person's device to end", func() bool {
		return me(t, base, shutOutCredential).status == http.StatusUnauthorized
	})
}

// failing reports whether the operator's check column says the last check failed.
func failing(check string) bool {
	return strings.HasPrefix(check, "failing since")
}

// checkOf is the operator's check column for a person's provider subject.
func (deploy *deployment) checkOf(subject string) string {
	deploy.t.Helper()
	return deploy.accountOf(subject)["check"]
}

// A failing provider is never taken as a removal. A connection cut once is asked
// again and the check ends well. A 502, a 503, an invalid_client answer, and a
// provider down for the whole check each leave every device signed in, and the
// check says it failed. An invalid_grant on the newest grant drops only that
// grant: the account's other grant still checks out and the devices stay signed in.
func TestFailingProviderIsNeverTakenAsRemoval(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	person := deploy.provider.Person(subject)
	first, _ := signIn(t, base, person)
	second, _ := signIn(t, base, person)
	proxy := deploy.provider.Proxy()

	cutFrom := proxy.RefreshCount()
	proxy.CutNextToken()
	deploy.makeChecksDue()
	waitFor(t, "the cut renewal to be asked again and the check to end well", func() bool {
		return proxy.RefreshCount() >= cutFrom+2 && deploy.checksSettled() && deploy.checkOf(subject) == "ok"
	})
	assertSignedIn(t, base, "the connection is cut", first, second)

	rows := []struct {
		name string
		arm  func()
	}{
		{"the provider answers 502", func() { proxy.AnswerEveryToken(http.StatusBadGateway) }},
		{"the provider answers 503", func() { proxy.AnswerEveryToken(http.StatusServiceUnavailable) }},
		{"the provider answers invalid_client", func() {
			proxy.AnswerNextToken(http.StatusBadRequest, `{"error":"invalid_client"}`)
		}},
		{"the provider is down for the whole check", func() { proxy.Down(true) }},
	}
	for _, row := range rows {
		refreshes := proxy.RefreshCount()
		row.arm()
		deploy.makeChecksDue()
		waitFor(t, row.name, func() bool {
			return proxy.RefreshCount() > refreshes && deploy.checksSettled() && failing(deploy.checkOf(subject))
		})
		assertSignedIn(t, base, row.name, first, second)
		proxy.Down(false)
		proxy.AnswerEveryToken(0)
	}

	if deploy.grants() != 2 {
		t.Fatalf("the two sign-ins kept %d provider grants, want 2", deploy.grants())
	}
	proxy.AnswerNextToken(http.StatusBadRequest, `{"error":"invalid_grant"}`)
	deploy.makeChecksDue()
	waitFor(t, "the revoked grant to be dropped and the other grant checked", func() bool {
		return deploy.grants() == 1 && deploy.checksSettled() && deploy.checkOf(subject) == "ok"
	})
	assertSignedIn(t, base, "after a revoked grant", first, second)
}

// The periodic check keeps a person signed in from one check to the next. The
// provider accepts a rotated refresh token again for a minute, so the second
// check must present the token the first check was given, not the one it rotated.
func TestPeriodicChecksKeepThePersonSignedIn(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	credential, _ := signIn(t, base, deploy.provider.Person(subject))
	proxy := deploy.provider.Proxy()

	deploy.makeChecksDue()
	waitFor(t, "the first periodic check", func() bool {
		return proxy.RefreshCount() == 1 && deploy.checksSettled()
	})
	assertSignedIn(t, base, "after the first check", credential)
	if check := deploy.accountOf(subject)["check"]; check != "ok" {
		t.Fatalf("after the first check the operator's list says %q, want ok", check)
	}

	deploy.makeChecksDue()
	waitFor(t, "the second periodic check", func() bool {
		return proxy.RefreshCount() == 2 && deploy.checksSettled()
	})
	assertSignedIn(t, base, "after the second check", credential)
	if check := deploy.accountOf(subject)["check"]; check != "ok" {
		t.Fatalf("after the second check the operator's list says %q, want ok", check)
	}
	presented := proxy.PresentedRefreshTokens()
	if len(presented) != 2 || presented[1] == presented[0] || !slices.Contains(proxy.RefreshTokens(), presented[1]) {
		t.Errorf("the second check did not present the token the first check was given (%d refreshes)", len(presented))
	}
}

//go:build integration

package people_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// A person signs in to a phone's app on the provider's page and presses Allow
// once, and the app is signed in with the code the server returns. A browser the
// provider already has signed in is asked for Allow alone.
func TestPhoneSignInReturnsTheAppSignedIn(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	credential, first := signIn(t, base, person)
	if !slices.Equal(first.Shown, []string{"sign-in", "consent"}) {
		t.Fatalf("the person was shown %v, want the sign-in page and then Allow once", first.Shown)
	}
	answer := me(t, base, credential)
	if answer.status != http.StatusOK || answer.object(t)["isOperator"] != false {
		t.Fatalf("the app's device: status %d, want 200 with isOperator false: %s", answer.status, answer.body)
	}
	_, again := signIn(t, base, person)
	if !slices.Equal(again.Shown, []string{"consent"}) {
		t.Fatalf("a signed-in browser was shown %v, want Allow alone", again.Shown)
	}
}

// A person the operator did not let in sees the provider's refusal, gets no
// code, and has no account.
func TestPersonOutsideTheGroupSeesProviderRefusalAndGetsNoAccount(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.outsider("viewer-b")
	ph := newPhone(t, base)
	start := ph.open()
	if start.status != http.StatusFound {
		t.Fatalf("starting the sign-in: status %d: %s", start.status, start.body)
	}
	landing := deploy.provider.Person(subject).Authorize(t, start.location, allScopes)
	if !strings.HasPrefix(landing.Address, deploy.provider.Issuer+"/interaction/error") {
		t.Fatalf("the refused person was sent to %s, want the provider's error page", landing.Address)
	}
	if message := queryParam(t, landing.Address, "error"); message != "You are not allowed to access this service." {
		t.Fatalf("the provider's page says %q", message)
	}
	if deploy.hasAccount(subject) {
		t.Fatalf("a refused person has an account in the operator's list")
	}
	if got := send(t, appClient, http.MethodGet, base+"/api/v1/me", nil, nil); got.status != http.StatusUnauthorized {
		t.Fatalf("with no device, me: status %d, want 401: %s", got.status, got.body)
	}
}

// A sign-in that leaves Groups unticked at the provider is refused, says what to
// do, and keeps no account.
func TestSignInWithoutGroupsIsRefusedAndKeepsNothing(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	ph := newPhone(t, base)
	start := ph.open()
	landing := deploy.provider.Person(subject).Authorize(t, start.location, noGroups)
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	if reason := queryParam(t, back.location, "reason"); reason != "permission-left-out" {
		t.Fatalf("the refusal's reason is %q, want permission-left-out: %s", reason, back.location)
	}
	if action := queryParam(t, back.location, "action"); action != "sign-in" {
		t.Fatalf("the refusal's action is %q, want sign-in", action)
	}
	if deploy.hasAccount(subject) {
		t.Fatalf("a sign-in without Groups kept an account")
	}
}

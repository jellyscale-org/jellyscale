//go:build integration

package people_test

import (
	"net/http"
	"testing"
)

// With a session the person already has at PocketID, a web sign-in still asks
// them to prove who they are, and a session alone cannot answer it; a phone's
// sign-in on the same session asks only for Allow. This is as far as PocketID
// can be driven without a passkey: the passkey itself is a browser's.
func TestAWebSignInAsksPocketIDForProofWhereAPhoneAsksOnlyForAllow(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	signIn(t, base, person) // The person's session at the provider is now live.

	visitor := &webBrowser{t: t, base: base, client: browser(t)}
	start, _ := visitor.tab().start("/titles/1")
	query := mustQuery(t, start.location)
	if query.Get("prompt") != "login" || query.Get("max_age") != "0" {
		t.Fatalf("the web start asks the provider with prompt %q and max_age %q, want login and 0", query.Get("prompt"), query.Get("max_age"))
	}
	web := person.Asked(t, start.location)
	if web.Redirected || web.Step != "reauthenticate" || web.WithoutPasskey == http.StatusOK {
		t.Fatalf("a web sign-in on a live provider session was met with %+v, want the reauthenticate step, which the session alone cannot answer", web)
	}

	phone := person.Asked(t, newPhone(t, base).open().location)
	if phone.Redirected || phone.Step != "consent" {
		t.Fatalf("a phone's sign-in on a live provider session was met with %+v, want only the consent step", phone)
	}
}

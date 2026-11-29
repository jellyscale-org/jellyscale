//go:build integration

package people_test

import (
	"net/http"
	"testing"
)

// A person ends one of their devices from another without signing in again. The
// provider is down throughout, so the sign-out cannot have asked it anything, and
// the ended device is refused on every replica at once.
func TestSignOutOfAnotherDeviceNeedsNoProofAndEndsItOnEveryReplica(t *testing.T) {
	deploy := newDeployment(t)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	kept := signInAs(t, base1, person, "android-mobile", map[string]any{"name": "Pixel 8"})
	ended := signInAs(t, base1, person, "apple-mobile", nil)
	endedID := deviceIDOf(t, deploy, ended)

	proxy := deploy.provider.Proxy()
	proxy.Down(true)
	defer proxy.Down(false)
	answer := deleteDevice(t, base1, kept, endedID)
	if answer.status != http.StatusNoContent {
		t.Fatalf("signing out the other device with the provider down: status %d, want 204: %s", answer.status, answer.body)
	}
	for _, base := range []string{base1, base2} {
		wantRefusal(t, "the ended device on "+base, me(t, base, ended), http.StatusUnauthorized, "not-signed-in", "sign-in")
	}
	if got := me(t, base2, kept); got.status != http.StatusOK {
		t.Fatalf("the device that signed the other out: status %d, want 200: %s", got.status, got.body)
	}
	if remaining := deviceList(t, base2, kept); len(remaining) != 1 {
		t.Fatalf("after the sign-out the list holds %d devices, want the one that signed out: %v", len(remaining), remaining)
	}
}

// The device in use can be signed out by its own DELETE, which is an ordinary
// sign-out: 204, and the next request from its credential is refused on every
// replica. The other device is not touched.
func TestSignOutOfTheDeviceInUseIsAnOrdinarySignOut(t *testing.T) {
	deploy := newDeployment(t)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	inUse := signInAs(t, base1, person, "android-mobile", nil)
	other := signInAs(t, base1, person, "apple-mobile", nil)
	inUseID := deviceIDOf(t, deploy, inUse)

	answer := deleteDevice(t, base1, inUse, inUseID)
	if answer.status != http.StatusNoContent {
		t.Fatalf("signing out the device in use: status %d, want 204: %s", answer.status, answer.body)
	}
	for _, base := range []string{base1, base2} {
		wantRefusal(t, "the device in use after its sign-out on "+base, me(t, base, inUse), http.StatusUnauthorized, "not-signed-in", "sign-in")
	}
	if got := me(t, base2, other); got.status != http.StatusOK {
		t.Fatalf("the other device after the device in use signed out: status %d, want 200: %s", got.status, got.body)
	}
}

// A device that is already signed out is refused as not signed in when it asks
// again, as it is now. This is a guard the change must keep: it passes before the
// change is built.
func TestSignOutOfADeviceAlreadySignedOutIsRefusedNotSignedIn(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	first := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(credential), nil)
	if first.status != http.StatusNoContent {
		t.Fatalf("the first sign-out: status %d, want 204: %s", first.status, first.body)
	}
	again := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(credential), nil)
	wantRefusal(t, "a sign-out of a device already signed out", again, http.StatusUnauthorized, "not-signed-in", "sign-in")
}

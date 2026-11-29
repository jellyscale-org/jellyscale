//go:build integration

package people_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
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

// Signing out one device leaves the provider grants of the person's remaining
// devices. Disabling the person at the provider must therefore still end the
// remaining device at its next check, whichever way the other device was ended.
func TestSigningOutOneDeviceKeepsTheOthersProviderGrants(t *testing.T) {
	for _, way := range deviceSignOutWays {
		t.Run(way.name, func(t *testing.T) {
			deploy := newDeployment(t)
			base, _ := deploy.serve()
			subject := deploy.viewer("viewer-a")
			person := deploy.provider.Person(subject)
			kept := signInAs(t, base, person, "android-mobile", nil)
			ended := signInAs(t, base, person, "apple-mobile", nil)
			signOutOneDevice(t, deploy, base, subject, kept, ended, way)

			deploy.provider.UpdateUser(subject, "viewer-a", "viewer-a@example.test", true)
			deploy.makeChecksDue()
			waitFor(t, "the disabled person's provider grants to end", func() bool {
				return deploy.grants() == 0
			})
			wantRefusal(t, "the remaining device after the provider disabled the person", me(t, base, kept), http.StatusUnauthorized, "not-signed-in", "sign-in")
		})
	}
}

// A sign-out leaves the newest provider grant able to renew the person's other
// devices. Older grants have expired at the provider, so deleting the newest one
// with the device would sign the remaining device out at the next check.
func TestSigningOutOneDeviceLeavesTheOthersWhenOlderGrantsHaveExpired(t *testing.T) {
	for _, way := range deviceSignOutWays {
		t.Run(way.name, func(t *testing.T) {
			provider := newFakeProvider(t)
			deploy := newFakeDeployment(t, provider)
			base, _ := deploy.serve()
			const subject = "fake-sign-out-subject"
			kept := provider.signIn(t, base, subject, "android-mobile")
			ended := provider.signIn(t, base, subject, "apple-mobile")

			provider.queue("renewed", idClaims(provider.URL, subject, "", time.Now().Add(5*time.Minute)), provider.key)
			calls := provider.tokenCalls()
			deploy.makeChecksDue()
			waitFor(t, "the newest provider grant to be rotated", func() bool {
				return provider.tokenCalls() > calls && deploy.checksSettled()
			})
			provider.refuseOlderRefreshTokens()
			signOutOneDevice(t, deploy, base, subject, kept, ended, way)

			provider.queue("renewed-after-sign-out", idClaims(provider.URL, subject, "", time.Now().Add(5*time.Minute)), provider.key)
			calls = provider.tokenCalls()
			deploy.makeChecksDue()
			waitFor(t, "the remaining provider grant to finish renewing", func() bool {
				return provider.tokenCalls() > calls && deploy.checksSettled()
			})
			assertSignedIn(t, base, "after an older provider grant expired and the other device signed out", kept)
		})
	}
}

// A person can name their own device by the uppercase form of its uuid.
func TestAPersonCanSignOutTheirOwnDeviceByItsUppercaseID(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	id := deviceIDOf(t, deploy, credential)

	answer := deleteDevice(t, base, credential, strings.ToUpper(id))
	if answer.status != http.StatusNoContent {
		t.Fatalf("signing out the device in use by its uppercase id: status %d, want 204: %s", answer.status, answer.body)
	}
	wantRefusal(t, "the device signed out by its uppercase id", me(t, base, credential), http.StatusUnauthorized, "not-signed-in", "sign-in")
}

type deviceSignOutWay struct {
	name     string
	operator bool
}

var deviceSignOutWays = []deviceSignOutWay{
	{name: "through the API"},
	{name: "with the operator command", operator: true},
}

func signOutOneDevice(t *testing.T, deploy *deployment, base, subject, kept, ended string, way deviceSignOutWay) {
	t.Helper()
	endedID := deviceIDOf(t, deploy, ended)
	if way.operator {
		accountID := deploy.accountOf(subject)["id"]
		out, code := deploy.operate("account", "sign-out", "--account", accountID, "--device", endedID)
		if code != 0 || out != "Device "+endedID+" is signed out.\n" {
			t.Fatalf("the operator signing out one device: exit %d, output %q; want exit 0 and the device named", code, out)
		}
		return
	}
	answer := deleteDevice(t, base, kept, endedID)
	if answer.status != http.StatusNoContent {
		t.Fatalf("signing out one device through the API: status %d, want 204: %s", answer.status, answer.body)
	}
}

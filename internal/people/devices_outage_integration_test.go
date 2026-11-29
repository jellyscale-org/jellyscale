//go:build integration

package people_test

import (
	"net/http"
	"testing"
)

// While the database can't be reached, the device list answers unavailable, so a
// person is told to retry rather than shown an empty or a stale list.
func TestWithTheDatabaseAwayTheDeviceListAnswersUnavailable(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	proxiedBase, proxy := deploy.serveThroughProxy(freeAddress(t))
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))

	proxy.Away()
	defer proxy.Back()
	wantRefusal(t, "the device list with the database away", listAt(t, proxiedBase, credential), http.StatusServiceUnavailable, "unavailable", "retry")
}

// While the database can't be reached, a sign-out answers unavailable, so it is
// never reported as done when it was not recorded: the device it named is still
// signed in once the database is back.
func TestWithTheDatabaseAwayASignOutAnswersUnavailableAndEndsNothing(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	proxiedBase, proxy := deploy.serveThroughProxy(freeAddress(t))
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	first := signInAs(t, base, person, "android-mobile", nil)
	second := signInAs(t, base, person, "apple-mobile", nil)
	secondID := deviceIDOf(t, deploy, second)

	proxy.Away()
	wantRefusal(t, "a sign-out with the database away", deleteDevice(t, proxiedBase, first, secondID), http.StatusServiceUnavailable, "unavailable", "retry")
	proxy.Back()
	if got := me(t, base, second); got.status != http.StatusOK {
		t.Fatalf("the device whose sign-out was answered unavailable: status %d, want 200 as not ended: %s", got.status, got.body)
	}
}

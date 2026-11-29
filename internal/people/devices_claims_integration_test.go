//go:build integration

package people_test

import (
	"net/http"
	"strings"
	"testing"
)

// The operator page says that disabling a person at PocketID stops their sign-in.
// Their browser still holds PocketID's session when they try again, so this checks
// that the new sign-in ends in a refusal that is visible, with no code sent to the
// app and no device made. The page's claim stands only if this passes against
// PocketID 2.19.3.
func TestADisabledPersonGetsNoCodeAtANewSignInWhileTheirSessionIsLive(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	person := deploy.provider.Person(subject)
	signIn(t, base, person)
	devicesBefore := deploy.count("select count(*)::text from devices")

	deploy.provider.UpdateUser(subject, "viewer-a", "viewer-a@example.test", true)
	ph := newPhone(t, base)
	start := ph.open()
	landing := person.Authorize(t, start.location, allScopes)
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	refusedAtProvider := strings.Contains(landing.Address, "/interaction/error")
	refusedAtReturn := strings.Contains(back.location, "reason=")
	if !refusedAtProvider && !refusedAtReturn {
		t.Fatalf("a disabled person's sign-in showed neither the provider's refusal nor a reason: landing %s, return %q", landing.Address, back.location)
	}
	if strings.Contains(back.location, "code=") {
		t.Fatalf("a disabled person was sent a code back to the app: %s", back.location)
	}
	if devicesAfter := deploy.count("select count(*)::text from devices"); devicesAfter != devicesBefore {
		t.Fatalf("a disabled person's sign-in changed the devices from %d to %d", devicesBefore, devicesAfter)
	}
}

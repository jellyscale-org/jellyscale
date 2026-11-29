//go:build integration

package people_test

import (
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A changed seal key signs nobody out and doesn't stop the start: the operator
// sees that the device is no longer checked, until the person signs in again.
func TestChangedSealKeyKeepsDevicesAndShowsThemUnchecked(t *testing.T) {
	deploy := newDeployment(t)
	base, first := deploy.serve()
	subject := deploy.viewer("viewer-a")
	person := deploy.provider.Person(subject)
	credential, _ := signIn(t, base, person)
	first.Kill()

	deploy.env = servertest.WithEnv(t, deploy.env, "JELLYSCALE_IDENTITY_SEAL_KEY", randomToken(t, 32))
	base, _ = deploy.serve()
	waitFor(t, "the list to say the device is not checked", func() bool {
		return deploy.checkOf(subject) == "not checked (seal key changed)"
	})
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("a device after the seal key changed: status %d, want 200: %s", got.status, got.body)
	}
	signIn(t, base, person)
	if check := deploy.checkOf(subject); check != "ok" {
		t.Fatalf("after signing in again the operator's list says %q, want ok", check)
	}
}

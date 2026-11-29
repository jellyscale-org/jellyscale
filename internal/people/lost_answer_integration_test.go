//go:build integration

package people_test

import (
	"net/http"
	"testing"

	"jellyscale/internal/testenv/pocketid"
)

// A renewal whose answer is broken or replaced after the provider has rotated
// the token is asked again while the provider still takes the old one, so the
// person stays signed in.
func TestRenewalAnswerLostAfterRotationIsAskedAgain(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	credential, _ := signIn(t, base, deploy.provider.Person(subject))
	proxy := deploy.provider.Proxy()
	rows := []struct {
		name  string
		spoil func(*http.Response) error
	}{
		{"the answer is cut short", pocketid.CutShort},
		{"a gateway answers 502", pocketid.GatewayError(http.StatusBadGateway)},
		{"a gateway answers 504", pocketid.GatewayError(http.StatusGatewayTimeout)},
	}
	for _, row := range rows {
		before := proxy.RefreshCount()
		proxy.SpoilNextTokenAnswer(row.spoil)
		deploy.makeChecksDue()
		waitFor(t, row.name, func() bool { return proxy.RefreshCount() > before && deploy.checksSettled() })
		if check := deploy.checkOf(subject); check != "ok" || proxy.RefreshCount() < before+2 {
			t.Fatalf("%s: the check says %q after %d renewals, want ok after at least 2", row.name, check, proxy.RefreshCount()-before)
		}
		assertSignedIn(t, base, row.name, credential)
	}
}

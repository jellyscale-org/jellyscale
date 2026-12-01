//go:build integration

package people_test

import (
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// awaitLines waits until the server's log holds each line. A refused sign-in's
// cause is counted and written when its minute ends.
func awaitLines(t *testing.T, process *servertest.Process, lines ...string) {
	t.Helper()
	waitFor(t, "the log to say "+strings.Join(lines, "; "), func() bool {
		out := process.Out().String()
		for _, line := range lines {
			if !strings.Contains(out, line) {
				return false
			}
		}
		return true
	})
}

// The operator can tell from the log why sign-ins are refused: a forged
// signature, a token from another issuer and a provider configured under
// another name are told apart.
func TestRefusedSignInLogsWhy(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, process := deploy.serve()
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		issuer string
		signer *rsa.PrivateKey
	}{
		{provider.URL, otherKey},
		{provider.URL + "/other", provider.key},
	}
	for _, row := range rows {
		ph := newPhone(t, base)
		start := ph.open()
		claims := idClaims(row.issuer, "fake-subject", queryParam(t, start.location, "nonce"), time.Now().Add(5*time.Minute))
		provider.queue("refused", claims, row.signer)
		send(t, ph.browser, http.MethodGet,
			deploy.publicAddress+"/api/v1/sign-in/return?code=fake-code&state="+url.QueryEscape(queryParam(t, start.location, "state")), nil, nil)
	}

	misnamed := newFakeDeployment(t, provider)
	misnamed.lines = servertest.WithSetting(t, misnamed.lines, "identity.issuer", strings.Replace(provider.URL, "127.0.0.1", "localhost", 1))
	misnamed.config = servertest.ConfigFile(t, misnamed.lines)
	misnamedBase, misnamedProcess := misnamed.serve()
	newPhone(t, misnamedBase).open()

	awaitLines(t, process,
		"Failed the ID token's signature did not check in signInReturn",
		"Failed the ID token names another issuer in signInReturn")
	awaitLines(t, misnamedProcess, "Failed the provider's discovery document names another issuer in signIn")
}

// A provider that can't be reached is named as that, in a periodic check and at
// a sign-in, by a server that has never reached it.
func TestProviderOutageIsLoggedAsThat(t *testing.T) {
	deploy := newDeployment(t)
	base, before := deploy.serve()
	signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	before.Kill()
	deploy.provider.Proxy().Down(true)
	deploy.makeChecksDue()

	base, process := deploy.serve()
	awaitLines(t, process, "Could not check a sign-in at the provider", `"cause":"the provider did not answer"`)
	// A sign-in soon after another try at the provider is refused without a try
	// of its own, so people go on signing in until one is tried.
	waitFor(t, "the log to say the provider did not answer a sign-in", func() bool {
		newPhone(t, base).open()
		return strings.Contains(process.Out().String(), "Failed the provider did not answer in signIn")
	})
}

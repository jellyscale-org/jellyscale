//go:build browser

package browsertest_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"net/url"
	"strings"
	"testing"

	"jellyscale/internal/testenv/browsertest"
)

// The page stands in for a web app, which does not exist yet: it asks the server who
// the browser is, and sends the browser to the provider to sign in. It is served by
// the test, at the server's address.
const standInPage = `<!doctype html>
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Stand-in page</title>
<h1>Stand-in page</h1>
<p><a id="sign-in" href="{{authorize}}">Sign in</a></p>
<p id="me">asking the server</p>
<p id="returned"></p>
<script>
const params = new URLSearchParams(location.search);
if (params.has("code")) {
  document.getElementById("returned").textContent = "returned with a code for state " + params.get("state");
}
fetch("/api/v1/me")
  .then(async (response) => { document.getElementById("me").textContent = response.status + " " + (await response.text()); })
  .catch((error) => { document.getElementById("me").textContent = "no answer: " + error; });
</script>
`

// A browser opens a page at the server's address, over HTTPS behind a proxy that
// rewrites the host and over plain HTTP, registers a passkey at the provider and
// signs in with it, with no person at the browser. The scenario tells that the
// provider asked for the passkey, and changes the provider's and the server's
// state between its steps.
func TestABrowserSignsInAtTheProviderWithAPasskey(t *testing.T) {
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		stack := browsertest.StartStack(t)
		person := stack.Viewer("ada")
		returnAddress := stack.Front.HTTPS + "/return"
		clientID, _ := stack.Provider.CreateClient(returnAddress, stack.Viewers)
		page := pageSigningInAt(t, stack, clientID, returnAddress)
		stack.Front.Page("/", page)
		stack.Front.Page("/return", page)

		pass.Run(t, "smoke", stack, map[string]any{"provider": stack.Provider.Issuer}, map[string]browsertest.Step{
			"login-code":   func(*testing.T, json.RawMessage) any { return stack.Provider.LoginCode(person) },
			"stop-server":  func(*testing.T, json.RawMessage) any { stack.StopServer(); return nil },
			"start-server": func(*testing.T, json.RawMessage) any { stack.StartServer(); return nil },
		})
	})
}

func pageSigningInAt(t *testing.T, stack *browsertest.Stack, clientID, returnAddress string) string {
	t.Helper()
	verifier := make([]byte, 32)
	if _, err := rand.Read(verifier); err != nil {
		t.Fatal(err)
	}
	challenge := sha256.Sum256([]byte(base64.RawURLEncoding.EncodeToString(verifier)))
	authorize, ok := stack.Provider.Discovery(t)["authorization_endpoint"].(string)
	if !ok {
		t.Fatal("the provider's discovery document names no authorization endpoint")
	}
	query := url.Values{
		"client_id": {clientID}, "redirect_uri": {returnAddress}, "response_type": {"code"}, "scope": {"openid"},
		"state": {"stand-in-state"}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	return strings.ReplaceAll(standInPage, "{{authorize}}", html.EscapeString(authorize+"?"+query.Encode()))
}

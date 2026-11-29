//go:build integration

package people_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// fakeIssuer serves only the discovery document the sign-in start reads. It
// stands in for the one answer PocketID never gives: a refusal redirected back
// to the server as access_denied. Only this file uses it.
func fakeIssuer(t *testing.T) string {
	t.Helper()
	var issuer string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"issuer":                                issuer,
			"authorization_endpoint":                issuer + "/authorize",
			"token_endpoint":                        issuer + "/token",
			"jwks_uri":                              issuer + "/jwks",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	}))
	t.Cleanup(server.Close)
	issuer = server.URL
	return issuer
}

// A provider that sends a refused person back to the server, rather than
// keeping them on its own page, gets the app's words: no access, and whoever
// runs the server can give it.
func TestProviderThatRedirectsARefusalSaysNoAccess(t *testing.T) {
	issuer := fakeIssuer(t)
	db := servertest.NewDatabase(t)
	listen := fmt.Sprintf("127.0.0.1:%d", servertest.ClosedPort(t))
	publicAddress := "http://" + listen
	lines := append(servertest.Settings(t, db, listen),
		"publicAddress = "+publicAddress,
		"identity.issuer = "+issuer,
		"identity.clientId = jellyscale",
		"identity.operatorGroup = operators")
	env := servertest.Env(db.Password,
		"JELLYSCALE_IDENTITY_CLIENT_SECRET=integration-only-client-secret",
		"JELLYSCALE_IDENTITY_SEAL_KEY="+randomToken(t, 32))
	_, base := servertest.Serve(t, env, servertest.ConfigFile(t, lines))

	ph := newPhone(t, base)
	start := ph.open()
	if start.status != http.StatusFound {
		t.Fatalf("starting the sign-in: status %d, want a redirect to the provider: %s", start.status, start.body)
	}
	state := queryParam(t, start.location, "state")
	back := send(t, ph.browser, http.MethodGet,
		publicAddress+"/api/v1/sign-in/return?error=access_denied&state="+url.QueryEscape(state), nil, nil)
	if reason := queryParam(t, back.location, "reason"); reason != "no-access" {
		t.Fatalf("the refusal's reason is %q, want no-access: %s", reason, back.location)
	}
	if action := queryParam(t, back.location, "action"); action != "ask-operator" {
		t.Fatalf("the refusal's action is %q, want ask-operator", action)
	}
}

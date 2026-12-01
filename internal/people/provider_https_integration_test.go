//go:build integration

package people_test

import (
	"encoding/pem"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	causeDocument  = "the provider's discovery document names a non-HTTPS address"
	causePlainHop  = "the provider redirected to a non-HTTPS address"
	causeRedirect  = "the provider redirected the request"
	clientSecret   = "integration-only-client-secret"
	elsewhereWords = "elsewhere-address-marker"
)

// bystander listens on an address and counts who connects, so that a check can
// say nothing was sent there. 127.0.0.2 is not one of the server's own device's
// names (localhost, 127.0.0.1 and ::1), yet reaches this machine.
func bystander(t *testing.T, host string) (address string, connections *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatalf("listen on %s: %v", host, err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	connections = new(atomic.Int32)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			_ = conn.Close()
		}
	}()
	return "http://" + listener.Addr().String(), connections
}

// A discovery document that names an address the server may not use is refused
// whole: nobody is sent to it, nothing is sent to it, the operator is told why,
// and the document is read again once the provider is put right.
func TestADiscoveryDocumentWithAPlainAddressIsRefused(t *testing.T) {
	t.Parallel()
	plain, reached := bystander(t, "127.0.0.2")
	rows := map[string]string{
		"authorization_endpoint": plain + "/authorize",
		"token_endpoint":         plain + "/token",
		"jwks_uri":               plain + "/jwks",
		"userinfo_endpoint":      plain + "/userinfo",
	}
	for key, value := range rows {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			issuer := newScriptedIssuer(t)
			var bad atomic.Bool
			bad.Store(true)
			issuer.script(func() {
				issuer.editDiscovery = func(document map[string]any) {
					if bad.Load() {
						document[key] = value + "?" + elsewhereWords
					}
				}
			})
			deploy := newFakeDeployment(t, issuer.fakeProvider)
			base, process := deploy.serve()
			wantSentBack(t, "a sign-in on a refused document", newPhone(t, base).open(), "provider-unavailable", "retry")
			bad.Store(false)
			waitFor(t, "a sign-in once the document is right", func() bool {
				return strings.HasPrefix(newPhone(t, base).open().location, issuer.URL+"/authorize?")
			})
			if got := reached.Load(); got != 0 {
				t.Fatalf("the server connected to a refused address %d times, want nothing sent", got)
			}
			awaitCounted(t, process, countedFailure(causeDocument, "signIn"))
			wantUnlogged(t, process, elsewhereWords, clientSecret, "127.0.0.2")
		})
	}
}

// An endpoint with a user name in it or a fragment is refused, over HTTPS too.
func TestADiscoveryAddressWithCredentialsOrAFragmentIsRefused(t *testing.T) {
	for name, endpoint := range map[string]string{
		"a user name": "https://someone@id.example.test/authorize",
		"a fragment":  "https://id.example.test/authorize#part",
	} {
		issuer := newScriptedIssuer(t)
		issuer.script(func() {
			issuer.editDiscovery = func(document map[string]any) { document["authorization_endpoint"] = endpoint }
		})
		deploy := newFakeDeployment(t, issuer.fakeProvider)
		base, _ := deploy.serve()
		wantSentBack(t, name, newPhone(t, base).open(), "provider-unavailable", "retry")
	}
}

// An HTTPS endpoint may carry a query, which is kept.
func TestAnHTTPSEndpointWithAQueryIsUsed(t *testing.T) {
	issuer := newScriptedIssuer(t)
	issuer.script(func() {
		issuer.editDiscovery = func(document map[string]any) {
			document["authorization_endpoint"] = "https://id.example.test/authorize?tenant=household"
		}
	})
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	sent := newPhone(t, base).open()
	if sent.status != http.StatusFound || !strings.HasPrefix(sent.location, "https://id.example.test/authorize?") ||
		queryParam(t, sent.location, "tenant") != "household" {
		t.Fatalf("an HTTPS endpoint with a query: status %d to %q: %s", sent.status, sent.location, sent.body)
	}
}

// redirected answers a request by sending it, body and all, to target.
func redirected(target string) tokenScript {
	return func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target, http.StatusTemporaryRedirect)
	}
}

// secureIssuer is a provider on HTTPS, and a deployment whose server trusts its
// certificate.
func secureIssuer(t *testing.T) (*scriptedIssuer, *deployment) {
	t.Helper()
	issuer := newUnstartedIssuer(t)
	issuer.server.StartTLS()
	issuer.fakeProvider.URL = issuer.server.URL
	roots := filepath.Join(t.TempDir(), "provider.pem")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuer.server.Certificate().Raw})
	if err := os.WriteFile(roots, certificate, 0o600); err != nil {
		t.Fatal(err)
	}
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	deploy.env = append(deploy.env, "SSL_CERT_FILE="+roots)
	return issuer, deploy
}

// A redirect of one of the server's own requests to the provider is refused
// before anything follows it, whether it leads to a plain address or not, and
// the operator is told which without any secret.
func TestARedirectedProviderRequestSendsNothingOn(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name   string
		secure bool   // Whether the provider is on HTTPS.
		plain  string // The host of a plain target, or "" for a path on the provider itself.
		cause  string
	}{
		{"to a plain address elsewhere", false, "127.0.0.2", causePlainHop},
		{"from HTTPS to plain HTTP on this machine", true, "127.0.0.1", causePlainHop},
		{"to another path of the provider", false, "", causeRedirect},
		{"to another path of an HTTPS provider", true, "", causeRedirect},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			var issuer *scriptedIssuer
			var deploy *deployment
			if row.secure {
				issuer, deploy = secureIssuer(t)
			} else {
				issuer = newScriptedIssuer(t)
				deploy = newFakeDeployment(t, issuer.fakeProvider)
			}
			var followed atomic.Int32
			target := issuer.URL + "/" + elsewhereWords
			issuer.script(func() {
				issuer.interceptors["/"+elsewhereWords] = func(writer http.ResponseWriter, request *http.Request) {
					followed.Add(1)
					http.NotFound(writer, request)
				}
			})
			connections := &followed
			if row.plain != "" {
				address, reached := bystander(t, row.plain)
				target, connections = address+"/"+elsewhereWords, reached
			}
			base, process := deploy.serve()
			begun := beginAt(t, base)
			issuer.on("moved-code", redirected(target))
			wantSentBack(t, "a redirected exchange", begun.returnWith(t, base, "moved-code"), "provider-unavailable", "retry")
			if got := connections.Load(); got != 0 {
				t.Fatalf("the redirect was followed %d times, want nothing sent", got)
			}
			awaitCounted(t, process, countedFailure(row.cause, "signInReturn"))
			host, err := url.Parse(target)
			if err != nil {
				t.Fatal(err)
			}
			wantUnlogged(t, process, elsewhereWords, clientSecret, "moved-code", begun.state)
			if row.plain != "" {
				wantUnlogged(t, process, host.Host)
			}
		})
	}
}

// A redirected discovery read is refused too.
func TestARedirectedDiscoveryReadIsRefused(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	var followed atomic.Int32
	issuer.script(func() {
		issuer.interceptors["/.well-known/openid-configuration"] = http.HandlerFunc(redirected(issuer.URL + "/moved"))
		issuer.interceptors["/moved"] = func(writer http.ResponseWriter, _ *http.Request) {
			followed.Add(1)
			writeJSON(writer, issuer.discovery())
		}
	})
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, process := deploy.serve()
	wantSentBack(t, "a redirected discovery read", newPhone(t, base).open(), "provider-unavailable", "retry")
	if got := followed.Load(); got != 0 {
		t.Fatalf("the redirected discovery read was followed %d times, want none", got)
	}
	awaitCounted(t, process, countedFailure(causeRedirect, "signIn"))
}

package main_test

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// locationCheckSecrets lists the secret values configured by servertest.Env
// that must never appear in stdout, stderr, or requests to the identity provider.
func locationCheckSecrets(extra ...string) []string {
	return append([]string{
		"checkonly",
		"integration-only-client-secret",
		"wcgUR6TpKCFPYNZd2rsWh5QJp-zbmux-Xp6O1Ox2gVU",
	}, extra...)
}

func assertNoSecrets(t *testing.T, label, text string, secrets []string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			t.Errorf("%s leaked secret %q:\n%s", label, secret, text)
		}
	}
}

func TestLocationCheckVerifiesIdentityProvider(t *testing.T) {
	t.Run("valid discovery document passes and sends no secrets", func(t *testing.T) {
		issuer, idpLog := fakeIdentityProvider(t)
		lines := append(baseLinesWithIssuer(issuer), diskLines("films", t.TempDir())...)
		lines = append(lines, diskLines("made", t.TempDir())...)
		lines = append(lines, "made.location = made")

		code, out := runCommand(t, locationEnv(), "location", "check", "--config", servertest.ConfigFile(t, lines))
		if code != 0 {
			t.Fatalf("expected exit 0, got %d:\n%s", code, out)
		}
		for _, want := range []string{"Location films answers.", "Location made answers.", "Identity provider answers."} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
		assertNoSecrets(t, "command output", out, locationCheckSecrets())
		carried := idpLog.text()
		if !strings.Contains(carried, "GET /.well-known/openid-configuration") {
			t.Errorf("identity provider did not receive discovery request:\n%s", carried)
		}
		if strings.Contains(carried, "Authorization:") {
			t.Errorf("identity provider received an Authorization header:\n%s", carried)
		}
		assertNoSecrets(t, "identity provider request", carried, locationCheckSecrets())
	})

	t.Run("unreachable identity provider fails with actionable message", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		lines := append(baseLinesWithIssuer("http://"+closedAddr), diskLines("films", t.TempDir())...)
		lines = append(lines, diskLines("made", t.TempDir())...)
		lines = append(lines, "made.location = made")

		code, out := runCommand(t, locationEnv(), "location", "check", "--config", servertest.ConfigFile(t, lines))
		if code == 0 {
			t.Fatalf("expected non-zero exit:\n%s", out)
		}
		for _, want := range []string{
			"Location films answers.",
			"Identity provider does not answer: the provider could not be reached.",
			"identity.issuer",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
		assertNoSecrets(t, "command output", out, locationCheckSecrets())
	})

	t.Run("non-200, invalid JSON, issuer mismatch, missing endpoint, and untrusted TLS", func(t *testing.T) {
		const bodySecret = "provider-body-secret-marker-42"

		cases := []struct {
			name   string
			issuer func(t *testing.T) string
			want   string
		}{
			{
				name: "HTTP 503",
				issuer: func(t *testing.T) string {
					s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = w.Write([]byte("upstream secret: " + bodySecret))
					}))
					t.Cleanup(s.Close)
					return s.URL
				},
				want: "Identity provider does not answer: the provider answered HTTP 503.",
			},
			{
				name: "invalid JSON",
				issuer: func(t *testing.T) string {
					s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte("{bad json " + bodySecret))
					}))
					t.Cleanup(s.Close)
					return s.URL
				},
				want: "Identity provider does not answer: the provider's discovery document could not be read.",
			},
			{
				name: "issuer mismatch",
				issuer: func(t *testing.T) string {
					var s *httptest.Server
					s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"issuer":                 "https://other.example.test/?secret=" + bodySecret,
							"authorization_endpoint": s.URL + "/authorize",
							"token_endpoint":         s.URL + "/token",
							"jwks_uri":               s.URL + "/jwks",
						})
					}))
					t.Cleanup(s.Close)
					return s.URL
				},
				want: "Identity provider does not answer: the provider's discovery document names another issuer.",
			},
			{
				name: "missing jwks_uri",
				issuer: func(t *testing.T) string {
					var s *httptest.Server
					s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"issuer":                 s.URL,
							"authorization_endpoint": s.URL + "/authorize",
							"token_endpoint":         s.URL + "/token",
						})
					}))
					t.Cleanup(s.Close)
					return s.URL
				},
				want: "Identity provider does not answer: the provider's discovery document is missing jwks_uri.",
			},
			{
				name: "untrusted TLS certificate",
				issuer: func(t *testing.T) string {
					var s *httptest.Server
					s = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"issuer":                 s.URL,
							"authorization_endpoint": s.URL + "/authorize",
							"token_endpoint":         s.URL + "/token",
							"jwks_uri":               s.URL + "/jwks",
						})
					}))
					t.Cleanup(s.Close)
					return s.URL
				},
				want: "Identity provider does not answer: the TLS connection to the provider failed.",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lines := append(baseLinesWithIssuer(tc.issuer(t)), diskLines("films", t.TempDir())...)
				lines = append(lines, diskLines("made", t.TempDir())...)
				lines = append(lines, "made.location = made")

				code, out := runCommand(t, locationEnv(), "location", "check", "--config", servertest.ConfigFile(t, lines))
				if code == 0 {
					t.Fatalf("expected non-zero exit:\n%s", out)
				}
				if !strings.Contains(out, tc.want) {
					t.Errorf("missing %q in output:\n%s", tc.want, out)
				}
				assertNoSecrets(t, "command output", out, locationCheckSecrets(bodySecret))
			})
		}
	})

	t.Run("reports both location and identity failures in one run", func(t *testing.T) {
		notAFolder := filepath.Join(t.TempDir(), "films")
		if err := os.WriteFile(notAFolder, []byte("not a folder"), 0o600); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		lines := append(baseLinesWithIssuer("http://"+closedAddr), diskLines("films", notAFolder)...)
		lines = append(lines, diskLines("made", t.TempDir())...)
		lines = append(lines, "made.location = made")

		code, out := runCommand(t, locationEnv(), "location", "check", "--config", servertest.ConfigFile(t, lines))
		if code == 0 {
			t.Fatalf("expected non-zero exit:\n%s", out)
		}
		for _, want := range []string{
			"Location films does not answer: it is not a folder.",
			"Identity provider does not answer: the provider could not be reached.",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
		assertNoSecrets(t, "command output", out, locationCheckSecrets())
	})
}

package people

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type countingReader struct {
	read  int64
	limit int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.read >= c.limit {
		return 0, io.EOF
	}
	n := min(int64(len(p)), c.limit-c.read)
	for i := range n {
		p[i] = 'a'
	}
	c.read += n
	return int(n), nil
}

func (c *countingReader) Close() error { return nil }

func validDiscovery(issuer string) map[string]any {
	return map[string]any{
		"issuer":                 issuer,
		"authorization_endpoint": issuer + "/authorize",
		"token_endpoint":         issuer + "/token",
		"jwks_uri":               issuer + "/jwks",
	}
}

func serverRootPool(t *testing.T, server *httptest.Server) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	return pool
}

func TestCheckProviderAcceptsValidDiscovery(t *testing.T) {
	t.Run("loopback HTTP without userinfo", func(t *testing.T) {
		var sawAuth atomic.Bool
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				sawAuth.Store(true)
			}
			if r.URL.Path != "/.well-known/openid-configuration" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(validDiscovery(server.URL))
		}))
		t.Cleanup(server.Close)

		if reason := CheckProvider(context.Background(), server.URL, ProviderCheckOptions{}); reason != "" {
			t.Fatalf("CheckProvider returned %q, want empty", reason)
		}
		if sawAuth.Load() {
			t.Fatal("discovery request carried an Authorization header")
		}
	})

	t.Run("HTTPS with trusted root CA and userinfo", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			doc := validDiscovery(server.URL)
			doc["userinfo_endpoint"] = server.URL + "/userinfo"
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(doc)
		}))
		t.Cleanup(server.Close)

		opts := ProviderCheckOptions{RootCAs: serverRootPool(t, server)}
		if reason := CheckProvider(context.Background(), server.URL, opts); reason != "" {
			t.Fatalf("CheckProvider returned %q, want empty", reason)
		}
	})

	t.Run("issuer with path prefix", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/realms/home/.well-known/openid-configuration" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(validDiscovery(server.URL + "/realms/home"))
		}))
		t.Cleanup(server.Close)

		if reason := CheckProvider(context.Background(), server.URL+"/realms/home", ProviderCheckOptions{}); reason != "" {
			t.Fatalf("CheckProvider returned %q, want empty", reason)
		}
	})
}

func TestCheckProviderReportsActionableFailuresWithoutSecrets(t *testing.T) {
	const decoySecret = "super-secret-body-marker-987654"

	t.Run("invalid issuer addresses", func(t *testing.T) {
		cases := []struct {
			name   string
			issuer string
		}{
			{"empty", ""},
			{"plain HTTP non-loopback", "http://id.example.test:8080"},
			{"credentials in issuer", "https://user:" + decoySecret + "@id.example.test"},
			{"fragment in issuer", "https://id.example.test#" + decoySecret},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := CheckProvider(context.Background(), tc.issuer, ProviderCheckOptions{})
				if got != "the provider address is not HTTPS" {
					t.Fatalf("got %q, want non-HTTPS provider reason", got)
				}
				if strings.Contains(got, decoySecret) {
					t.Fatalf("leaked secret in %q", got)
				}
			})
		}
	})

	t.Run("unreachable provider", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()

		got := CheckProvider(context.Background(), "http://"+addr, ProviderCheckOptions{})
		if got != "the provider could not be reached" {
			t.Fatalf("got %q, want unreachable reason", got)
		}
	})

	t.Run("untrusted TLS certificate", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(validDiscovery(server.URL))
		}))
		t.Cleanup(server.Close)

		// Empty pool ensures the self-signed test cert is rejected on every host.
		opts := ProviderCheckOptions{RootCAs: x509.NewCertPool()}
		got := CheckProvider(context.Background(), server.URL, opts)
		if got != "the TLS connection to the provider failed" {
			t.Fatalf("got %q, want TLS failure reason", got)
		}
	})

	t.Run("TLS client certificate and protocol version failures", func(t *testing.T) {
		t.Run("mTLS required", func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert}
			server.StartTLS()
			t.Cleanup(server.Close)

			opts := ProviderCheckOptions{RootCAs: serverRootPool(t, server)}
			got := CheckProvider(context.Background(), server.URL, opts)
			if got != "the TLS connection to the provider failed" {
				t.Fatalf("got %q, want TLS failure reason", got)
			}
		})

		t.Run("protocol version mismatch", func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			server.TLS = &tls.Config{MaxVersion: tls.VersionTLS11}
			server.StartTLS()
			t.Cleanup(server.Close)

			opts := ProviderCheckOptions{RootCAs: serverRootPool(t, server)}
			got := CheckProvider(context.Background(), server.URL, opts)
			if got != "the TLS connection to the provider failed" {
				t.Fatalf("got %q, want TLS failure reason", got)
			}
		})
	})

	t.Run("oversized HTTP 200 discovery body stops at cap", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			chunk := []byte(strings.Repeat("a", 64*1024))
			for range 128 {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		}))
		t.Cleanup(server.Close)

		got := CheckProvider(context.Background(), server.URL, ProviderCheckOptions{})
		if got != "the provider's discovery document is too large" {
			t.Fatalf("got %q, want oversized discovery reason", got)
		}

		// Also verify the shared providerTransport used by api enforces the cap.
		issuerURL, err := url.Parse(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		client, base := newProviderClient(issuerURL, nil, providerWait)
		defer base.CloseIdleConnections()
		_, err = fetchAndValidateDiscovery(context.Background(), client, server.URL, issuerURL)
		if err == nil || discoveryCause(err) != "the provider's discovery document is too large" {
			t.Fatalf("api discovery returned err=%v (cause=%q), want too-large cause", err, discoveryCause(err))
		}

		// Deterministically verify boundedBody stops reading at maxDiscoveryBytes + 1.
		src := &countingReader{limit: maxDiscoveryBytes * 4}
		body := &boundedBody{rc: src, remaining: maxDiscoveryBytes}
		buf := make([]byte, 32*1024)
		for {
			_, readErr := body.Read(buf)
			if readErr != nil {
				if readErr != errDiscoveryTooLarge {
					t.Fatalf("boundedBody returned %v, want errDiscoveryTooLarge", readErr)
				}
				break
			}
		}
		if src.read != maxDiscoveryBytes+1 {
			t.Fatalf("boundedBody read %d bytes, want exactly %d", src.read, maxDiscoveryBytes+1)
		}
	})

	t.Run("mid-body HTTP 200 stall timeout and caller cancel", func(t *testing.T) {
		t.Run("timeout", func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"issuer":"`))
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })

			got := CheckProvider(context.Background(), server.URL, ProviderCheckOptions{Timeout: 80 * time.Millisecond})
			if got != "the provider did not answer within 80ms" {
				t.Fatalf("got %q, want timeout reason", got)
			}
		})

		t.Run("caller cancel", func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"issuer":"`))
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan string, 1)
			go func() {
				done <- CheckProvider(ctx, server.URL, ProviderCheckOptions{Timeout: 10 * time.Second})
			}()
			<-started
			cancel()
			got := <-done
			if got != "the check was canceled" {
				t.Fatalf("got %q, want canceled reason", got)
			}
		})
	})

	t.Run("HTTP 302 with malformed Location reports status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "://bad-location")
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(server.Close)

		got := CheckProvider(context.Background(), server.URL, ProviderCheckOptions{})
		if got != "the provider answered HTTP 302" {
			t.Fatalf("got %q, want HTTP 302 reason", got)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(release) })

		got := CheckProvider(context.Background(), server.URL, ProviderCheckOptions{Timeout: 80 * time.Millisecond})
		if got != "the provider did not answer within 80ms" {
			t.Fatalf("got %q, want timeout reason", got)
		}
	})

	t.Run("caller context deadline", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(release) })

		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		got := CheckProvider(ctx, server.URL, ProviderCheckOptions{Timeout: 10 * time.Second})
		if got != "the provider did not answer in time" {
			t.Fatalf("got %q, want context deadline reason", got)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("canceled check should not reach provider")
		}))
		t.Cleanup(server.Close)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := CheckProvider(ctx, server.URL, ProviderCheckOptions{})
		if got != "the check was canceled" {
			t.Fatalf("got %q, want canceled reason", got)
		}
	})

	t.Run("non-200 HTTP status", func(t *testing.T) {
		for _, code := range []int{http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = w.Write([]byte("error detail: " + decoySecret))
			}))
			t.Cleanup(server.Close)

			got := CheckProvider(context.Background(), server.URL, ProviderCheckOptions{})
			expected := fmt.Sprintf("the provider answered HTTP %d", code)
			if got != expected {
				t.Fatalf("status %d: got %q, want %q", code, got, expected)
			}
			if strings.Contains(got, decoySecret) {
				t.Fatalf("status %d: leaked secret in %q", code, got)
			}
		}
	})

	t.Run("invalid JSON body on HTTP 200", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{not-json " + decoySecret))
		}))
		t.Cleanup(server.Close)

		got := CheckProvider(context.Background(), server.URL, ProviderCheckOptions{})
		if got != "the provider's discovery document could not be read" {
			t.Fatalf("got %q, want unreadable discovery document reason", got)
		}
		if strings.Contains(got, decoySecret) {
			t.Fatalf("leaked secret in %q", got)
		}
	})

	t.Run("issuer mismatch", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			discovered func(base string) string
		}{
			{"different host", func(string) string { return "https://other.example.test/?secret=" + decoySecret }},
			{"trailing slash difference", func(base string) string { return base + "/" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var server *httptest.Server
				server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					doc := validDiscovery(server.URL)
					doc["issuer"] = tc.discovered(server.URL)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(doc)
				}))
				t.Cleanup(server.Close)

				got := CheckProvider(context.Background(), server.URL, ProviderCheckOptions{})
				if got != "the provider's discovery document names another issuer" {
					t.Fatalf("got %q, want issuer mismatch reason", got)
				}
				if strings.Contains(got, decoySecret) {
					t.Fatalf("leaked secret in %q", got)
				}
			})
		}
	})

	t.Run("missing required endpoints", func(t *testing.T) {
		for _, field := range []string{"authorization_endpoint", "token_endpoint", "jwks_uri"} {
			t.Run(field, func(t *testing.T) {
				var server *httptest.Server
				server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					doc := validDiscovery(server.URL)
					delete(doc, field)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(doc)
				}))
				t.Cleanup(server.Close)

				got := CheckProvider(context.Background(), server.URL, ProviderCheckOptions{})
				want := "the provider's discovery document is missing " + field
				if got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			})
		}
	})

	t.Run("non-HTTPS endpoint on HTTPS issuer", func(t *testing.T) {
		for _, field := range []string{"authorization_endpoint", "token_endpoint", "jwks_uri", "userinfo_endpoint"} {
			t.Run(field, func(t *testing.T) {
				var server *httptest.Server
				server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					doc := validDiscovery(server.URL)
					doc[field] = "http://127.0.0.1:9/leak?secret=" + decoySecret
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(doc)
				}))
				t.Cleanup(server.Close)

				opts := ProviderCheckOptions{RootCAs: serverRootPool(t, server)}
				got := CheckProvider(context.Background(), server.URL, opts)
				if got != "the provider's discovery document names a non-HTTPS address" {
					t.Fatalf("got %q, want non-HTTPS discovery reason", got)
				}
				if strings.Contains(got, decoySecret) {
					t.Fatalf("leaked secret in %q", got)
				}
			})
		}
	})

	t.Run("redirects are refused without following", func(t *testing.T) {
		var followed atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			followed.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(target.Close)

		httpsRedirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/moved?secret="+decoySecret, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(httpsRedirect.Close)

		opts := ProviderCheckOptions{RootCAs: serverRootPool(t, httpsRedirect)}
		got := CheckProvider(context.Background(), httpsRedirect.URL, opts)
		if got != "the provider redirected to a non-HTTPS address" {
			t.Fatalf("got %q, want non-HTTPS redirect reason", got)
		}
		if strings.Contains(got, decoySecret) {
			t.Fatalf("leaked secret in %q", got)
		}
		if followed.Load() != 0 {
			t.Fatalf("redirect target was requested %d times, want 0", followed.Load())
		}

		sameScheme := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/moved", http.StatusFound)
		}))
		t.Cleanup(sameScheme.Close)

		got = CheckProvider(context.Background(), sameScheme.URL, ProviderCheckOptions{})
		if got != "the provider redirected the request" {
			t.Fatalf("got %q, want redirect refused reason", got)
		}
		if followed.Load() != 0 {
			t.Fatalf("same-scheme redirect target was requested %d times, want 0", followed.Load())
		}
	})
}

func TestTimeoutCauseFormatting(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{time.Second, "the provider did not answer within 1 second"},
		{10 * time.Second, "the provider did not answer within 10 seconds"},
		{250 * time.Millisecond, "the provider did not answer within 250ms"},
	}
	for _, tc := range cases {
		if got := timeoutCause(tc.d); got != tc.want {
			t.Errorf("timeoutCause(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

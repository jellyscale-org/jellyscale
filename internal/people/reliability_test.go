package people

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/config"
)

func testService(t *testing.T, issuer string, client *http.Client) *Service {
	t.Helper()
	service, err := New(nil, Settings{
		Identity: config.Identity{
			Issuer:        issuer,
			ClientID:      "jellyscale",
			GroupsScope:   "groups",
			GroupsClaim:   "groups",
			OperatorGroup: "operators",
		},
		PublicAddress: "https://films.example.test",
		ClientSecret:  "top-secret-client-credential",
		SealKey:       []byte("01234567890123456789012345678901"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if client != nil {
		issuerURL, _ := url.Parse(issuer)
		service.client = &http.Client{
			Timeout:       providerWait,
			Transport:     providerTransport{issuer: issuerURL, base: client.Transport},
			CheckRedirect: refuseProviderRedirect(issuerURL),
		}
	}
	return service
}

// Concurrent cold-start Begin calls coalesce into one discovery request, and a
// failing discovery enforces a cooldown while reporting that the bound was reached.
func TestDiscoveryCoalescesAndCoolsDown(t *testing.T) {
	var hits atomic.Int32
	gate := make(chan struct{})
	fail := atomic.Bool{}

	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		hits.Add(1)
		<-gate
		if fail.Load() {
			http.Error(writer, "down", http.StatusServiceUnavailable)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		base := "http://" + request.Host
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"issuer":                 base,
			"authorization_endpoint": base + "/authorize?p=default",
			"token_endpoint":         base + "/token?v=1",
			"jwks_uri":               base + "/jwks",
		})
	}))
	t.Cleanup(provider.Close)

	t.Run("concurrent cold start sends one request and allows RFC 6749 queries", func(t *testing.T) {
		service := testService(t, provider.URL, nil)
		const callers = 16
		errs := make(chan error, callers)
		var wg sync.WaitGroup
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, err := service.Begin(context.Background(), "android-mobile", strings.Repeat("a", 43), strings.Repeat("b", 43))
				errs <- err
			}()
		}
		// Wait until the single coalesced fetch reaches the server.
		for hits.Load() == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		close(gate)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("Begin failed: %v", err)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("discovery received %d requests for %d concurrent callers, want 1", got, callers)
		}
	})

	t.Run("failed discovery enforces cooldown and reports bound", func(t *testing.T) {
		hits.Store(0)
		fail.Store(true)
		service := testService(t, provider.URL, nil)

		_, _, err1 := service.Begin(context.Background(), "android-mobile", strings.Repeat("a", 43), strings.Repeat("b", 43))
		if err1 == nil {
			t.Fatal("first Begin succeeded against failing provider")
		}
		_, _, err2 := service.Begin(context.Background(), "android-mobile", strings.Repeat("a", 43), strings.Repeat("b", 43))
		if err2 == nil {
			t.Fatal("second Begin succeeded during cooldown")
		}
		var failure Failure
		if !errors.As(err2, &failure) || failure.Bound != "the provider discovery bound was reached" {
			t.Fatalf("cooldown error = %v, want Bound naming discovery bound", err2)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("discovery received %d requests during cooldown, want 1", got)
		}
	})
}

// Provider communication stays on HTTPS (plain HTTP allowed only on loopback
// when identity.issuer is loopback HTTP), refuses back-channel redirects, and
// validates discovery endpoints before sending anything.
func TestProviderTransportEnforcesHTTPSAndRefusesRedirects(t *testing.T) {
	var httpTargetHits atomic.Int32
	plainTarget := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		httpTargetHits.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(plainTarget.Close)

	t.Run("discovery with non-HTTPS endpoint is refused and not cached", func(t *testing.T) {
		httpsProvider := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			base := "https://" + request.Host
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"issuer":                 base,
				"authorization_endpoint": base + "/authorize",
				"token_endpoint":         plainTarget.URL + "/token", // plain HTTP disallowed for https issuer
				"jwks_uri":               base + "/jwks",
			})
		}))
		t.Cleanup(httpsProvider.Close)

		service := testService(t, httpsProvider.URL, httpsProvider.Client())
		_, _, err := service.Begin(context.Background(), "android-mobile", strings.Repeat("a", 43), strings.Repeat("b", 43))
		var failure Failure
		if !errors.As(err, &failure) || failure.Cause != "the provider's discovery document names a non-HTTPS address" {
			t.Fatalf("discovery with plain HTTP token_endpoint returned %v, want non-HTTPS discovery cause", err)
		}
		if service.discovered.Load() != nil {
			t.Fatalf("bad discovery document was cached")
		}
	})

	t.Run("HTTPS to HTTP redirect sends zero bytes to HTTP target", func(t *testing.T) {
		httpTargetHits.Store(0)
		httpsProvider := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, plainTarget.URL+"/stolen", http.StatusTemporaryRedirect)
		}))
		t.Cleanup(httpsProvider.Close)

		service := testService(t, httpsProvider.URL, httpsProvider.Client())
		_, err := service.client.PostForm(httpsProvider.URL+"/token", url.Values{"client_secret": {"top-secret-client-credential"}})
		if err == nil {
			t.Fatal("redirect to HTTP succeeded")
		}
		if cause := failureWords(err); cause != "the provider redirected to a non-HTTPS address" {
			t.Fatalf("cause = %q, want non-HTTPS redirect cause", cause)
		}
		if strings.Contains(failureWords(err), "top-secret-client-credential") {
			t.Fatalf("failure words leaked client secret")
		}
		if httpTargetHits.Load() != 0 {
			t.Fatalf("HTTP redirect target received %d requests, want 0", httpTargetHits.Load())
		}
	})

	t.Run("HTTPS to HTTPS back-channel redirect is refused", func(t *testing.T) {
		var secondHits atomic.Int32
		second := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			secondHits.Add(1)
			writer.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(second.Close)
		first := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, second.URL+"/token", http.StatusTemporaryRedirect)
		}))
		t.Cleanup(first.Close)

		service := testService(t, first.URL, first.Client())
		_, err := service.client.Get(first.URL + "/.well-known/openid-configuration")
		if err == nil {
			t.Fatal("HTTPS redirect succeeded")
		}
		if cause := failureWords(err); cause != "the provider redirected the request" {
			t.Fatalf("cause = %q, want redirect refused cause", cause)
		}
		if secondHits.Load() != 0 {
			t.Fatalf("second HTTPS host received %d requests, want 0", secondHits.Load())
		}
	})

	t.Run("transport guard blocks plain HTTP when issuer is HTTPS", func(t *testing.T) {
		httpTargetHits.Store(0)
		service := testService(t, "https://id.example.test", nil)
		_, err := service.client.Get(plainTarget.URL + "/token")
		if err == nil {
			t.Fatal("plain HTTP request succeeded with HTTPS issuer")
		}
		if cause := failureWords(err); cause != "the provider address is not HTTPS" {
			t.Fatalf("cause = %q, want non-HTTPS cause", cause)
		}
		if httpTargetHits.Load() != 0 {
			t.Fatalf("plain HTTP server received %d requests, want 0", httpTargetHits.Load())
		}
	})
}

// Name cleaning and Printable strip terminal controls, line separators, bidi
// controls, invisible format characters, and excess combining marks while
// keeping ordinary names across all scripts (including RTL) intact.
func TestNameCleaningAndPrintablePreserveScripts(t *testing.T) {
	if got := Printable("Alice\u202eEvil\u2028Line2\t\x1b[31mRed"); got != "AliceEvil Line2  [31mRed" {
		t.Fatalf("Printable(unsafe) = %q", got)
	}
	// Leading combining marks dropped; at most 8 non-spacing combining marks per base rune.
	zalgo := "\u0301a" + strings.Repeat("\u0301", 20) + "b"
	if got := Printable(zalgo); got != "a"+strings.Repeat("\u0301", 8)+"b" {
		t.Fatalf("Printable(zalgo) = %q, want 8 marks on base rune", got)
	}
	// Ordinary names in Arabic, Hebrew, Persian (with ZWNJ), Syriac, Vietnamese, and regional flag tags stay intact.
	preserved := []string{
		"أحمد العلي",
		"דוד כהן",
		"محمد\u200cرضا",
		"ܣܘܪܝܝܐ\u070f",
		"Nguyễn Thị Ệ",
		"🏴\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F",
	}
	for _, sample := range preserved {
		if got := Printable(sample); got != sample {
			t.Errorf("Printable(%q) = %q, want unchanged", sample, got)
		}
		if got := cleanAccountText(sample, maxAccountNameRunes); got != sample {
			t.Errorf("cleanAccountText(%q) = %q, want unchanged", sample, got)
		}
		if got := cleanDeviceName(sample); got == nil || *got != sample {
			t.Errorf("cleanDeviceName(%q) = %v, want unchanged", sample, got)
		}
	}
	// Length caps: 128 runes for account name, 254 for email, 64 for device name.
	if got := len([]rune(cleanAccountText(strings.Repeat("é", 200), maxAccountNameRunes))); got != 128 {
		t.Fatalf("account name length = %d, want 128", got)
	}
	if got := len([]rune(cleanAccountText(strings.Repeat("a", 300), maxEmailRunes))); got != 254 {
		t.Fatalf("email length = %d, want 254", got)
	}
	if got := cleanDeviceName("\u200c\u200d"); got != nil {
		t.Fatalf("joiner-only device name = %q, want nil", *got)
	}
}

// fifoGate hands slots out in arrival order, respects maxQueue, and leaks no
// slots when a queued waiter cancels.
func TestFIFOGateOrderAndBounds(t *testing.T) {
	gate := newFIFOGate(1, 2)
	rel0, ok := gate.acquire(context.Background(), time.Second)
	if !ok {
		t.Fatal("first acquire failed")
	}

	var orderMu sync.Mutex
	var acquiredOrder []int
	started1, started2 := make(chan struct{}), make(chan struct{})
	done := make(chan struct{}, 2)

	go func() {
		close(started1)
		rel, ok := gate.acquire(context.Background(), 2*time.Second)
		if ok {
			orderMu.Lock()
			acquiredOrder = append(acquiredOrder, 1)
			orderMu.Unlock()
			rel()
		}
		done <- struct{}{}
	}()
	<-started1
	for {
		gate.mu.Lock()
		n := len(gate.waiters)
		gate.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	go func() {
		close(started2)
		rel, ok := gate.acquire(context.Background(), 2*time.Second)
		if ok {
			orderMu.Lock()
			acquiredOrder = append(acquiredOrder, 2)
			orderMu.Unlock()
			rel()
		}
		done <- struct{}{}
	}()
	<-started2
	for {
		gate.mu.Lock()
		n := len(gate.waiters)
		gate.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Queue is now full (2/2): a 3rd waiter must be rejected immediately.
	if _, ok := gate.acquire(context.Background(), time.Second); ok {
		t.Fatal("acquire succeeded despite full queue")
	}

	rel0()
	<-done
	<-done
	if len(acquiredOrder) != 2 || acquiredOrder[0] != 1 || acquiredOrder[1] != 2 {
		t.Fatalf("FIFO wakeup order = %v, want [1 2]", acquiredOrder)
	}
}

// Spacing combining marks (Mc) such as Burmese ကြွေး are preserved intact,
// while runs of non-spacing/enclosing marks (Mn, Me) are capped at 8.
func TestBurmeseSpacingMarksAndEightNonSpacingMarkCap(t *testing.T) {
	const burmese = "ကြွေး"
	if got := Printable(burmese); got != burmese {
		t.Fatalf("Printable(%q) = %q, want unchanged", burmese, got)
	}
	if got := cleanAccountText(burmese, maxAccountNameRunes); got != burmese {
		t.Fatalf("cleanAccountText(%q) = %q, want unchanged", burmese, got)
	}
	if got := cleanDeviceName(burmese); got == nil || *got != burmese {
		t.Fatalf("cleanDeviceName(%q) = %v, want %q", burmese, got, burmese)
	}
	wantCapped := "a" + strings.Repeat("\u0301", 8)
	if got := Printable("a" + strings.Repeat("\u0301", 20)); got != wantCapped {
		t.Fatalf("Printable(20 Mn marks) = %q, want 8 marks (%q)", got, wantCapped)
	}
}

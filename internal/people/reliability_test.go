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

// Concurrent cold-start Begin calls coalesce into one discovery request and
// allow valid RFC 6749 query parameters on provider endpoints.
func TestDiscoveryCoalescesAndAllowsEndpointQueries(t *testing.T) {
	var hits atomic.Int32
	gate := make(chan struct{})

	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		hits.Add(1)
		<-gate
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
	// Wait until the single coalesced fetch reaches the provider (hang bound only).
	deadline := time.Now().Add(30 * time.Second)
	for hits.Load() == 0 {
		if time.Now().After(deadline) {
			close(gate)
			t.Fatal("discovery fetch never reached provider")
		}
		time.Sleep(5 * time.Millisecond)
	}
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

// fifoGate hands slots out in arrival order, reports whether a caller waited,
// respects maxQueue, and leaks no slots when a queued waiter cancels.
func TestFIFOGateOrderAndBounds(t *testing.T) {
	gate := newFIFOGate(1, 2)
	rel0, ok, waited0 := gate.acquire(context.Background(), 30*time.Second)
	if !ok || waited0 {
		t.Fatalf("first acquire: ok=%v waited=%v, want true false", ok, waited0)
	}

	waitForQueued := func(want int) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			gate.mu.Lock()
			queued := len(gate.waiters)
			gate.mu.Unlock()
			if queued == want {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("gate never reached %d queued waiters", want)
	}

	var orderMu sync.Mutex
	var acquiredOrder []int
	started1, started2 := make(chan struct{}), make(chan struct{})
	done := make(chan struct{}, 2)

	go func() {
		close(started1)
		rel, acquired, waited := gate.acquire(context.Background(), 30*time.Second)
		if acquired && waited {
			orderMu.Lock()
			acquiredOrder = append(acquiredOrder, 1)
			orderMu.Unlock()
			rel()
		}
		done <- struct{}{}
	}()
	<-started1
	waitForQueued(1)

	go func() {
		close(started2)
		rel, acquired, waited := gate.acquire(context.Background(), 30*time.Second)
		if acquired && waited {
			orderMu.Lock()
			acquiredOrder = append(acquiredOrder, 2)
			orderMu.Unlock()
			rel()
		}
		done <- struct{}{}
	}()
	<-started2
	waitForQueued(2)

	// Queue is now full (2/2): a 3rd waiter must be rejected immediately.
	if _, acquired, _ := gate.acquire(context.Background(), 30*time.Second); acquired {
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

// Format characters (ZWJ, ZWNJ, U+206A, tag characters) neither reset the
// combining-mark count nor act as a base, and leading combining marks are
// dropped even after trimming joiners.
func TestFormatRunesCannotBypassCombiningMarkCapOrLeaveLeadingMarks(t *testing.T) {
	eight := strings.Repeat("\u0301", 8)
	bypass := "a" + eight + "\u200d" + eight + "\u200c" + eight + "\u206a" + eight + "\U000E0067" + eight + "\u200d" + eight + "\u200c" + eight
	if got := strings.Count(Printable(bypass), "\u0301"); got != 8 {
		t.Fatalf("Printable kept %d combining marks across format runes, want 8", got)
	}
	if got := strings.Count(cleanAccountText(bypass, maxAccountNameRunes), "\u0301"); got != 8 {
		t.Fatalf("cleanAccountText kept %d combining marks across format runes, want 8", got)
	}
	if dev := cleanDeviceName(bypass); dev == nil || strings.Count(*dev, "\u0301") != 8 {
		t.Fatalf("cleanDeviceName kept %v combining marks across format runes, want 8", dev)
	}

	leadingWithZWJ := "\u200d" + eight + "a"
	if got := Printable(leadingWithZWJ); strings.Contains(got, "\u0301") {
		t.Fatalf("Printable(%q) = %q, want leading marks dropped", leadingWithZWJ, got)
	}
	if got := cleanAccountText(leadingWithZWJ, maxAccountNameRunes); got != "a" {
		t.Fatalf("cleanAccountText(%q) = %q, want \"a\"", leadingWithZWJ, got)
	}
	if dev := cleanDeviceName(leadingWithZWJ); dev == nil || *dev != "a" {
		t.Fatalf("cleanDeviceName(%q) = %v, want \"a\"", leadingWithZWJ, dev)
	}
	if dev := cleanDeviceName("\u200d" + eight); dev != nil {
		t.Fatalf("cleanDeviceName(ZWJ + 8 marks) = %q, want nil", *dev)
	}
}

// Canceling while waiting in the provider exchange queue reports the reached
// bound rather than claiming the provider did not answer.
func TestQueuedCancelReportsBoundNotProvider(t *testing.T) {
	service := testService(t, "https://id.example.test", nil)
	releases := make([]func(), 0, exchangeConcurrency)
	for range exchangeConcurrency {
		release, ok, _ := service.exchangeGate.acquire(context.Background(), 30*time.Second)
		if !ok {
			t.Fatal("failed to fill exchangeGate")
		}
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	pending := Pending{State: "matched-state", Expires: time.Now().Add(time.Minute)}
	answer := url.Values{"state": {"matched-state"}, "code": {"provider-code"}}

	done := make(chan error, 1)
	go func() {
		_, _, err := service.Finish(ctx, pending, answer)
		done <- err
	}()

	deadline := time.Now().Add(30 * time.Second)
	queued := false
	for time.Now().Before(deadline) {
		service.exchangeGate.mu.Lock()
		waiting := len(service.exchangeGate.waiters)
		service.exchangeGate.mu.Unlock()
		if waiting == 1 {
			queued = true
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !queued {
		cancel()
		t.Fatal("Finish caller never entered exchangeGate queue")
	}
	cancel()

	err := <-done
	var failure Failure
	if !errors.As(err, &failure) {
		t.Fatalf("Finish error = %v, want Failure", err)
	}
	if failure.Cause == "the provider did not answer" {
		t.Fatalf("queued cancel lied with cause %q", failure.Cause)
	}
	if failure.Bound != "the provider sign-in bound was reached" {
		t.Fatalf("queued cancel Bound = %q, want %q", failure.Bound, "the provider sign-in bound was reached")
	}
}

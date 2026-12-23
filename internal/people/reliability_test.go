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

// Format characters (ZWJ, ZWNJ, U+206A) and stripped standalone tag
// characters neither reset the combining-mark count nor act as a base, and
// leading combining marks are dropped even after trimming joiners.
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

// Unicode Tag characters and U+180E are removed across every cleaning helper,
// except for the three RGI subdivision flags, and length truncation neither
// leaves trailing space/joiners nor splits a subdivision flag into dangling tags.
func TestInvisibleTagsAndPostCutTrimAcrossAllCleaners(t *testing.T) {
	stripped := []struct {
		name string
		in   string
		want string
	}{
		{"mongolian vowel separator", "A\u180eB", "AB"},
		{"language tag", "A\U000E0001B", "AB"},
		{"tag space and cancel", "A\U000E0020\U000E007FB", "AB"},
		{"arbitrary tag text", "A\U000E0068\U000E0069\U000E0064\U000E0065B", "AB"},
		{"non-RGI flag sequence", "A\U0001F3F4\U000E0067\U000E0062\U000E0078\U000E0078\U000E0078\U000E007FB", "A\U0001F3F4B"},
		{"hidden text after black flag", "A\U0001F3F4\U000E0068\U000E0069\U000E007FB", "A\U0001F3F4B"},
		{"unterminated subdivision flag", "A\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074", "A\U0001F3F4"},
		{"interleaved invisible inside flag", "\U0001F3F4\U000E0067\u200b\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F", "\U0001F3F4"},
		{"valid flag with trailing extra tag", flagScotland + "\U000E0068", flagScotland},
		{"valid flag with leading and trailing tags", "\U000E0001" + flagWales + "\u180e", flagWales},
	}
	for _, tc := range stripped {
		t.Run(tc.name, func(t *testing.T) {
			if got := Printable(tc.in); got != tc.want {
				t.Errorf("Printable(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if got := cleanAccountText(tc.in, maxAccountNameRunes); got != tc.want {
				t.Errorf("cleanAccountText(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if got, ok := profileName(tc.in); !ok || got != tc.want {
				t.Errorf("profileName(%q) = %q, %v; want %q, true", tc.in, got, ok, tc.want)
			}
			if got := cleanDeviceName(tc.in); got == nil || *got != tc.want {
				t.Errorf("cleanDeviceName(%q) = %v, want %q", tc.in, got, tc.want)
			}
		})
	}

	for _, flag := range []string{flagEngland, flagScotland, flagWales} {
		if got := Printable(flag); got != flag {
			t.Errorf("Printable(%q) = %q, want unchanged", flag, got)
		}
		if got := cleanAccountText(flag, maxAccountNameRunes); got != flag {
			t.Errorf("cleanAccountText(%q) = %q, want unchanged", flag, got)
		}
		if got := cleanDeviceName(flag); got == nil || *got != flag {
			t.Errorf("cleanDeviceName(%q) = %v, want unchanged", flag, got)
		}
	}

	// A kept RGI subdivision flag acts as a base rune and resets the combining-mark
	// counter, both at the start of a string and after a space.
	eight := strings.Repeat("\u0301", 8)
	flagMarks := []struct {
		name      string
		in        string
		printable string
		cleaned   string
	}{
		{"mark after leading flag", flagScotland + "\u0301", flagScotland + "\u0301", flagScotland + "\u0301"},
		{"mark after spaced flag", " " + flagScotland + "\u0301", " " + flagScotland + "\u0301", flagScotland + "\u0301"},
		{"eight marks before and after flag", "a" + eight + flagScotland + eight, "a" + eight + flagScotland + eight, "a" + eight + flagScotland + eight},
		{"excess marks after flag capped at eight", "a" + eight + flagScotland + eight + "\u0301", "a" + eight + flagScotland + eight, "a" + eight + flagScotland + eight},
	}
	for _, tc := range flagMarks {
		t.Run(tc.name, func(t *testing.T) {
			if got := Printable(tc.in); got != tc.printable {
				t.Errorf("Printable(%q) = %q, want %q", tc.in, got, tc.printable)
			}
			if got := cleanAccountText(tc.in, maxAccountNameRunes); got != tc.cleaned {
				t.Errorf("cleanAccountText(%q) = %q, want %q", tc.in, got, tc.cleaned)
			}
			if got, ok := profileName(tc.in); !ok || got != tc.cleaned {
				t.Errorf("profileName(%q) = %q, %v; want %q, true", tc.in, got, ok, tc.cleaned)
			}
			if got := cleanDeviceName(tc.in); got == nil || *got != tc.cleaned {
				t.Errorf("cleanDeviceName(%q) = %v, want %q", tc.in, got, tc.cleaned)
			}
		})
	}

	// Only invisible tag/MVS runes clean to empty/nil.
	for _, empty := range []string{"\u180e", "\U000E0001", "\U000E0020\U000E0067\U000E007F", "\u180e\U000E0001\u200b"} {
		if got := cleanAccountText(empty, maxAccountNameRunes); got != "" {
			t.Errorf("cleanAccountText(%q) = %q, want empty", empty, got)
		}
		if got, ok := profileName(empty); ok || got != "" {
			t.Errorf("profileName(%q) = %q, %v; want \"\", false", empty, got, ok)
		}
		if got := cleanDeviceName(empty); got != nil {
			t.Errorf("cleanDeviceName(%q) = %q, want nil", empty, *got)
		}
	}

	// Post-cut trailing space and joiner trimming applies to every bounded cleaner.
	for _, tc := range []struct {
		name  string
		limit int
		call  func(string) string
	}{
		{"account name", maxAccountNameRunes, func(s string) string { return cleanAccountText(s, maxAccountNameRunes) }},
		{"email", maxEmailRunes, func(s string) string { return cleanAccountText(s, maxEmailRunes) }},
		{"profile name", maxAccountNameRunes, func(s string) string {
			got, _ := profileName(s)
			return got
		}},
		{"device name", maxDeviceNameRunes, func(s string) string {
			got := cleanDeviceName(s)
			if got == nil {
				return ""
			}
			return *got
		}},
	} {
		t.Run("post-cut/"+tc.name, func(t *testing.T) {
			prefix := strings.Repeat("a", tc.limit-1)
			if got := tc.call(prefix + " bbb"); got != prefix {
				t.Errorf("%s trailing space cut = %q, want %q", tc.name, got, prefix)
			}
			if got := tc.call(prefix + "\u200dbbb"); got != prefix {
				t.Errorf("%s trailing joiner cut = %q, want %q", tc.name, got, prefix)
			}
			if got := tc.call(strings.Repeat("a", tc.limit-2) + " \u200dbbb"); got != strings.Repeat("a", tc.limit-2) {
				t.Errorf("%s trailing space+joiner cut = %q, want %d 'a's", tc.name, got, tc.limit-2)
			}
			// Cut at every offset across the 7-rune subdivision flag: offset 1 leaves
			// the black flag, offsets 2..6 drop the partial tag suffix back to the
			// black flag, and cutting immediately after offset 7 (with an extra rune
			// past the limit so cutRunes runs) keeps the full flag including U+E007F.
			for kept := 1; kept <= 6; kept++ {
				flagPrefix := strings.Repeat("a", tc.limit-kept)
				want := flagPrefix + "\U0001F3F4"
				if got := tc.call(flagPrefix + flagScotland); got != want {
					t.Errorf("%s cut keeping %d/7 flag runes = %q, want %q", tc.name, kept, got, want)
				}
			}
			fullPrefix := strings.Repeat("a", tc.limit-7)
			if got := tc.call(fullPrefix + flagScotland + "z"); got != fullPrefix+flagScotland {
				t.Errorf("%s cut after complete flag = %q, want full flag", tc.name, got)
			}
		})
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

package contract

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/config"
	"jellyscale/internal/people"
)

func testSignInServer(t *testing.T, publicAddress, issuer string) *Server {
	t.Helper()
	service, err := people.New(nil, people.Settings{
		Identity: config.Identity{
			Issuer:        issuer,
			ClientID:      "jellyscale",
			GroupsScope:   "groups",
			GroupsClaim:   "groups",
			OperatorGroup: "operators",
		},
		PublicAddress: publicAddress,
		ClientSecret:  "test-client-secret",
		SealKey:       []byte("01234567890123456789012345678901"),
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(&Dependencies{People: service, PublicAddress: publicAddress})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	return server
}

// Repeated query parameters in signIn, whether same-case or mixed-case, are
// always refused as invalid-request with no redirect and no cookie.
func TestSignInRejectsRepeatedQueryParameters(t *testing.T) {
	captureLog(t, io.Discard)
	challenge := strings.Repeat("a", 43)
	state := strings.Repeat("b", 43)
	server := testSignInServer(t, "https://films.example.test", "https://id.example.test")

	cases := map[string]string{
		"repeated app":               "app=android-mobile&app=apple-mobile&challenge=" + challenge + "&state=" + state,
		"mixed-case app":             "app=android-mobile&APP=bogus&challenge=" + challenge + "&state=" + state,
		"repeated challenge":         "app=android-mobile&challenge=" + challenge + "&challenge=bad&state=" + state,
		"mixed-case challenge":       "app=android-mobile&challenge=" + challenge + "&CHALLENGE=" + challenge + "&state=" + state,
		"repeated state":             "app=android-mobile&challenge=" + challenge + "&state=" + state + "&STATE=" + state,
		"repeated redirected":        "app=android-mobile&challenge=" + challenge + "&state=" + state + "&redirected=1&redirected=0",
		"mixed-case redirected":      "app=android-mobile&challenge=" + challenge + "&state=" + state + "&redirected=1&REDIRECTED=0",
		"missing app":                "challenge=" + challenge + "&state=" + state,
		"missing challenge":          "app=android-mobile&state=" + state,
	}
	for name, query := range cases {
		t.Run(name, func(t *testing.T) {
			for range 10 {
				recorder := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "https://films.example.test/api/v1/sign-in?"+query, nil)
				server.ServeHTTP(recorder, req)
				if recorder.Code != http.StatusBadRequest {
					t.Fatalf("status %d, want 400: %s", recorder.Code, recorder.Body.String())
				}
				var refusal struct {
					Reason string `json:"reason"`
				}
				if err := json.Unmarshal(recorder.Body.Bytes(), &refusal); err != nil || refusal.Reason != "invalid-request" {
					t.Fatalf("body %q, want invalid-request", recorder.Body.String())
				}
				if recorder.Header().Get("Location") != "" || len(recorder.Result().Cookies()) != 0 {
					t.Fatalf("got redirect %q and %d cookies, want neither", recorder.Header().Get("Location"), len(recorder.Result().Cookies()))
				}
			}
		})
	}
}

// signInReturn clears the pending cookie with the same Secure, SameSite=Lax,
// HttpOnly and Path attributes used when signIn sets it.
func TestSignInReturnClearsPendingCookieWithMatchingAttributes(t *testing.T) {
	captureLog(t, io.Discard)
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.NotFound(writer, request)
	}))
	t.Cleanup(issuer.Close)

	server := testSignInServer(t, "https://films.example.test", issuer.URL)
	// Seal a valid pending cookie via a loopback issuer first, then test clearing over https publicAddress.
	plainIssuer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/.well-known/openid-configuration" {
			writer.Header().Set("Content-Type", "application/json")
			base := "http://" + request.Host
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"issuer":                 base,
				"authorization_endpoint": base + "/authorize",
				"token_endpoint":         base + "/token",
				"jwks_uri":               base + "/jwks",
			})
			return
		}
		http.NotFound(writer, request)
	}))
	t.Cleanup(plainIssuer.Close)

	server = testSignInServer(t, "https://films.example.test", plainIssuer.URL)
	startRec := httptest.NewRecorder()
	startReq := httptest.NewRequest(http.MethodGet,
		"https://films.example.test/api/v1/sign-in?app=android-mobile&challenge="+strings.Repeat("a", 43)+"&state="+strings.Repeat("b", 43), nil)
	server.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusFound {
		t.Fatalf("signIn status %d, want 302: %s", startRec.Code, startRec.Body.String())
	}
	cookies := startRec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("signIn set %d cookies, want 1", len(cookies))
	}

	authLoc, err := url.Parse(startRec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	realState := authLoc.Query().Get("state")
	if realState == "" {
		t.Fatalf("authorize redirect missing state: %s", startRec.Header().Get("Location"))
	}

	retRec := httptest.NewRecorder()
	retReq := httptest.NewRequest(http.MethodGet, "https://films.example.test/api/v1/sign-in/return?error=access_denied&state="+url.QueryEscape(realState), nil)
	retReq.AddCookie(cookies[0])
	server.ServeHTTP(retRec, retReq)

	cleared := retRec.Result().Cookies()
	if len(cleared) != 1 {
		t.Fatalf("signInReturn set %d cookies, want 1", len(cleared))
	}
	got := cleared[0]
	if got.Name != pendingCookie || got.Path != pendingCookiePath || got.MaxAge != -1 || !got.HttpOnly || !got.Secure || got.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cleared cookie = %+v, want Path=%s MaxAge=-1 HttpOnly Secure SameSite=Lax", got, pendingCookiePath)
	}
}

// A createDevice request whose body stalls past ReadTimeout answers 408
// request-timed-out with action retry rather than invalid-request or hanging.
func TestCreateDeviceTimesOutStalledBodyWithRetry(t *testing.T) {
	captureLog(t, io.Discard)
	server := testSignInServer(t, "http://127.0.0.1:8080", "http://127.0.0.1:9090")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer, pool := NewHTTPServer(server, ServerLimits{
		ReadHeaderTimeout: 200 * time.Millisecond,
		ReadTimeout:       300 * time.Millisecond,
		WriteTimeout:      2 * time.Second,
	})
	go func() { _ = httpServer.Serve(pool.Wrap(listener)) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	conn, err := net.DialTimeout("tcp", listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	raw := fmt.Sprintf("POST /api/v1/devices HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"code\":", listener.Addr())
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("reading response after body timeout: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status %d, want 408: %s", resp.StatusCode, body)
	}
	var refusal struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
		Action  string `json:"action"`
	}
	if err := json.Unmarshal(body, &refusal); err != nil {
		t.Fatalf("invalid refusal JSON %q: %v", body, err)
	}
	if refusal.Service != "jellyscale" || refusal.Reason != "request-timed-out" || refusal.Action != "retry" {
		t.Fatalf("refusal = %+v, want request-timed-out with action retry", refusal)
	}
}

// Headers exceeding the 32 KiB enforced ceiling are refused with 431, while
// headers within the ceiling succeed.
func TestMaxHeaderBytesEnforces32KiBCeiling(t *testing.T) {
	captureLog(t, io.Discard)
	server := readyServer(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer, pool := NewHTTPServer(server, ServerLimits{})
	go func() { _ = httpServer.Serve(pool.Wrap(listener)) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	sendHeaderSize := func(size int, keepAlive bool) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+listener.Addr().String()+"/api", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Pad", strings.Repeat("a", size))
		transport := &http.Transport{DisableKeepAlives: !keepAlive}
		defer transport.CloseIdleConnections()
		resp, err := (&http.Client{Timeout: 5 * time.Second, Transport: transport}).Do(req)
		if err != nil {
			t.Fatalf("request with %d-byte header failed: %v", size, err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if got := sendHeaderSize(24<<10, false); got != http.StatusOK {
		t.Fatalf("24 KiB header: status %d, want 200", got)
	}
	if got := sendHeaderSize(33<<10, false); got != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("33 KiB header on fresh connection: status %d, want 431", got)
	}
	if got := sendHeaderSize(37<<10, true); got != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("37 KiB header on keep-alive connection: status %d, want 431", got)
	}
}

// At the connection cap, idle, pre-header, and unverified connections are
// evicted in priority order so new requests succeed, while verified signed-in
// requests in flight are never evicted.
func TestConnectionPoolEvictionOrderAndVerifiedProtection(t *testing.T) {
	captureLog(t, io.Discard)
	inFlight := make(chan struct{}, 2)
	releaseVerified := make(chan struct{})
	var releaseOnce sync.Once
	stopVerified := func() { releaseOnce.Do(func() { close(releaseVerified) }) }
	t.Cleanup(stopVerified)

	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		markConnPhase(request.Context(), phaseUnverified)
		switch request.URL.Path {
		case "/verified":
			markConnPhase(request.Context(), phaseVerified)
			inFlight <- struct{}{}
			<-releaseVerified
			writer.WriteHeader(http.StatusOK)
		case "/unverified-slow":
			// Hold open while reading body to simulate an unverified body stall.
			_, _ = io.Copy(io.Discard, request.Body)
			writer.WriteHeader(http.StatusOK)
		default:
			writer.WriteHeader(http.StatusOK)
		}
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer, pool := NewHTTPServer(handler, ServerLimits{
		MaxConns:          2,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
	})
	go func() { _ = httpServer.Serve(pool.Wrap(listener)) }()
	t.Cleanup(func() { _ = httpServer.Close() })
	addr := listener.Addr().String()

	// 1. Fill cap with two pre-header stalled connections; a new request must evict one and succeed.
	stall1, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer stall1.Close()
	stall2, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer stall2.Close()
	_, _ = io.WriteString(stall1, "GET /")
	_, _ = io.WriteString(stall2, "GET /")
	time.Sleep(50 * time.Millisecond)

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get("http://" + addr + "/ok")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("new request when cap filled with pre-header stalls: err=%v resp=%v", err, resp)
	}
	resp.Body.Close()

	// Verify stall1 (oldest pre-header) was evicted.
	_ = stall1.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1)
	if _, err := stall1.Read(buf); err == nil {
		t.Fatalf("expected oldest pre-header connection to be closed on eviction")
	}
	_ = stall2.Close()

	// 2. Fill cap with 2 verified requests in flight; a 3rd connection must be closed while both verified requests succeed.
	results := make(chan int, 2)
	for range 2 {
		go func() {
			r, err := client.Get("http://" + addr + "/verified")
			if err != nil {
				results <- 0
				return
			}
			r.Body.Close()
			results <- r.StatusCode
		}()
	}
	<-inFlight
	<-inFlight

	// Third connection arrives while all 2 slots are verified in flight.
	rejected, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err == nil {
		_ = rejected.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = io.WriteString(rejected, "GET /ok HTTP/1.1\r\nHost: x\r\n\r\n")
		_, readErr := rejected.Read(make([]byte, 16))
		rejected.Close()
		if readErr == nil {
			t.Fatalf("expected connection arriving when all slots are verified to be closed")
		}
	}

	stopVerified()
	for i := range 2 {
		if code := <-results; code != http.StatusOK {
			t.Fatalf("verified request %d returned status %d, want 200", i, code)
		}
	}
}

// A slow-link client delivering headers and body in small chunks with pauses
// inside the test deadlines completes cleanly alongside stalled connections.
func TestSlowChunkedRequestWithinDeadlinesSucceeds(t *testing.T) {
	captureLog(t, io.Discard)
	server := testSignInServer(t, "http://127.0.0.1:8080", "http://127.0.0.1:9090")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer, pool := NewHTTPServer(server, ServerLimits{
		MaxConns:          4,
		ReadHeaderTimeout: 500 * time.Millisecond,
		ReadTimeout:       1200 * time.Millisecond,
		WriteTimeout:      3 * time.Second,
	})
	go func() { _ = httpServer.Serve(pool.Wrap(listener)) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	// Open a stalled pre-header connection alongside the slow client.
	stalled, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	_, _ = io.WriteString(stalled, "GET /")

	conn, err := net.DialTimeout("tcp", listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	payload := `{"code":"bad","verifier":"bad"}`
	headers := fmt.Sprintf("POST /api/v1/devices HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", listener.Addr(), len(payload))
	// Send headers in two chunks with a controlled pause inside ReadHeaderTimeout.
	mid := len(headers) / 2
	if _, err := io.WriteString(conn, headers[:mid]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := io.WriteString(conn, headers[mid:]); err != nil {
		t.Fatal(err)
	}
	// Send body in two chunks with a controlled pause inside ReadTimeout.
	bmid := len(payload) / 2
	time.Sleep(50 * time.Millisecond)
	if _, err := io.WriteString(conn, payload[:bmid]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := io.WriteString(conn, payload[bmid:]); err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("slow chunked request failed: %v", err)
	}
	defer resp.Body.Close()
	// Body reached the handler intact (400 invalid-request because code/verifier are short, not 408 timeout).
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (body read cleanly within deadlines)", resp.StatusCode)
	}
}

// When the connection cap is filled with unverified connections, two newcomers
// arriving back to back both survive by evicting the oldest unverified
// connections rather than evicting each other.
func TestConnectionPoolSingleAgeEvictionProtectsNewcomersOverOlderUnverified(t *testing.T) {
	captureLog(t, io.Discard)
	enteredUnverified := make(chan struct{}, 3)
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		markConnPhase(request.Context(), phaseUnverified)
		if request.URL.Path == "/stall-body" {
			enteredUnverified <- struct{}{}
			_, _ = io.Copy(io.Discard, request.Body)
			writer.WriteHeader(http.StatusOK)
			return
		}
		writer.WriteHeader(http.StatusOK)
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer, pool := NewHTTPServer(handler, ServerLimits{
		MaxConns:          3,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
	})
	go func() { _ = httpServer.Serve(pool.Wrap(listener)) }()
	t.Cleanup(func() { _ = httpServer.Close() })
	addr := listener.Addr().String()

	// Fill all 3 slots with unverified stalled-body connections.
	unverified := make([]net.Conn, 3)
	for i := range 3 {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_, _ = io.WriteString(c, fmt.Sprintf("POST /stall-body HTTP/1.1\r\nHost: %s\r\nContent-Length: 100\r\n\r\n", addr))
		<-enteredUnverified
		unverified[i] = c
	}

	// Honest newcomer A arrives and pauses mid-headers (preHeader).
	connA, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connA.Close()
	_, _ = io.WriteString(connA, "GET /ok ")
	time.Sleep(30 * time.Millisecond)

	// Honest newcomer B arrives right after A. Must evict an older unverified
	// connection, never newcomer A.
	connB, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connB.Close()
	_, _ = io.WriteString(connB, fmt.Sprintf("GET /ok HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr))
	time.Sleep(30 * time.Millisecond)

	// Finish A's headers too; both A and B must succeed with 200 OK.
	_, _ = io.WriteString(connA, fmt.Sprintf("HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr))

	for label, c := range map[string]net.Conn{"A": connA, "B": connB} {
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("honest newcomer %s was dropped: %v", label, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("honest newcomer %s status %d, want 200", label, resp.StatusCode)
		}
	}
}

// A response write that stalls past WriteTimeout is logged via the counted
// logger.
func TestWriteTimeoutLogsCountedLine(t *testing.T) {
	captureLog(t, io.Discard)
	line := countedLine{before: "Failed a response write timed out in api: ", after: " in the last minute."}
	logMu.Lock()
	before := counts[line]
	logMu.Unlock()

	done := make(chan struct{})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer close(done)
		chunk := make([]byte, 64<<10)
		for range 128 {
			if _, err := writer.Write(chunk); err != nil {
				return
			}
			if flusher, ok := writer.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer, pool := NewHTTPServer(handler, ServerLimits{
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       2 * time.Second,
		WriteTimeout:      150 * time.Millisecond,
	})
	go func() { _ = httpServer.Serve(pool.Wrap(listener)) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	conn, err := net.DialTimeout("tcp", listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Send request and never read from conn so the server's TCP send buffer fills and WriteTimeout fires.
	_, _ = io.WriteString(conn, fmt.Sprintf("GET /big HTTP/1.1\r\nHost: %s\r\n\r\n", listener.Addr()))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not finish after WriteTimeout")
	}
	logMu.Lock()
	after := counts[line]
	logMu.Unlock()
	if after <= before {
		t.Fatalf("write timeout count did not increment (before=%d, after=%d)", before, after)
	}
}

// An unmatched signInReturn leaves the pending cookie intact, answers 400
// text/plain with no redirect, and records why for the operator.
func TestUnmatchedSignInReturnPreservesCookieAndExplainsWhy(t *testing.T) {
	captureLog(t, io.Discard)
	plainIssuer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/.well-known/openid-configuration" {
			writer.Header().Set("Content-Type", "application/json")
			base := "http://" + request.Host
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"issuer":                 base,
				"authorization_endpoint": base + "/authorize",
				"token_endpoint":         base + "/token",
				"jwks_uri":               base + "/jwks",
			})
			return
		}
		http.NotFound(writer, request)
	}))
	t.Cleanup(plainIssuer.Close)

	server := testSignInServer(t, "https://films.example.test", plainIssuer.URL)
	startRec := httptest.NewRecorder()
	startReq := httptest.NewRequest(http.MethodGet,
		"https://films.example.test/api/v1/sign-in?app=android-mobile&challenge="+strings.Repeat("a", 43)+"&state="+strings.Repeat("b", 43), nil)
	server.ServeHTTP(startRec, startReq)
	cookies := startRec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("signIn set %d cookies, want 1", len(cookies))
	}

	line := countedLine{before: "Failed the provider answer's state did not match the pending sign-in in signInReturn: ", after: " in the last minute."}
	logMu.Lock()
	before := counts[line]
	logMu.Unlock()

	retRec := httptest.NewRecorder()
	retReq := httptest.NewRequest(http.MethodGet, "https://films.example.test/api/v1/sign-in/return?state=unmatched-state&code=x", nil)
	retReq.AddCookie(cookies[0])
	server.ServeHTTP(retRec, retReq)

	if retRec.Code != http.StatusBadRequest {
		t.Fatalf("unmatched signInReturn status %d, want 400: %s", retRec.Code, retRec.Body.String())
	}
	if retRec.Header().Get("Location") != "" {
		t.Fatalf("unmatched signInReturn redirected to %q, want no redirect", retRec.Header().Get("Location"))
	}
	if len(retRec.Result().Cookies()) != 0 {
		t.Fatalf("unmatched signInReturn modified cookies (%v), want pending cookie left intact", retRec.Result().Cookies())
	}
	if strings.TrimSpace(retRec.Body.String()) != signInEndedLine {
		t.Fatalf("body = %q, want %q", retRec.Body.String(), signInEndedLine)
	}
	logMu.Lock()
	after := counts[line]
	logMu.Unlock()
	if after <= before {
		t.Fatalf("expected operator log cause for unmatched state (before=%d, after=%d)", before, after)
	}
}

// When the connection cap is full, an idle keep-alive connection is evicted
// before an older active unverified request (such as a signInReturn waiting on
// the provider).
func TestConnectionPoolEvictsIdleBeforeOlderActiveUnverified(t *testing.T) {
	captureLog(t, io.Discard)
	inFlight := make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/slow-unverified", func(writer http.ResponseWriter, request *http.Request) {
		markConnPhase(request.Context(), phaseUnverified)
		close(inFlight)
		<-release
		writer.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/fast", func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer, pool := NewHTTPServer(mux, ServerLimits{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		MaxConns:          2,
	})
	go func() { _ = httpServer.Serve(pool.Wrap(listener)) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	// Connection 1 (older): active unverified request waiting in flight.
	unverifiedResp := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get("http://" + listener.Addr().String() + "/slow-unverified")
		if err != nil {
			unverifiedResp <- err
			return
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			unverifiedResp <- fmt.Errorf("status %d", resp.StatusCode)
			return
		}
		unverifiedResp <- nil
	}()
	<-inFlight

	// Connection 2 (newer): finishes /fast and sits idle in keep-alive.
	idleConn, err := net.DialTimeout("tcp", listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idleConn.Close() }()
	if _, err := io.WriteString(idleConn, "GET /fast HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	idleReader := bufio.NewReader(idleConn)
	resp, err := http.ReadResponse(idleReader, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	// Wait until connection 2 enters phaseIdle.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pool.mu.Lock()
		idleCount := 0
		for c := range pool.conns {
			if connPhase(c.phase.Load()) == phaseIdle {
				idleCount++
			}
		}
		pool.mu.Unlock()
		if idleCount == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Connection 3 arrives: must evict newer idle connection 2, NOT older active unverified connection 1.
	client3 := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp3, err := client3.Get("http://" + listener.Addr().String() + "/fast")
	if err != nil {
		t.Fatalf("newcomer failed: %v", err)
	}
	_ = resp3.Body.Close()

	close(release)
	if err := <-unverifiedResp; err != nil {
		t.Fatalf("older active unverified request was evicted instead of newer idle socket: %v", err)
	}
}

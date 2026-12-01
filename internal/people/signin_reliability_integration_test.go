//go:build integration

package people_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// scriptedProvider extends fakeProvider's pattern with controllable /token and
// /userinfo handlers so checks can force exact overlaps, userinfo outages, and
// missing userinfo_endpoint discovery documents.
type scriptedProvider struct {
	t                 *testing.T
	URL               string
	key               *rsa.PrivateKey
	omitUserInfo      bool
	mu                sync.Mutex
	tokenHandler      func(writer http.ResponseWriter, request *http.Request)
	userInfoHandler   func(writer http.ResponseWriter, request *http.Request)
	tokenCalls        atomic.Int32
	inFlightTokens    atomic.Int32
	maxInFlightTokens atomic.Int32
}

func newScriptedProvider(t *testing.T, omitUserInfo bool) *scriptedProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &scriptedProvider{t: t, key: key, omitUserInfo: omitUserInfo}
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	p.URL = server.URL
	return p
}

func (p *scriptedProvider) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	switch request.URL.Path {
	case "/.well-known/openid-configuration":
		doc := map[string]any{
			"issuer":                                p.URL,
			"authorization_endpoint":                p.URL + "/authorize",
			"token_endpoint":                        p.URL + "/token",
			"jwks_uri":                              p.URL + "/jwks",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		}
		if !p.omitUserInfo {
			doc["userinfo_endpoint"] = p.URL + "/userinfo"
		}
		writeJSON(writer, doc)
	case "/jwks":
		fp := &fakeProvider{t: p.t, key: p.key}
		writeJSON(writer, fp.keys())
	case "/token":
		p.tokenCalls.Add(1)
		cur := p.inFlightTokens.Add(1)
		for {
			prev := p.maxInFlightTokens.Load()
			if cur <= prev || p.maxInFlightTokens.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer p.inFlightTokens.Add(-1)
		p.mu.Lock()
		handler := p.tokenHandler
		p.mu.Unlock()
		if handler == nil {
			http.Error(writer, "no token handler", http.StatusInternalServerError)
			return
		}
		handler(writer, request)
	case "/userinfo":
		p.mu.Lock()
		handler := p.userInfoHandler
		p.mu.Unlock()
		if handler == nil {
			http.Error(writer, "no userinfo handler", http.StatusInternalServerError)
			return
		}
		handler(writer, request)
	default:
		http.NotFound(writer, request)
	}
}

func (p *scriptedProvider) setTokenHandler(fn func(http.ResponseWriter, *http.Request)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokenHandler = fn
}

func (p *scriptedProvider) setUserInfoHandler(fn func(http.ResponseWriter, *http.Request)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.userInfoHandler = fn
}

func newScriptedDeployment(t *testing.T, issuerURL string) *deployment {
	t.Helper()
	db := servertest.NewDatabase(t)
	listen := fmt.Sprintf("127.0.0.1:%d", servertest.ClosedPort(t))
	deploy := &deployment{t: t, db: db, env: servertest.Env(db.Password), publicAddress: "http://" + listen, members: map[string][]string{}}
	deploy.lines = servertest.Settings(t, db, listen)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "publicAddress", deploy.publicAddress)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "identity.issuer", issuerURL)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "identity.operatorGroup", "operators")
	deploy.config = servertest.ConfigFile(t, deploy.lines)
	return deploy
}

func writeTokenResponse(t *testing.T, writer http.ResponseWriter, key *rsa.PrivateKey, issuer, subject, nonce, refresh string, groups []string, includeIDToken bool) {
	t.Helper()
	body := map[string]any{
		"access_token":  "access-" + refresh,
		"token_type":    "Bearer",
		"expires_in":    300,
		"refresh_token": refresh,
		"scope":         "openid profile email offline_access groups",
	}
	if includeIDToken {
		claims := idClaims(issuer, subject, nonce, time.Now().Add(5*time.Minute))
		if groups != nil {
			claims["groups"] = groups
		}
		body["id_token"] = signedToken(t, key, claims)
	}
	writeJSON(writer, body)
}

func completeScriptedSignIn(t *testing.T, base string, p *scriptedProvider, subject string, groups []string, deviceName string) string {
	t.Helper()
	ph := newPhone(t, base)
	start := ph.open()
	if start.status != http.StatusFound {
		t.Fatalf("signIn status %d: %s", start.status, start.body)
	}
	nonce := queryParam(t, start.location, "nonce")
	state := queryParam(t, start.location, "state")
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, p.key, p.URL, subject, nonce, "refresh-"+randomToken(t, 8), groups, true)
	})
	back := send(t, ph.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=auth-code&state="+url.QueryEscape(state), nil, nil)
	code := queryParam(t, back.location, "code")
	payload := map[string]any{"code": code, "verifier": ph.verifier}
	if deviceName != "" {
		payload["name"] = deviceName
	}
	created := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil, payload)
	if created.status != http.StatusCreated {
		t.Fatalf("createDevice status %d: %s", created.status, created.body)
	}
	return stringField(t, created.object(t), "credential")
}

// Under overlapping sign-ins and renewals, the newest answer learned from the
// provider wins on every device and replica: an earlier renewal finishing after
// a newer sign-in never restores revoked privileges, a later-learned answer on
// an older grant is kept, and genuinely overlapping disagreeing sign-ins trigger
// an immediate re-check that settles the status.
func TestOverlappingSignInsAndRenewalsKeepNewestOperatorStatus(t *testing.T) {
	t.Run("earlier renewal finishing after newer sign-in does not restore revoked operator status", func(t *testing.T) {
		p := newScriptedProvider(t, false)
		deploy := newScriptedDeployment(t, p.URL)
		base, proxy := deploy.servePublicThroughProxy()
		const subject = "op-subject-1"

		dev1 := completeScriptedSignIn(t, base, p, subject, []string{"operators"}, "")
		if got := me(t, base, dev1).object(t)["isOperator"]; got != true {
			t.Fatalf("initial isOperator = %v, want true", got)
		}

		// Queue an older-groups renewal and hold it before applyRenewalGroups takes lockAccount.
		p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
			writeTokenResponse(t, writer, p.key, p.URL, subject, "", "refresh-rot-1", []string{"operators"}, true)
		})
		held, release := holdStatement(t, proxy, "accounts WHERE id = $1 FOR UPDATE")
		deploy.makeChecksDue()
		awaitHeld(t, "renewal to pause before locking accounts", held)

		// While the renewal is paused, demote the user and complete a newer sign-in on Device 2.
		dev2 := completeScriptedSignIn(t, base, p, subject, []string{}, "")
		for label, cred := range map[string]string{"dev1": dev1, "dev2": dev2} {
			if got := me(t, base, cred).object(t)["isOperator"]; got != false {
				t.Fatalf("%s before releasing stale renewal: isOperator = %v, want false", label, got)
			}
		}

		release()
		waitFor(t, "held renewal to settle", deploy.checksSettled)
		for label, cred := range map[string]string{"dev1": dev1, "dev2": dev2} {
			if got := me(t, base, cred).object(t)["isOperator"]; got != false {
				t.Fatalf("%s after stale renewal finished: isOperator = %v, want false", label, got)
			}
		}
	})

	t.Run("later-learned retry on an older grant wins over an earlier sign-in", func(t *testing.T) {
		p := newScriptedProvider(t, false)
		deploy := newScriptedDeployment(t, p.URL)
		base, _ := deploy.serve()
		const subject = "op-subject-retry"

		dev1 := completeScriptedSignIn(t, base, p, subject, []string{"operators"}, "")
		if got := me(t, base, dev1).object(t)["isOperator"]; got != true {
			t.Fatalf("initial isOperator = %v, want true", got)
		}

		firstAttemptArrived := make(chan struct{})
		releaseFirst := make(chan struct{})
		var refreshAttempts atomic.Int32
		signInNonce := atomic.Pointer[string]{}

		p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
			_ = request.ParseForm()
			if request.PostForm.Get("grant_type") == "authorization_code" {
				n := *signInNonce.Load()
				writeTokenResponse(t, writer, p.key, p.URL, subject, n, "refresh-dev2", []string{"operators"}, true)
				return
			}
			attempt := refreshAttempts.Add(1)
			if attempt == 1 {
				close(firstAttemptArrived)
				<-releaseFirst
				// Fail attempt 1 with 503 so renew retries within grace with a fresh start order.
				http.Error(writer, "transient", http.StatusServiceUnavailable)
				return
			}
			// Attempt 2 runs strictly after Device 2 signed in, learning demotion.
			writeTokenResponse(t, writer, p.key, p.URL, subject, "", "refresh-rot-2", []string{}, true)
		})

		deploy.makeChecksDue()
		awaitHeld(t, "first renewal attempt on Grant 1", firstAttemptArrived)

		// Sign in Device 2 (creating a newer Grant 2 with operators) while Grant 1's attempt 1 is in flight.
		ph2 := newPhone(t, base)
		start2 := ph2.open()
		n2 := queryParam(t, start2.location, "nonce")
		s2 := queryParam(t, start2.location, "state")
		signInNonce.Store(&n2)
		back2 := send(t, ph2.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=auth2&state="+url.QueryEscape(s2), nil, nil)
		dev2 := stringField(t, ph2.exchange(queryParam(t, back2.location, "code")).object(t), "credential")
		if got := me(t, base, dev2).object(t)["isOperator"]; got != true {
			t.Fatalf("dev2 isOperator = %v, want true", got)
		}

		// Release attempt 1 -> fails 503 -> Grant 1 retries strictly after Device 2 signed in and learns [].
		close(releaseFirst)
		waitFor(t, "Grant 1 retry to apply newer groups", func() bool {
			return refreshAttempts.Load() >= 2 && me(t, base, dev1).object(t)["isOperator"] == false
		})
		if got := me(t, base, dev2).object(t)["isOperator"]; got != false {
			t.Fatalf("dev2 after Grant 1 retry: isOperator = %v, want false", got)
		}
	})

	t.Run("overlapping disagreeing sign-ins schedule immediate re-check and settle", func(t *testing.T) {
		p := newScriptedProvider(t, false)
		deploy := newScriptedDeployment(t, p.URL)
		base, _ := deploy.serve()
		const subject = "op-subject-overlap"

		// Make the account exist first so both overlapping sign-ins update the same row.
		dev0 := completeScriptedSignIn(t, base, p, subject, []string{"operators"}, "")

		phA := newPhone(t, base)
		startA := phA.open()
		nonceA, stateA := queryParam(t, startA.location, "nonce"), queryParam(t, startA.location, "state")

		phB := newPhone(t, base)
		startB := phB.open()
		nonceB, stateB := queryParam(t, startB.location, "nonce"), queryParam(t, startB.location, "state")

		aAtProvider := make(chan struct{})
		releaseA := make(chan struct{})
		var refreshSeen atomic.Int32
		p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
			_ = request.ParseForm()
			if request.PostForm.Get("grant_type") == "refresh_token" {
				refreshSeen.Add(1)
				// Authoritative post-overlap state: demoted.
				writeTokenResponse(t, writer, p.key, p.URL, subject, "", "refresh-settled", []string{}, true)
				return
			}
			switch request.PostForm.Get("code") {
			case "code-A":
				close(aAtProvider)
				<-releaseA
				writeTokenResponse(t, writer, p.key, p.URL, subject, nonceA, "refresh-A", []string{"operators"}, true)
			case "code-B":
				writeTokenResponse(t, writer, p.key, p.URL, subject, nonceB, "refresh-B", []string{}, true)
			}
		})

		doneA := make(chan reply, 1)
		go func() {
			doneA <- send(t, phA.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=code-A&state="+url.QueryEscape(stateA), nil, nil)
		}()
		awaitHeld(t, "Sign-in A to reach provider", aAtProvider)

		// Sign-in B starts and completes entirely inside Sign-in A's provider interval.
		backB := send(t, phB.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=code-B&state="+url.QueryEscape(stateB), nil, nil)
		_ = queryParam(t, backB.location, "code")

		// Release Sign-in A -> overlapping intervals disagree -> schedules immediate re-check.
		close(releaseA)
		backA := <-doneA
		_ = queryParam(t, backA.location, "code")

		waitFor(t, "immediate re-check after overlapping disagreeing sign-ins to settle", func() bool {
			return refreshSeen.Load() >= 1 && deploy.checksSettled() && deploy.checkOf(subject) == "ok"
		})
		if got := me(t, base, dev0).object(t)["isOperator"]; got != false {
			t.Fatalf("after overlap re-check settled: isOperator = %v, want false", got)
		}
	})
}

// When operatorGroup is set and a renewal cannot confirm groups (failing
// userinfo, or a provider with no userinfo_endpoint omitting groups on refresh),
// the rotated refresh token and last known operator status are kept, the grant
// retries in 5 minutes, a warning is logged, and account list reports
// unconfirmed operator status until confirmed.
func TestUnconfirmedOperatorStatusIsKeptAndReported(t *testing.T) {
	t.Run("failing userinfo keeps status and reports unconfirmed until recovery", func(t *testing.T) {
		p := newScriptedProvider(t, false)
		deploy := newScriptedDeployment(t, p.URL)
		base, process := deploy.serve()
		const subject = "op-userinfo-fail"

		cred := completeScriptedSignIn(t, base, p, subject, []string{"operators"}, "")
		if got := me(t, base, cred).object(t)["isOperator"]; got != true {
			t.Fatalf("initial isOperator = %v, want true", got)
		}

		// Renewal returns no id_token (normal in OIDC), so server falls back to /userinfo which fails 500.
		var userInfoHits atomic.Int32
		userInfoFailing := atomic.Bool{}
		userInfoFailing.Store(true)
		p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
			writeTokenResponse(t, writer, p.key, p.URL, subject, "", "refresh-rot-"+fmt.Sprint(p.tokenCalls.Load()), nil, false)
		})
		p.setUserInfoHandler(func(writer http.ResponseWriter, request *http.Request) {
			userInfoHits.Add(1)
			if userInfoFailing.Load() {
				http.Error(writer, "userinfo down", http.StatusInternalServerError)
				return
			}
			writeJSON(writer, map[string]any{"sub": subject, "groups": []string{}})
		})

		deploy.makeChecksDue()
		waitFor(t, "renewal with failing userinfo to settle as unconfirmed", func() bool {
			return userInfoHits.Load() >= 1 && deploy.checksSettled() &&
				strings.HasPrefix(deploy.checkOf(subject), "unconfirmed since ") &&
				strings.HasSuffix(deploy.checkOf(subject), " (operator status)")
		})
		if got := me(t, base, cred).object(t)["isOperator"]; got != true {
			t.Fatalf("while groups unconfirmed: isOperator = %v, want true (last known kept)", got)
		}
		if !strings.Contains(process.Out().String(), "Could not confirm operator status at the provider; keeping the last known answer") {
			t.Fatalf("expected warning log for unconfirmed operator status:\n%s", process.Out().String())
		}

		// Recover userinfo -> demotion applies and check returns to ok.
		userInfoFailing.Store(false)
		deploy.makeChecksDue()
		waitFor(t, "userinfo recovery to confirm demotion and report ok", func() bool {
			return userInfoHits.Load() >= 2 && deploy.checksSettled() && deploy.checkOf(subject) == "ok"
		})
		if got := me(t, base, cred).object(t)["isOperator"]; got != false {
			t.Fatalf("after userinfo recovery: isOperator = %v, want false", got)
		}
	})

	t.Run("provider with no userinfo endpoint omitting groups on refresh reports unconfirmed", func(t *testing.T) {
		p := newScriptedProvider(t, true)
		deploy := newScriptedDeployment(t, p.URL)
		base, _ := deploy.serve()
		const subject = "op-no-userinfo"

		cred := completeScriptedSignIn(t, base, p, subject, []string{"operators"}, "")
		before := p.tokenCalls.Load()
		p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
			writeTokenResponse(t, writer, p.key, p.URL, subject, "", "refresh-rot-no-ui", nil, false)
		})
		deploy.makeChecksDue()
		waitFor(t, "refresh without groups or userinfo to report unconfirmed", func() bool {
			return p.tokenCalls.Load() > before && deploy.checksSettled() &&
				strings.HasPrefix(deploy.checkOf(subject), "unconfirmed since ") &&
				strings.HasSuffix(deploy.checkOf(subject), " (operator status)")
		})
		if got := me(t, base, cred).object(t)["isOperator"]; got != true {
			t.Fatalf("while groups unconfirmed: isOperator = %v, want true", got)
		}
	})
}

// Each pending sign-in is single-use across replicas, oversized provider codes
// are rejected before calling the provider, and concurrent sign-in exchanges
// stay within the 8-in-flight bound with operator reporting.
func TestSingleUsePendingSignInAndBoundedProviderExchanges(t *testing.T) {
	p := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, p.URL)
	base1, proc1 := deploy.serve()
	base2, _ := deploy.replica()

	// 1. Single-use pending sign-in across two replicas.
	ph := newPhone(t, base1)
	start := ph.open()
	nonce, state := queryParam(t, start.location, "nonce"), queryParam(t, start.location, "state")
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, p.key, p.URL, "user-single-use", nonce, "refresh-single", []string{}, true)
	})
	// Capture the sealed pending cookie to replay against replica 2.
	parsedBase1, _ := url.Parse(base1 + "/api/v1/sign-in/return")
	cookies := ph.browser.Jar.Cookies(parsedBase1)
	if len(cookies) != 1 {
		t.Fatalf("expected 1 pending cookie, got %d", len(cookies))
	}
	cookieHeader := map[string]string{"Cookie": cookies[0].Name + "=" + cookies[0].Value}

	first := send(t, appClient, http.MethodGet, base1+"/api/v1/sign-in/return?code=ok-code&state="+url.QueryEscape(state), cookieHeader, nil)
	_ = queryParam(t, first.location, "code")
	callsAfterFirst := p.tokenCalls.Load()

	replay := send(t, appClient, http.MethodGet, base2+"/api/v1/sign-in/return?code=ok-code&state="+url.QueryEscape(state), cookieHeader, nil)
	if reason := queryParam(t, replay.location, "reason"); reason != "sign-in-ended" {
		t.Fatalf("cross-replica replay reason = %q, want sign-in-ended: %s", reason, replay.location)
	}
	if got := p.tokenCalls.Load(); got != callsAfterFirst {
		t.Fatalf("replayed pending sign-in triggered %d provider calls, want 0", got-callsAfterFirst)
	}

	// 2. Oversized provider code (>4096 bytes) sends 0 requests to provider.
	phBig := newPhone(t, base1)
	startBig := phBig.open()
	stateBig := queryParam(t, startBig.location, "state")
	bigCode := strings.Repeat("c", 4097)
	bigResp := send(t, phBig.browser, http.MethodGet, base1+"/api/v1/sign-in/return?code="+bigCode+"&state="+url.QueryEscape(stateBig), nil, nil)
	if reason := queryParam(t, bigResp.location, "reason"); reason != "sign-in-ended" {
		t.Fatalf("oversized code reason = %q, want sign-in-ended: %s", reason, bigResp.location)
	}
	if got := p.tokenCalls.Load(); got != callsAfterFirst {
		t.Fatalf("oversized code triggered %d provider calls, want 0", got-callsAfterFirst)
	}

	// 3. Concurrent exchanges stay within 8 in-flight, overflow gets too-busy and logs the bound.
	releaseGate := make(chan struct{})
	var eightArrived sync.Once
	allEight := make(chan struct{})
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		if p.inFlightTokens.Load() >= 8 {
			eightArrived.Do(func() { close(allEight) })
		}
		<-releaseGate
		http.Error(writer, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	})

	// Mint 26 distinct pending sign-ins (8 in-flight + 16 queue + 2 immediate overflows).
	const total = 26
	type pendingReq struct {
		browser *http.Client
		state   string
	}
	pendingReqs := make([]pendingReq, total)
	for i := range total {
		phone := newPhone(t, base1)
		st := phone.open()
		pendingReqs[i] = pendingReq{browser: phone.browser, state: queryParam(t, st.location, "state")}
	}
	results := make(chan string, total)
	for i := range total {
		req := pendingReqs[i]
		go func() {
			r := send(t, req.browser, http.MethodGet, base1+"/api/v1/sign-in/return?code=slow&state="+url.QueryEscape(req.state), nil, nil)
			results <- queryParam(t, r.location, "reason")
		}()
	}
	awaitHeld(t, "8 concurrent exchanges to reach provider", allEight)

	// Wait until overflow requests return too-busy, then release the 8 in-flight exchanges.
	tooBusyCount := 0
	for range 2 {
		reason := <-results
		if reason == "too-busy" {
			tooBusyCount++
		}
	}
	close(releaseGate)
	for range total - 2 {
		if <-results == "too-busy" {
			tooBusyCount++
		}
	}
	if maxSeen := p.maxInFlightTokens.Load(); maxSeen > 8 {
		t.Fatalf("provider saw %d simultaneous exchanges, want <= 8", maxSeen)
	}
	if tooBusyCount == 0 {
		t.Fatalf("expected overflow exchanges to receive too-busy, got 0")
	}
	awaitLines(t, proc1, "Failed the provider sign-in bound was reached in signInReturn")
}

// Operator account commands accept account IDs in any letter case, reject
// non-UUID shapes without matching anything, and display names safely across
// all scripts (including RTL) without breaking columns or lines.
func TestOperatorAccountCommandsAcceptAnyCaseUUIDAndDisplaySafeNames(t *testing.T) {
	p := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, p.URL)
	base, _ := deploy.serve()

	// User 1: unsafe control/bidi/line-break/zalgo name & device name.
	ph1 := newPhone(t, base)
	start1 := ph1.open()
	n1, s1 := queryParam(t, start1.location, "nonce"), queryParam(t, start1.location, "state")
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		claims := idClaims(p.URL, "user-unsafe", n1, time.Now().Add(5*time.Minute))
		claims["name"] = "Alice\u202eEvil\u2028Line2\t\x1b[31m" + strings.Repeat("\u0301", 10)
		claims["groups"] = []string{}
		writeJSON(writer, map[string]any{
			"access_token": "acc-1", "token_type": "Bearer", "expires_in": 300,
			"refresh_token": "ref-1", "scope": "openid profile email offline_access groups",
			"id_token": signedToken(t, p.key, claims),
		})
	})
	back1 := send(t, ph1.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=c1&state="+url.QueryEscape(s1), nil, nil)
	created1 := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil, map[string]any{
		"code": queryParam(t, back1.location, "code"), "verifier": ph1.verifier,
		"name": "Pixel\u202e8\u2028Bad",
	})
	if created1.status != http.StatusCreated {
		t.Fatalf("createDevice 1 status %d: %s", created1.status, created1.body)
	}
	dev1ID := stringField(t, created1.object(t)["device"].(map[string]any), "id")

	// User 2: ordinary Arabic name and Persian (ZWNJ) + Burmese (ကြွေး) device name.
	ph2 := newPhone(t, base)
	start2 := ph2.open()
	n2, s2 := queryParam(t, start2.location, "nonce"), queryParam(t, start2.location, "state")
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		claims := idClaims(p.URL, "user-rtl", n2, time.Now().Add(5*time.Minute))
		claims["name"] = "أحمد العلي ကြွေး"
		claims["groups"] = []string{}
		writeJSON(writer, map[string]any{
			"access_token": "acc-2", "token_type": "Bearer", "expires_in": 300,
			"refresh_token": "ref-2", "scope": "openid profile email offline_access groups",
			"id_token": signedToken(t, p.key, claims),
		})
	})
	back2 := send(t, ph2.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=c2&state="+url.QueryEscape(s2), nil, nil)
	created2 := send(t, appClient, http.MethodPost, base+"/api/v1/devices", nil, map[string]any{
		"code": queryParam(t, back2.location, "code"), "verifier": ph2.verifier,
		"name": "محمد\u200cرضا ကြွေး",
	})
	if created2.status != http.StatusCreated {
		t.Fatalf("createDevice 2 status %d: %s", created2.status, created2.body)
	}

	// Verify account list output safety and RTL/Burmese preservation.
	rowUnsafe := deploy.accountOf("user-unsafe")
	if strings.ContainsAny(rowUnsafe["name"], "\u202e\u2028\t\x1b") {
		t.Fatalf("unsafe characters leaked into account list name: %q", rowUnsafe["name"])
	}
	rowRTL := deploy.accountOf("user-rtl")
	if rowRTL["name"] != "أحمد العلي ကြွေး" {
		t.Fatalf("Arabic+Burmese account name = %q, want %q", rowRTL["name"], "أحمد العلي ကြွေး")
	}

	// Verify uppercase account ID works across every operator account command.
	upper1 := strings.ToUpper(rowUnsafe["id"])
	upper2 := strings.ToUpper(rowRTL["id"])

	out, code := deploy.operate("account", "devices", "--account", upper2)
	if code != 0 || !strings.Contains(out, "محمد\u200cرضا ကြွေး") {
		t.Fatalf("account devices with uppercase UUID: exit %d, out %q", code, out)
	}
	out, code = deploy.operate("account", "devices", "--account", upper1)
	if code != 0 || strings.ContainsAny(out, "\u202e\u2028") {
		t.Fatalf("account devices for unsafe name: exit %d, out %q", code, out)
	}
	if out, code := deploy.operate("account", "sign-out", "--account", upper1, "--device", strings.ToUpper(dev1ID)); code != 0 {
		t.Fatalf("account sign-out --device with uppercase account/device UUIDs: exit %d: %s", code, out)
	}
	if out, code := deploy.operate("account", "sign-out", "--account", upper2, "--all"); code != 0 {
		t.Fatalf("account sign-out --all with uppercase UUID: exit %d: %s", code, out)
	}
	if out, code := deploy.operate("account", "off", "--account", upper1); code != 0 {
		t.Fatalf("account off with uppercase UUID: exit %d: %s", code, out)
	}
	if out, code := deploy.operate("account", "on", "--account", upper1); code != 0 {
		t.Fatalf("account on with uppercase UUID: exit %d: %s", code, out)
	}
	if out, code := deploy.operate("account", "off", "--account", "not-a-uuid"); code != 1 || !strings.Contains(out, "Not done: no account has that id.") {
		t.Fatalf("account off with invalid UUID: exit %d: %q", code, out)
	}
}

// Holding all 4 createDevice DB slots causes a 5th createDevice to answer 429
// too-busy (retry) while signed-in requests continue answering 200 OK.
func TestCreateDeviceBoundLeavesSignedInViewersResponsive(t *testing.T) {
	p := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, p.URL)
	base, _ := deploy.serve()

	viewerCred := completeScriptedSignIn(t, base, p, "viewer-signed-in", []string{}, "")

	// Mint 5 codes ready for createDevice (each for its own account).
	type readyCode struct {
		ph   *phone
		code string
	}
	codes := make([]readyCode, 5)
	for i := range 5 {
		ph := newPhone(t, base)
		st := ph.open()
		n, s := queryParam(t, st.location, "nonce"), queryParam(t, st.location, "state")
		p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
			writeTokenResponse(t, writer, p.key, p.URL, fmt.Sprintf("user-cd-%d", i), n, fmt.Sprintf("ref-cd-%d", i), []string{}, true)
		})
		back := send(t, ph.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=cd&state="+url.QueryEscape(s), nil, nil)
		codes[i] = readyCode{ph: ph, code: queryParam(t, back.location, "code")}
	}

	// Lock the first 4 accounts in Postgres so 4 concurrent createDevice calls
	// hold all 4 createDevice DB slots without blocking viewer-signed-in.
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	tx, err := conn.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SELECT 1 FROM accounts WHERE subject IN ('user-cd-0','user-cd-1','user-cd-2','user-cd-3') FOR UPDATE`); err != nil {
		t.Fatal(err)
	}

	done := make(chan int, 4)
	for i := range 4 {
		c := codes[i]
		go func() {
			done <- c.ph.exchange(c.code).status
		}()
	}
	servertest.WaitUntil(t, "4 createDevice DB transactions waiting on account locks", func() bool {
		return deploy.count(`select count(*)::text from pg_stat_activity where datname = current_database()
			and wait_event_type = 'Lock' and query like '%sign_in_codes%'`) == 4
	})

	// Signed-in requests must still answer 200 OK immediately while all 4 createDevice slots are busy.
	if got := me(t, base, viewerCred); got.status != http.StatusOK {
		t.Fatalf("signed-in me while createDevice bound is full: status %d, want 200: %s", got.status, got.body)
	}
	if got := send(t, appClient, http.MethodGet, base+"/api/v1/devices", bearer(viewerCred), nil); got.status != http.StatusOK {
		t.Fatalf("signed-in listDevices while createDevice bound is full: status %d, want 200: %s", got.status, got.body)
	}

	// 5th createDevice exceeds the 4-slot DB cap and 500ms wait -> 429 too-busy (retry).
	fifth := codes[4].ph.exchange(codes[4].code)
	if fifth.status != http.StatusTooManyRequests || fifth.object(t)["reason"] != "too-busy" || fifth.object(t)["action"] != "retry" {
		t.Fatalf("5th createDevice: status %d, body %s; want 429 too-busy retry", fifth.status, fifth.body)
	}

	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		if st := <-done; st != http.StatusCreated {
			t.Fatalf("held createDevice %d returned status %d, want 201", i, st)
		}
	}
}

// An older renewal finishing while groups_recheck is true keeps the grant due
// and unconfirmed rather than scheduling +1h and clearing unconfirmed status.
func TestOlderRenewalDoesNotClearPendingGroupsRecheck(t *testing.T) {
	p := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, p.URL)
	base, proxy := deploy.servePublicThroughProxy()
	const subject = "op-recheck-keep"

	_ = completeScriptedSignIn(t, base, p, subject, []string{"operators"}, "")

	// Queue an older renewal and hold it before applyRenewalGroups takes lockAccount.
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, p.key, p.URL, subject, "", "refresh-older-rot", []string{"operators"}, true)
	})
	held, release := holdStatement(t, proxy, "accounts WHERE id = $1 FOR UPDATE")
	deploy.makeChecksDue()
	awaitHeld(t, "older renewal paused before locking account", held)

	// While the older renewal is paused, run two overlapping disagreeing sign-ins
	// so accounts.groups_recheck becomes true and the grant is marked due & unconfirmed.
	phA, phB := newPhone(t, base), newPhone(t, base)
	startA, startB := phA.open(), phB.open()
	nA, sA := queryParam(t, startA.location, "nonce"), queryParam(t, startA.location, "state")
	nB, sB := queryParam(t, startB.location, "nonce"), queryParam(t, startB.location, "state")
	aAtProvider, releaseA := make(chan struct{}), make(chan struct{})
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		_ = request.ParseForm()
		switch request.PostForm.Get("code") {
		case "ov-A":
			close(aAtProvider)
			<-releaseA
			writeTokenResponse(t, writer, p.key, p.URL, subject, nA, "ref-ov-A", []string{"operators"}, true)
		case "ov-B":
			writeTokenResponse(t, writer, p.key, p.URL, subject, nB, "ref-ov-B", []string{}, true)
		default:
			writeTokenResponse(t, writer, p.key, p.URL, subject, "", "ref-recheck", []string{}, true)
		}
	})
	doneA := make(chan reply, 1)
	go func() {
		doneA <- send(t, phA.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=ov-A&state="+url.QueryEscape(sA), nil, nil)
	}()
	awaitHeld(t, "Sign-in A to reach provider", aAtProvider)
	_ = queryParam(t, send(t, phB.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=ov-B&state="+url.QueryEscape(sB), nil, nil).location, "code")
	close(releaseA)
	_ = queryParam(t, (<-doneA).location, "code")

	if got := deploy.checkOf(subject); !strings.HasPrefix(got, "unconfirmed since ") {
		t.Fatalf("after disagreeing overlap: check = %q, want unconfirmed since ...", got)
	}

	// Release the older renewal (endOrder < curStart) and wait for its periodic
	// check pass to commit and finish before asserting.
	release()
	deploy.awaitPassOver()

	if deploy.checksSettled() {
		t.Fatalf("older renewal postponed check_at while groups_recheck was true (checksSettled=true, want grant still due)")
	}
	if got := deploy.checkOf(subject); !strings.HasPrefix(got, "unconfirmed since ") {
		t.Fatalf("older renewal cleared unconfirmed status while groups_recheck was true: check = %q", got)
	}
}

// Even if the last provider grant ended while a newer sign-in's code is pending,
// a strictly newer renewal answer still updates accounts.groups.
func TestRenewalUpdatesAccountsWhenLastGrantEndedWithPendingCode(t *testing.T) {
	p := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, p.URL)
	base, proxy := deploy.servePublicThroughProxy()
	const subject = "op-ended-grant"

	dev1 := completeScriptedSignIn(t, base, p, subject, []string{"operators"}, "")

	// Mint a pending sign-in code (without calling createDevice yet) BEFORE the renewal starts.
	ph2 := newPhone(t, base)
	start2 := ph2.open()
	n2, s2 := queryParam(t, start2.location, "nonce"), queryParam(t, start2.location, "state")
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, p.key, p.URL, subject, n2, "ref-pending-2", []string{"operators"}, true)
	})
	back2 := send(t, ph2.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=p2&state="+url.QueryEscape(s2), nil, nil)
	code2 := queryParam(t, back2.location, "code")
	servertest.RunSQL(t, deploy.db.Name, "update sign_in_codes set expires_at = now() + interval '10 minutes'")

	// Start renewal of Grant 1 learning demotion ([]), hold before lockAccount.
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, p.key, p.URL, subject, "", "ref-rot-demote", []string{}, true)
	})
	held, release := holdStatement(t, proxy, "accounts WHERE id = $1 FOR UPDATE")
	deploy.makeChecksDue()
	awaitHeld(t, "renewal to pause before lockAccount", held)

	// Sign out Device 1 (deletes the last provider_grants row), leaving only code2 pending.
	if out := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(dev1), nil); out.status != http.StatusNoContent {
		t.Fatalf("sign-out dev1: status %d", out.status)
	}
	if deploy.grants() != 0 {
		t.Fatalf("expected 0 grants after signing out dev1, got %d", deploy.grants())
	}

	// Release renewal -> must still update accounts.groups to [].
	release()
	// Completing code2 waits behind lockAccount until the released renewal commits.
	dev2 := stringField(t, ph2.exchange(code2).object(t), "credential")
	if got := me(t, base, dev2).object(t)["isOperator"]; got != false {
		t.Fatalf("dev2 isOperator = %v, want false (renewal should have updated accounts.groups despite ended grant)", got)
	}
}

// A brief database outage while renew retries within the 60s rotation grace
// still retries the provider, stores the rotated token once DB returns, and
// reports groups as unconfirmed.
func TestRenewalRetriesDuringBriefDBOutageAndMarksGroupsUnconfirmed(t *testing.T) {
	p := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, p.URL)
	base, proxy := deploy.servePublicThroughProxy()
	const subject = "op-brief-db-outage"

	cred := completeScriptedSignIn(t, base, p, subject, []string{"operators"}, "")

	var attempts atomic.Int32
	attempt2Reached := make(chan struct{})
	var a2Once sync.Once
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			// Take Postgres away right as attempt 1 fails with 503 so attempt 2 runs while DB is away.
			proxy.Away()
			http.Error(writer, "transient", http.StatusServiceUnavailable)
			return
		}
		a2Once.Do(func() { close(attempt2Reached) })
		writeTokenResponse(t, writer, p.key, p.URL, subject, "", "refresh-after-outage", []string{}, true)
	})

	deploy.makeChecksDue()
	// Attempt 2 must reach the provider even while Postgres is away.
	select {
	case <-attempt2Reached:
	case <-time.After(90 * time.Second):
		proxy.Back()
		t.Fatalf("renewal did not retry provider during brief DB outage (attempts=%d)", attempts.Load())
	}
	proxy.Back()

	waitFor(t, "grant to settle as unconfirmed after DB returns", func() bool {
		return deploy.checksSettled() && strings.HasPrefix(deploy.checkOf(subject), "unconfirmed since ")
	})
	if got := me(t, base, cred); got.status != http.StatusOK || got.object(t)["isOperator"] != true {
		t.Fatalf("after DB outage retry: status=%d body=%s, want 200 with last known isOperator=true", got.status, got.body)
	}
}

// Overdue checkable grants (>5 minutes past check_at with no failing_since)
// are reported as delayed in account list.
func TestOverdueAccountCheckReportsDelayed(t *testing.T) {
	p := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, p.URL)
	base, _ := deploy.serve()
	const subject = "viewer-delayed"

	_ = completeScriptedSignIn(t, base, p, subject, []string{}, "")
	servertest.RunSQL(t, deploy.db.Name, "UPDATE provider_grants SET check_at = now() - interval '10 minutes', failing_since = NULL")

	got := deploy.checkOf(subject)
	if !strings.HasPrefix(got, "delayed since ") {
		t.Fatalf("overdue grant check = %q, want prefix \"delayed since \"", got)
	}
}

// An unmatched signInReturn does not end an active sign-in, answers 400
// text/plain, logs why for the operator, and lets the real return succeed.
func TestUnmatchedSignInReturnKeepsOriginalSignInAlive(t *testing.T) {
	p := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, p.URL)
	base, proc := deploy.serve()
	const subject = "viewer-matched"

	ph := newPhone(t, base)
	start := ph.open()
	nonce, state := queryParam(t, start.location, "nonce"), queryParam(t, start.location, "state")

	unmatched := send(t, ph.browser, http.MethodGet, base+"/api/v1/sign-in/return?state=wrong-state&code=x", nil, nil)
	if unmatched.status != http.StatusBadRequest || unmatched.location != "" {
		t.Fatalf("unmatched signInReturn: status=%d location=%q, want 400 with no redirect", unmatched.status, unmatched.location)
	}
	if strings.TrimSpace(string(unmatched.body)) != "This sign-in has ended. Go back to Octave and start again." {
		t.Fatalf("unmatched body = %q", unmatched.body)
	}

	// The original sign-in must still complete on the same browser.
	p.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, p.key, p.URL, subject, nonce, "ref-matched", []string{}, true)
	})
	matched := send(t, ph.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=real&state="+url.QueryEscape(state), nil, nil)
	code := queryParam(t, matched.location, "code")
	created := ph.exchange(code)
	if created.status != http.StatusCreated {
		t.Fatalf("original sign-in after unmatched return: status=%d body=%s, want 201", created.status, created.body)
	}
	awaitLines(t, proc, "Failed the provider answer's state did not match the pending sign-in in signInReturn")
}

// Reproduces against live PocketID v2.19.3 that renewing a sign-in updates
// groups directly from the refreshed ID token with 0 userinfo requests and 0
// back-channel redirects.
func TestPocketIDRefreshUpdatesGroupsWithNoRedirectsOrUserInfo(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	operator := deploy.operator("op-pocketid-check")
	cred, _ := signIn(t, base, deploy.provider.Person(operator))
	if got := me(t, base, cred).object(t)["isOperator"]; got != true {
		t.Fatalf("initial isOperator = %v, want true", got)
	}

	proxy := deploy.provider.Proxy()
	beforeReqs := len(proxy.Requests())
	beforeRefreshes := proxy.RefreshCount()
	deploy.leave(deploy.operators, operator)
	deploy.makeChecksDue()
	waitFor(t, "PocketID renewal check to update operator status", func() bool {
		return proxy.RefreshCount() > beforeRefreshes && deploy.checksSettled()
	})
	if got := me(t, base, cred).object(t)["isOperator"]; got != false {
		t.Fatalf("after removing operator group: isOperator = %v, want false", got)
	}
	for _, req := range proxy.Requests()[beforeReqs:] {
		if strings.Contains(req.Path, "userinfo") {
			t.Fatalf("PocketID renewal sent unexpected userinfo request: %+v", req)
		}
	}
}

// Signing in when operatorGroup is set and the provider gives no groups claim
// and has no userinfo endpoint keeps the account's operator status and reports
// operator status as unconfirmed rather than clearing it.
func TestSignInWithUnknownGroupsKeepsOperatorStatusAndReportsUnconfirmed(t *testing.T) {
	provider := newScriptedProvider(t, true)
	deploy := newScriptedDeployment(t, provider.URL)
	base, _ := deploy.serve()
	const subject = "op-unknown-groups-signin"

	firstCred := completeScriptedSignIn(t, base, provider, subject, []string{"operators"}, "")
	if got := me(t, base, firstCred).object(t)["isOperator"]; got != true {
		t.Fatalf("initial isOperator = %v, want true", got)
	}
	if got := deploy.checkOf(subject); got != "ok" {
		t.Fatalf("initial check = %q, want ok", got)
	}

	// Second sign-in with no groups claim (nil) and no userinfo endpoint.
	secondCred := completeScriptedSignIn(t, base, provider, subject, nil, "")
	if got := me(t, base, firstCred).object(t)["isOperator"]; got != true {
		t.Fatalf("first device isOperator = %v after unknown-groups sign-in, want true", got)
	}
	if got := me(t, base, secondCred).object(t)["isOperator"]; got != true {
		t.Fatalf("second device isOperator = %v after unknown-groups sign-in, want true", got)
	}
	if got := deploy.checkOf(subject); !strings.HasPrefix(got, "unconfirmed since ") {
		t.Fatalf("after unknown-groups sign-in: check = %q, want unconfirmed since ...", got)
	}
}

// Even if the grant row is deleted before keep stores the rotated token
// (RowsAffected == 0), newly learned groups are still applied for any pending
// sign-in code.
func TestRenewalAppliesGroupsEvenWhenGrantDeletedBeforeTokenStore(t *testing.T) {
	provider := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, provider.URL)
	base, proxy := deploy.servePublicThroughProxy()
	const subject = "op-deleted-before-token-store"

	firstCred := completeScriptedSignIn(t, base, provider, subject, []string{"operators"}, "")

	// Mint a pending sign-in code before the renewal starts.
	secondPhone := newPhone(t, base)
	secondStart := secondPhone.open()
	secondNonce, secondState := queryParam(t, secondStart.location, "nonce"), queryParam(t, secondStart.location, "state")
	provider.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, provider.key, provider.URL, subject, secondNonce, "ref-pending-second", []string{"operators"}, true)
	})
	secondReturn := send(t, secondPhone.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=p2&state="+url.QueryEscape(secondState), nil, nil)
	secondCode := queryParam(t, secondReturn.location, "code")
	servertest.RunSQL(t, deploy.db.Name, "update sign_in_codes set expires_at = now() + interval '10 minutes'")

	// Start renewal learning demotion ([]), hold BEFORE storing refresh_sealed.
	provider.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, provider.key, provider.URL, subject, "", "ref-rot-gone", []string{}, true)
	})
	held, release := holdStatement(t, proxy, "SET refresh_sealed")
	deploy.makeChecksDue()
	awaitHeld(t, "renewal paused before storing rotated token", held)

	// Sign out Device 1 so provider_grants row is deleted before SET refresh_sealed runs.
	if out := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(firstCred), nil); out.status != http.StatusNoContent {
		t.Fatalf("sign-out device 1: status %d", out.status)
	}
	if deploy.grants() != 0 {
		t.Fatalf("expected 0 grants after sign-out, got %d", deploy.grants())
	}

	release()
	deploy.awaitPassOver()
	secondCred := stringField(t, secondPhone.exchange(secondCode).object(t), "credential")
	if got := me(t, base, secondCred).object(t)["isOperator"]; got != false {
		t.Fatalf("second device isOperator = %v, want false (renewal groups dropped on RowsAffected == 0)", got)
	}
}

// A late unconfirmed renewal that finishes after a strictly newer clear sign-in
// must not re-mark the account as unconfirmed.
func TestLateUnconfirmedRenewalDoesNotReMarkAccountAfterNewerClearSignIn(t *testing.T) {
	provider := newScriptedProvider(t, true)
	deploy := newScriptedDeployment(t, provider.URL)
	base, proxy := deploy.servePublicThroughProxy()
	const subject = "op-late-unconfirmed"

	_ = completeScriptedSignIn(t, base, provider, subject, []string{"operators"}, "")

	// Renewal returns rotated token with no groups claim and no userinfo endpoint -> unconfirmed.
	provider.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, provider.key, provider.URL, subject, "", "ref-unconf-late", nil, true)
	})

	// Hold the unconfirmed renewal right before its DB update (pre-fix: unlocked UPDATE; post-fix: lockAccount).
	held := make(chan struct{})
	release := make(chan struct{})
	var holdOnce sync.Once
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)
	proxy.OnStatement(func(sent []byte) bool {
		query := string(sent)
		return strings.Contains(query, "accounts WHERE id = $1 FOR UPDATE") ||
			(strings.Contains(query, "UPDATE provider_grants") && strings.Contains(query, "groups_unconfirmed = true"))
	}, func() {
		holdOnce.Do(func() { close(held) })
		<-release
	}, nil)

	deploy.makeChecksDue()
	awaitHeld(t, "unconfirmed renewal paused before updating grant", held)

	// While paused, a strictly newer clear sign-in completes signInReturn (updates
	// accounts with curStart > renewal's endOrder, keeping Grant 1 as the only grant).
	clearPhone := newPhone(t, base)
	clearStart := clearPhone.open()
	clearNonce, clearState := queryParam(t, clearStart.location, "nonce"), queryParam(t, clearStart.location, "state")
	provider.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		writeTokenResponse(t, writer, provider.key, provider.URL, subject, clearNonce, "ref-clear-newer", []string{}, true)
	})
	clearReturn := send(t, clearPhone.browser, http.MethodGet, base+"/api/v1/sign-in/return?code=clear&state="+url.QueryEscape(clearState), nil, nil)
	_ = queryParam(t, clearReturn.location, "code")

	unlock()
	deploy.awaitPassOver()
	if got := deploy.checkOf(subject); got != "ok" {
		t.Fatalf("late unconfirmed renewal overwrote newer clear sign-in: check = %q, want ok", got)
	}
}

// Waiting at the 8-slot provider exchange cap without overflowing still reports
// reaching the provider sign-in bound once per minute.
func TestWaitingAtProviderExchangeCapLogsBoundWithoutOverflow(t *testing.T) {
	provider := newScriptedProvider(t, false)
	deploy := newScriptedDeployment(t, provider.URL)
	base, proc := deploy.serve()

	release := make(chan struct{})
	allEight := make(chan struct{})
	var eightOnce sync.Once
	var userSeq atomic.Int32
	provider.setTokenHandler(func(writer http.ResponseWriter, request *http.Request) {
		if provider.inFlightTokens.Load() >= 8 {
			eightOnce.Do(func() { close(allEight) })
		}
		<-release
		id := userSeq.Add(1)
		_ = request.ParseForm()
		nonce := request.PostForm.Get("code")
		writeTokenResponse(t, writer, provider.key, provider.URL, fmt.Sprintf("wait-bound-%d", id), nonce, fmt.Sprintf("ref-wb-%d", id), []string{}, true)
	})

	const total = 12 // 8 in-flight + 4 waiting (no overflow).
	type pendingItem struct {
		browser *http.Client
		state   string
		nonce   string
	}
	items := make([]pendingItem, total)
	for index := range total {
		phone := newPhone(t, base)
		started := phone.open()
		items[index] = pendingItem{
			browser: phone.browser,
			state:   queryParam(t, started.location, "state"),
			nonce:   queryParam(t, started.location, "nonce"),
		}
	}
	var wroteWG sync.WaitGroup
	wroteWG.Add(total)
	results := make(chan reply, total)
	for index := range total {
		item := items[index]
		go func() {
			var marked sync.Once
			trace := &httptrace.ClientTrace{
				WroteRequest: func(httptrace.WroteRequestInfo) {
					marked.Do(func() { wroteWG.Done() })
				},
			}
			req, err := http.NewRequestWithContext(
				httptrace.WithClientTrace(context.Background(), trace),
				http.MethodGet,
				base+"/api/v1/sign-in/return?code="+url.QueryEscape(item.nonce)+"&state="+url.QueryEscape(item.state),
				nil,
			)
			if err != nil {
				marked.Do(func() { wroteWG.Done() })
				results <- reply{}
				return
			}
			resp, err := item.browser.Do(req)
			marked.Do(func() { wroteWG.Done() })
			if err != nil {
				results <- reply{}
				return
			}
			defer resp.Body.Close()
			results <- reply{status: resp.StatusCode, location: resp.Header.Get("Location")}
		}()
	}
	awaitHeld(t, "8 concurrent exchanges in flight", allEight)
	wroteWG.Wait()
	close(release)

	for range total {
		back := <-results
		if strings.Contains(back.location, "reason=too-busy") {
			t.Fatalf("unexpected too-busy with only %d concurrent requests: %s", total, back.location)
		}
		_ = queryParam(t, back.location, "code")
	}
	awaitLines(t, proc, "Failed the provider sign-in bound was reached in signInReturn")
}

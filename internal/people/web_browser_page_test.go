//go:build browser

package people_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv/browsertest"
	"jellyscale/internal/testenv/servertest"
)

const (
	browserPageKeyHeader         = "Jellyscale-Page-Key"
	browserSecurePendingCookie   = "__Host-jellyscale_sign_in"
	browserSecureSessionCookie   = "__Host-jellyscale"
	browserLoopbackPendingCookie = "jellyscale_web_sign_in"
	browserLoopbackSessionCookie = "jellyscale"
)

func longestReturn() string {
	return "/" + strings.Repeat("&", 1023)
}

// webTestPageHTML implements the browser client steps ("What Octave must do"
// steps 2 to 9) so real browsers exercise the full sign-in contract.
const webTestPageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="strict-origin-when-cross-origin">
<title>Octave Web Test Page</title>
<style>
  body { font-family: sans-serif; margin: 16px; }
  button, a { display: inline-block; margin: 6px 4px; padding: 10px 14px; font-size: 16px; }
</style>
</head>
<body>
<h1>Octave Web Test Page</h1>
<p id="status">loading</p>
<p id="viewer"></p>
<p id="message"></p>
<p id="location"></p>
<div>
  <button id="sign-in" type="button">Sign in</button>
  <button id="sign-in-long-state" type="button">Sign in (long state)</button>
  <button id="sign-in-here" type="button" hidden>Sign in from this tab instead</button>
  <button id="sign-out" type="button">Sign out</button>
  <button id="check-me" type="button">Check me</button>
  <a id="go-watch" href="/watch?x=1">Watch</a>
  <a id="go-account" href="/account">Account</a>
</div>
<script>
const IDLE_MS = 14 * 24 * 60 * 60 * 1000;
const MAX_MS = 30 * 24 * 60 * 60 * 1000;
const MARK_MS = 10 * 60 * 1000;

window.__pageEvents = [];
window.__pageshowEvents = [];

const statusEl = document.getElementById("status");
const viewerEl = document.getElementById("viewer");
const messageEl = document.getElementById("message");
const locationEl = document.getElementById("location");
const signInHereBtn = document.getElementById("sign-in-here");

let waitingForOtherTab = false;

function base64url(bytes) {
  let binary = "";
  for (let index = 0; index < bytes.length; index++) {
    binary += String.fromCharCode(bytes[index]);
  }
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/g, "");
}

function randomBase64url(byteCount) {
  const bytes = new Uint8Array(byteCount);
  crypto.getRandomValues(bytes);
  return base64url(bytes);
}

function randomState(length) {
  let out = "";
  while (out.length < length) {
    out += randomBase64url(32);
  }
  return out.slice(0, length);
}

async function sha256Base64url(text) {
  const encoded = new TextEncoder().encode(text);
  const digest = await crypto.subtle.digest("SHA-256", encoded);
  return base64url(new Uint8Array(digest));
}

function updateLocationLabel() {
  locationEl.textContent = location.pathname + location.search + location.hash;
}

function clearAuthStorage() {
  localStorage.removeItem("pageKey");
  localStorage.removeItem("signedInAt");
  localStorage.removeItem("lastAcceptedAt");
  localStorage.removeItem("signingInAt");
}

function reasonWords(reason, action) {
  if (reason === "wrong-origin") {
    return "Wrong origin (" + action + "): open Octave Web at the server's address, check proxy origin headers, or update your browser.";
  }
  if (reason === "invalid-request") {
    return "Invalid sign-in request (" + action + "): update the app and try again.";
  }
  if (reason === "provider-did-not-ask") {
    return "The identity provider did not ask for fresh proof (" + action + ").";
  }
  return "Sign-in refused: " + reason + " (" + action + ").";
}

function endMessageForStoredTimes() {
  const lastAccepted = localStorage.getItem("lastAcceptedAt");
  const signedInAt = localStorage.getItem("signedInAt");
  const now = Date.now();
  const idlePassed = lastAccepted && !Number.isNaN(Date.parse(lastAccepted)) && (now - Date.parse(lastAccepted)) >= IDLE_MS;
  const maxPassed = signedInAt && !Number.isNaN(Date.parse(signedInAt)) && (now - Date.parse(signedInAt)) >= MAX_MS;
  if (idlePassed || maxPassed) {
    return "Your sign-in on this browser most likely ended after 14 days unused or at its 30-day limit (or sooner). Sign in again.";
  }
  return "You are not signed in. Sign in to continue.";
}

async function checkMe({ preserveQueryMessage = false, alwaysAsk = false } = {}) {
  const sentKey = localStorage.getItem("pageKey");
  if (!sentKey && !alwaysAsk) {
    viewerEl.textContent = "";
    statusEl.textContent = "signed-out";
    if (!preserveQueryMessage) {
      messageEl.textContent = "You are not signed in. Sign in to continue.";
    }
    return { status: 0 };
  }
  statusEl.textContent = "checking";
  const headers = sentKey ? { "Jellyscale-Page-Key": sentKey } : {};
  const response = await fetch("/api/v1/me", { headers });
  let body = {};
  try {
    body = await response.json();
  } catch {
    body = {};
  }
  if (response.status === 200) {
    localStorage.setItem("lastAcceptedAt", new Date().toISOString());
    viewerEl.textContent = "Signed in (operator: " + Boolean(body.isOperator) + ")";
    statusEl.textContent = "signed-in";
    messageEl.textContent = "";
    waitingForOtherTab = false;
    signInHereBtn.hidden = true;
    return { status: 200, body };
  }
  if (response.status === 401 && body.reason === "not-signed-in") {
    const currentKey = localStorage.getItem("pageKey");
    if (currentKey && currentKey !== sentKey) {
      window.__pageEvents.push({ type: "kept-newer-key" });
      return checkMe();
    }
    const endedWords = endMessageForStoredTimes();
    localStorage.removeItem("pageKey");
    localStorage.removeItem("signedInAt");
    localStorage.removeItem("lastAcceptedAt");
    viewerEl.textContent = "";
    statusEl.textContent = "signed-out";
    if (!preserveQueryMessage) {
      messageEl.textContent = endedWords;
    }
    return { status: 401, body };
  }
  if (response.status === 403 && body.reason === "wrong-origin") {
    viewerEl.textContent = "";
    statusEl.textContent = "wrong-origin";
    messageEl.textContent = reasonWords(body.reason, body.action || "");
    return { status: 403, body };
  }
  viewerEl.textContent = "";
  statusEl.textContent = "error-" + response.status;
  messageEl.textContent = reasonWords(body.reason || "failed", body.action || "");
  return { status: response.status, body };
}

async function startSignIn({ stateLength = 43, force = false } = {}) {
  if (!force) {
    const mark = Number(localStorage.getItem("signingInAt") || "0");
    if (mark > 0 && (Date.now() - mark) < MARK_MS) {
      waitingForOtherTab = true;
      statusEl.textContent = "waiting-other-tab";
      messageEl.textContent = "Another tab is signing in; waiting for it to finish.";
      signInHereBtn.hidden = false;
      window.__pageEvents.push({ type: "waited-for-other-tab" });
      return;
    }
  }
  const pageKey = randomBase64url(32);
  const state = randomState(stateLength);
  const challenge = await sha256Base64url(pageKey);
  sessionStorage.setItem("pendingPageKey", pageKey);
  sessionStorage.setItem("pendingState", state);
  localStorage.setItem("signingInAt", String(Date.now()));
  const returnPath = location.pathname + location.search;
  const target = "/api/v1/sign-in/web?challenge=" + encodeURIComponent(challenge) +
    "&state=" + encodeURIComponent(state) +
    "&return=" + encodeURIComponent(returnPath);
  location.assign(target);
}

async function signOut() {
  const pageKey = localStorage.getItem("pageKey");
  if (pageKey) {
    await fetch("/api/v1/sign-out", {
      method: "POST",
      headers: { "Jellyscale-Page-Key": pageKey },
    });
  }
  clearAuthStorage();
  viewerEl.textContent = "";
  statusEl.textContent = "signed-out";
  messageEl.textContent = "Signed out.";
}

window.addEventListener("storage", (event) => {
  if (event.key === "pageKey" && event.newValue && waitingForOtherTab) {
    waitingForOtherTab = false;
    signInHereBtn.hidden = true;
    window.__pageEvents.push({ type: "saw-other-tab-key" });
    checkMe();
  }
});

window.addEventListener("pageshow", (event) => {
  window.__pageshowEvents.push({ persisted: event.persisted });
  if (event.persisted) {
    // Immediately hide any cached person state before re-checking with the server.
    viewerEl.textContent = "";
    statusEl.textContent = "checking";
    checkMe({ alwaysAsk: true });
  }
});

document.getElementById("sign-in").addEventListener("click", () => startSignIn());
document.getElementById("sign-in-long-state").addEventListener("click", () => startSignIn({ stateLength: 128 }));
signInHereBtn.addEventListener("click", () => startSignIn({ force: true }));
document.getElementById("sign-out").addEventListener("click", () => signOut());
document.getElementById("check-me").addEventListener("click", () => checkMe());

async function init() {
  const rawHash = location.hash;
  if (rawHash && rawHash.length > 1) {
    const hashParams = new URLSearchParams(rawHash.slice(1));
    // Remove the fragment before doing anything else so no later code or link leaks it.
    history.replaceState(null, "", location.pathname + location.search);
    updateLocationLabel();
    window.__pageEvents.push({
      type: "fragment-cleared",
      hadCode: hashParams.has("code"),
      hadState: hashParams.has("state"),
      hashAfterReplace: location.hash,
    });
    const returnedState = hashParams.get("state");
    const pendingState = sessionStorage.getItem("pendingState");
    const pendingKey = sessionStorage.getItem("pendingPageKey");
    if (!returnedState || !pendingState || returnedState !== pendingState || !pendingKey) {
      window.__pageEvents.push({ type: "ignored-foreign-return" });
      await checkMe();
      return;
    }
    sessionStorage.removeItem("pendingState");
    sessionStorage.removeItem("pendingPageKey");
    localStorage.removeItem("signingInAt");
    const code = hashParams.get("code");
    if (code) {
      statusEl.textContent = "finishing";
      window.__pageEvents.push({ type: "finish-start", hashAtFinish: location.hash });
      const response = await fetch("/api/v1/sign-in/web", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ code, pageKey: pendingKey, name: "Browser Check" }),
      });
      const body = await response.json().catch(() => ({}));
      if (response.status === 201 && body.device) {
        localStorage.setItem("pageKey", pendingKey);
        localStorage.setItem("signedInAt", body.device.signedInAt);
        localStorage.setItem("lastAcceptedAt", new Date().toISOString());
        window.__pageEvents.push({ type: "finish-ok", deviceId: body.device.id });
        await checkMe();
        return;
      }
      viewerEl.textContent = "";
      statusEl.textContent = "finish-refused";
      messageEl.textContent = reasonWords(body.reason || "failed", body.action || "");
      return;
    }
    const reason = hashParams.get("reason");
    const action = hashParams.get("action") || "";
    if (reason) {
      viewerEl.textContent = "";
      statusEl.textContent = "refused";
      messageEl.textContent = reasonWords(reason, action);
      return;
    }
  }

  updateLocationLabel();
  const queryParams = new URLSearchParams(location.search);
  const queryReason = queryParams.get("reason");
  const queryAction = queryParams.get("action") || "";
  if (queryReason) {
    if (queryReason === "invalid-request" || queryReason === "wrong-origin") {
      messageEl.textContent = reasonWords(queryReason, queryAction);
      statusEl.textContent = "query-refusal";
      return;
    }
    // Any other reason in a bare query link is ignored and starts no sign-in.
    messageEl.textContent = "";
    await checkMe({ preserveQueryMessage: true });
    return;
  }

  // On a back/forward navigation (even when the browser reloaded instead of using bfcache),
  // ask /api/v1/me so a signed-out page always verifies with the server.
  const navEntry = performance.getEntriesByType("navigation")[0];
  await checkMe({ alwaysAsk: navEntry && navEntry.type === "back_forward" });
}

init();
</script>
</body>
</html>
`

func mountWebTestPages(front *browsertest.Front) {
	front.Page("/", webTestPageHTML)
	front.Page("/watch", webTestPageHTML)
	front.Page("/account", webTestPageHTML)
	front.Page(longestReturn(), webTestPageHTML)
}

// startPlainLoopbackServer starts a second jellyscale instance configured with
// a plain-HTTP localhost publicAddress on the same PocketID provider so one
// check can compare HTTPS (__Host-*) and loopback HTTP cookie names.
func startPlainLoopbackServer(t *testing.T, stack *browsertest.Stack) *browsertest.Front {
	t.Helper()
	plainFront := browsertest.NewFront(t)
	mountWebTestPages(plainFront)
	db := servertest.NewDatabase(t)
	clientID, secret := stack.Provider.CreateClient(plainFront.HTTP+"/api/v1/sign-in/return", stack.Viewers)
	lines := servertest.Settings(t, db, "127.0.0.1:0")
	lines = servertest.WithSetting(t, lines, "publicAddress", plainFront.HTTP)
	lines = servertest.WithSetting(t, lines, "identity.issuer", stack.Provider.Issuer)
	lines = servertest.WithSetting(t, lines, "identity.clientId", clientID)
	config := servertest.ConfigFile(t, lines)
	env := servertest.WithEnv(t, servertest.Env(db.Password), "JELLYSCALE_IDENTITY_CLIENT_SECRET", secret)
	_, address := servertest.Serve(t, env, config)
	plainFront.Forward(t, address)
	return plainFront
}

const foreignOriginPageHTML = `<!doctype html>
<meta charset="utf-8">
<title>Foreign Origin</title>
<p id="ready">foreign</p>
`

// startForeignOriginServers serves a minimal page on another HTTPS port of
// localhost and on another host name (127.0.0.1) for real-browser cross-origin checks.
func startForeignOriginServers(t *testing.T) (otherPortHTTPS, otherHostHTTP string) {
	t.Helper()
	handler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(writer, foreignOriginPageHTML)
	})

	secureListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{browsertest.LocalhostCertificate(t)}, MinVersion: tls.VersionTLS12}
	secureServer := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = secureServer.Serve(tls.NewListener(secureListener, tlsConfig)) }()
	t.Cleanup(func() { _ = secureServer.Close() })
	otherPortHTTPS = fmt.Sprintf("https://localhost:%d", secureListener.Addr().(*net.TCPAddr).Port)

	hostListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hostServer := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hostServer.Serve(hostListener) }()
	t.Cleanup(func() { _ = hostServer.Close() })
	otherHostHTTP = fmt.Sprintf("http://127.0.0.1:%d", hostListener.Addr().(*net.TCPAddr).Port)

	return otherPortHTTPS, otherHostHTTP
}

// hostilePortService plays a hostile service on another HTTPS port of localhost.
type hostilePortService struct {
	address string
	client  *http.Client

	mu        sync.Mutex
	pageKey   string
	state     string
	pending   string
	authorize string
}

func startHostilePortService(t *testing.T) *hostilePortService {
	t.Helper()
	service := &hostilePortService{
		client: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{browsertest.LocalhostCertificate(t)}, MinVersion: tls.VersionTLS12}
	server := &http.Server{Handler: service, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(tls.NewListener(listener, tlsConfig)) }()
	t.Cleanup(func() { _ = server.Close() })
	service.address = fmt.Sprintf("https://localhost:%d", listener.Addr().(*net.TCPAddr).Port)
	return service
}

func (service *hostilePortService) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	service.mu.Lock()
	pending := service.pending
	authorize := service.authorize
	service.mu.Unlock()

	if pending != "" {
		http.SetCookie(writer, &http.Cookie{
			Name:     browserSecurePendingCookie,
			Value:    pending,
			Path:     "/",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
		})
	}
	if request.URL.Path == "/trap" {
		http.Redirect(writer, request, authorize, http.StatusFound)
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprint(writer, `<!doctype html><p id="planted">planted</p>`)
}

// forgeStart calls webSignIn from the hostile machine with forged origin headers
// and its own key, capturing the sealed pending cookie and provider address.
func (service *hostilePortService) forgeStart(t *testing.T, targetHTTPS string) (string, string) {
	t.Helper()
	pageKey := browserRandomToken(t)
	state := browserRandomToken(t)
	sum := sha256.Sum256([]byte(pageKey))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	query := url.Values{"challenge": {challenge}, "state": {state}, "return": {"/"}}.Encode()
	request, err := http.NewRequest(http.MethodGet, targetHTTPS+"/api/v1/sign-in/web?"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Referer", targetHTTPS+"/")
	response, err := service.client.Do(request)
	if err != nil {
		t.Fatalf("hostile forged webSignIn: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("hostile forged webSignIn: status %d, want 302: %s", response.StatusCode, body)
	}
	var pending string
	for _, cookie := range response.Cookies() {
		if cookie.Name == browserSecurePendingCookie {
			pending = cookie.Value
		}
	}
	if pending == "" {
		t.Fatalf("hostile forged webSignIn set no %s cookie", browserSecurePendingCookie)
	}
	authorize := response.Header.Get("Location")
	if authorize == "" {
		t.Fatal("hostile forged webSignIn returned no Location")
	}

	service.mu.Lock()
	service.pageKey = pageKey
	service.state = state
	service.pending = pending
	service.authorize = authorize
	service.mu.Unlock()
	return state, authorize
}

type stolenCookie struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// replayWithStolenCookies tries me, listDevices and signOut using every cookie
// from the victim's browser and the hostile service's own page key.
func (service *hostilePortService) replayWithStolenCookies(t *testing.T, targetHTTPS string, cookies []stolenCookie) {
	t.Helper()
	service.mu.Lock()
	pageKey := service.pageKey
	service.mu.Unlock()

	var pairs []string
	for _, cookie := range cookies {
		pairs = append(pairs, cookie.Name+"="+cookie.Value)
	}
	cookieHeader := strings.Join(pairs, "; ")

	calls := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/me"},
		{http.MethodGet, "/api/v1/devices"},
		{http.MethodPost, "/api/v1/sign-out"},
	}
	for _, call := range calls {
		request, err := http.NewRequest(call.method, targetHTTPS+call.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		request.Header.Set("Origin", targetHTTPS)
		request.Header.Set(browserPageKeyHeader, pageKey)
		if cookieHeader != "" {
			request.Header.Set("Cookie", cookieHeader)
		}
		response, err := service.client.Do(request)
		if err != nil {
			t.Fatalf("hostile replay %s %s: %v", call.method, call.path, err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		if response.StatusCode != http.StatusUnauthorized || parsed["reason"] != "not-signed-in" {
			t.Fatalf("hostile replay %s %s: status %d body %s, want 401 not-signed-in", call.method, call.path, response.StatusCode, body)
		}
	}
}

func browserRandomToken(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func operateStack(t *testing.T, stack *browsertest.Stack, args ...string) string {
	t.Helper()
	full := append(append([]string{}, args...), "--config", stack.Config)
	out, code := servertest.Run(t, stack.Env, full...)
	if code != 0 {
		t.Fatalf("jellyscale %v exited %d:\n%s", args, code, out)
	}
	return out
}

func stackAccountID(t *testing.T, stack *browsertest.Stack, subject string) string {
	t.Helper()
	conn := servertest.Connect(t, stack.DB.Name)
	defer conn.Close(context.Background())
	var id string
	if err := conn.QueryRow(context.Background(), "SELECT id::text FROM accounts WHERE subject = $1", subject).Scan(&id); err != nil {
		t.Fatalf("account id for %s: %v", subject, err)
	}
	return id
}

// signInPhoneOnStack signs in a native phone device through PocketID so a
// browser check can sign out its web device from a native credential's list.
func signInPhoneOnStack(t *testing.T, stack *browsertest.Stack, userID string) string {
	t.Helper()
	verifier := browserRandomToken(t)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state := browserRandomToken(t)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		Jar:     jar,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	startQuery := url.Values{"app": {"android-mobile"}, "challenge": {challenge}, "state": {state}, "redirected": {"1"}}.Encode()
	startResp, err := client.Get(stack.Front.HTTPS + "/api/v1/sign-in?" + startQuery)
	if err != nil {
		t.Fatalf("phone sign-in start: %v", err)
	}
	_ = startResp.Body.Close()
	if startResp.StatusCode != http.StatusFound {
		t.Fatalf("phone sign-in start: status %d, want 302", startResp.StatusCode)
	}

	person := stack.Provider.Person(userID)
	landing := person.Authorize(t, startResp.Header.Get("Location"), []string{"openid", "profile", "email", "offline_access", "groups"})

	returnResp, err := client.Get(landing.Address)
	if err != nil {
		t.Fatalf("phone sign-in return: %v", err)
	}
	_ = returnResp.Body.Close()
	if returnResp.StatusCode != http.StatusFound {
		t.Fatalf("phone sign-in return: status %d, want 302", returnResp.StatusCode)
	}
	parsedReturn, err := url.Parse(returnResp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := parsedReturn.Query().Get("code")
	if code == "" {
		t.Fatalf("phone sign-in return held no code: %s", returnResp.Header.Get("Location"))
	}

	payload, _ := json.Marshal(map[string]any{"code": code, "verifier": verifier, "name": "Native Phone"})
	devResp, err := client.Post(stack.Front.HTTPS+"/api/v1/devices", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("phone createDevice: %v", err)
	}
	body, _ := io.ReadAll(devResp.Body)
	_ = devResp.Body.Close()
	if devResp.StatusCode != http.StatusCreated {
		t.Fatalf("phone createDevice: status %d, want 201: %s", devResp.StatusCode, body)
	}
	var created struct {
		Credential string `json:"credential"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.Credential == "" {
		t.Fatalf("phone createDevice body %s: %v", body, err)
	}
	return created.Credential
}

// signOutWebFromPhone uses a native credential to find the account's web device
// in GET /api/v1/devices and sign it out via DELETE /api/v1/devices/{id}.
func signOutWebFromPhone(t *testing.T, stack *browsertest.Stack, phoneCredential string) {
	t.Helper()
	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	listReq, err := http.NewRequest(http.MethodGet, stack.Front.HTTPS+"/api/v1/devices", nil)
	if err != nil {
		t.Fatal(err)
	}
	listReq.Header.Set("Authorization", "Bearer "+phoneCredential)
	listResp, err := client.Do(listReq)
	if err != nil {
		t.Fatalf("phone listDevices: %v", err)
	}
	body, _ := io.ReadAll(listResp.Body)
	_ = listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("phone listDevices: status %d: %s", listResp.StatusCode, body)
	}
	var listed struct {
		Devices []struct {
			ID  string `json:"id"`
			App string `json:"app"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatal(err)
	}
	var webID string
	for _, device := range listed.Devices {
		if device.App == "web" {
			webID = device.ID
			break
		}
	}
	if webID == "" {
		t.Fatalf("no web device found in phone device list: %s", body)
	}
	delReq, err := http.NewRequest(http.MethodDelete, stack.Front.HTTPS+"/api/v1/devices/"+webID, nil)
	if err != nil {
		t.Fatal(err)
	}
	delReq.Header.Set("Authorization", "Bearer "+phoneCredential)
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatalf("phone signOutDevice: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("phone signOutDevice: status %d, want 204", delResp.StatusCode)
	}
}

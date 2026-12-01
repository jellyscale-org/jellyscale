//go:build integration

package people_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// What a browser holds after a web sign-in, by the names the server gives it on
// plain-HTTP loopback (the checks' own address) and over HTTPS.
const (
	pageKeyHeader         = "Jellyscale-Page-Key"
	webSignInRoute        = "/api/v1/sign-in/web"
	loopbackSessionCookie = "jellyscale"
	loopbackPendingCookie = "jellyscale_web_sign_in"
	secureSessionCookie   = "__Host-jellyscale"
	securePendingCookie   = "__Host-jellyscale_sign_in"
	phonePendingCookie    = "jellyscale_sign_in"
	endedSignInLine       = "This sign-in has ended. Go back to Octave and start again."
)

// tokenText is a value of 32 random bytes as unpadded base64url.
var tokenText = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// webReply is what the server sent back to a browser: the status, the body and every header.
type webReply struct {
	reply
	header http.Header
}

func (answer webReply) cookies() []*http.Cookie {
	return (&http.Response{Header: answer.header}).Cookies()
}

// cookie is the cookie the answer sets by that name, or nil.
func (answer webReply) cookie(name string) *http.Cookie {
	for _, cookie := range answer.cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

// rawSend makes one request and returns what came back, or the error that stopped it.
func rawSend(client *http.Client, method, target string, header http.Header, body []byte) (webReply, error) {
	request, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return webReply{}, err
	}
	for name, values := range header {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	if host := header.Get("Host"); host != "" {
		request.Host = host
	}
	response, err := client.Do(request)
	if err != nil {
		return webReply{}, err
	}
	defer response.Body.Close()
	out, err := io.ReadAll(response.Body)
	return webReply{
		reply:  reply{status: response.StatusCode, location: response.Header.Get("Location"), body: out},
		header: response.Header,
	}, err
}

// webSend is rawSend for a check that has nothing to do about an error.
func webSend(t *testing.T, client *http.Client, method, target string, header http.Header, body []byte) webReply {
	t.Helper()
	answer, err := rawSend(client, method, target, header, body)
	if err != nil {
		t.Fatalf("%s %s: no answer: %v", method, target, err)
	}
	return answer
}

// webServer is a server that signs people in through the stand-in provider,
// which answers each code the check promises it with the claims the check gives.
type webServer struct {
	t       *testing.T
	deploy  *deployment
	issuer  *scriptedIssuer
	process *servertest.Process
	base    string // The server's address, where Octave Web is served.
	sign    *atomic.Int32
}

func newWebServer(t *testing.T) *webServer {
	t.Helper()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, process := deploy.serve()
	return &webServer{t: t, deploy: deploy, issuer: issuer, process: process, base: base, sign: new(atomic.Int32)}
}

// at is the same server for a subtest: every helper that fails a check fails the
// subtest's own, never its parent's.
func (web *webServer) at(t *testing.T) *webServer {
	same := *web
	same.t = t
	deploy := *web.deploy
	deploy.t = t
	same.deploy = &deploy
	return &same
}

// webBrowser is one person's browser at the server: its cookies are shared by
// every tab, and ignore ports, as a real browser's do.
type webBrowser struct {
	t      *testing.T
	base   string
	client *http.Client
}

func (web *webServer) browser() *webBrowser {
	web.t.Helper()
	return &webBrowser{t: web.t, base: web.base, client: browser(web.t)}
}

func (visitor *webBrowser) address() *url.URL {
	address, err := url.Parse(visitor.base)
	if err != nil {
		visitor.t.Fatal(err)
	}
	return address
}

// holds is the value of the cookie the browser would send to the server, or "".
func (visitor *webBrowser) holds(name string) string {
	for _, cookie := range visitor.client.Jar.Cookies(visitor.address()) {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	return ""
}

// holdsOn is the value of the cookie the browser would send to a path of the server, or "".
func (visitor *webBrowser) holdsOn(path, name string) string {
	address := visitor.address()
	address.Path = path
	for _, cookie := range visitor.client.Jar.Cookies(address) {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	return ""
}

// plant puts a cookie in the browser, as a service on another port of the same host can.
func (visitor *webBrowser) plant(name, value string) {
	visitor.client.Jar.SetCookies(visitor.address(), []*http.Cookie{{Name: name, Value: value, Path: "/"}})
}

// cookieHeader is every cookie the browser would send, as one Cookie header.
func (visitor *webBrowser) cookieHeader() string {
	var pairs []string
	for _, cookie := range visitor.client.Jar.Cookies(visitor.address()) {
		pairs = append(pairs, cookie.Name+"="+cookie.Value)
	}
	return strings.Join(pairs, "; ")
}

// sameOrigin is what a browser says about a request that Octave Web's page, at
// the server's address, makes: the origin of a request that is not a read, the
// fetch metadata, and the page key it holds.
func (visitor *webBrowser) sameOrigin(method, key string) http.Header {
	header := http.Header{}
	header.Set("Sec-Fetch-Site", "same-origin")
	if method != http.MethodGet {
		header.Set("Origin", visitor.base)
	}
	if key != "" {
		header.Set(pageKeyHeader, key)
	}
	return header
}

// webTab is one tab of Octave Web: the page key and state it made for its own
// sign-in.
type webTab struct {
	t       *testing.T
	browser *webBrowser
	key     string
	state   string
}

func (visitor *webBrowser) tab() *webTab {
	visitor.t.Helper()
	return &webTab{t: visitor.t, browser: visitor, key: randomToken(visitor.t, 32), state: randomToken(visitor.t, 32)}
}

// challenge is what the page sends the server of its key.
func (tab *webTab) challenge() string {
	sum := sha256.Sum256([]byte(tab.key))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (tab *webTab) startQuery(returnPath string) string {
	return url.Values{"challenge": {tab.challenge()}, "state": {tab.state}, "return": {returnPath}}.Encode()
}

// navigationFrom is the header of the top-level navigation Octave Web's page makes.
func (tab *webTab) navigation() http.Header {
	header := http.Header{}
	header.Set("Sec-Fetch-Site", "same-origin")
	header.Set("Sec-Fetch-Mode", "navigate")
	header.Set("Referer", tab.browser.base+"/")
	return header
}

// startWith starts a web sign-in with the headers and query given.
func (tab *webTab) startWith(query string, header http.Header) webReply {
	tab.t.Helper()
	return webSend(tab.t, tab.browser.client, http.MethodGet, tab.browser.base+webSignInRoute+"?"+query, header, nil)
}

// start starts a web sign-in the way Octave Web does, and must be sent to the provider.
func (tab *webTab) start(returnPath string) (webReply, authorizeRequest) {
	tab.t.Helper()
	answer := tab.startWith(tab.startQuery(returnPath), tab.navigation())
	if answer.status != http.StatusFound {
		tab.t.Fatalf("starting a web sign-in: status %d to %q, want a redirect to the provider: %s", answer.status, answer.location, answer.body)
	}
	return answer, parseAuthorize(tab.t, answer.location)
}

// authorizeRequest is what the server asked the provider for.
type authorizeRequest struct {
	address string
	state   string
	nonce   string
}

func parseAuthorize(t *testing.T, location string) authorizeRequest {
	t.Helper()
	return authorizeRequest{address: location, state: queryParam(t, location, "state"), nonce: queryParam(t, location, "nonce")}
}

// request is a signed-in request from the tab: its browser's cookies, and its page key.
func (tab *webTab) request(method, path string) webReply {
	tab.t.Helper()
	return webSend(tab.t, tab.browser.client, method, tab.browser.base+path, tab.browser.sameOrigin(method, tab.key), nil)
}

func (tab *webTab) me() webReply { return tab.request(http.MethodGet, "/api/v1/me") }

// finishBody is what Octave Web posts when it comes back with a code.
func (tab *webTab) finishBody(code, name string) []byte {
	body := map[string]any{"code": code, "pageKey": tab.key}
	if name != "" {
		body["name"] = name
	}
	data, err := json.Marshal(body)
	if err != nil {
		tab.t.Fatal(err)
	}
	return data
}

// finishWith posts a finish request with the headers and body given.
func (tab *webTab) finishWith(header http.Header, body []byte) webReply {
	tab.t.Helper()
	return webSend(tab.t, tab.browser.client, http.MethodPost, tab.browser.base+webSignInRoute, header, body)
}

// finishHeader is the header of the page's own POST.
func (tab *webTab) finishHeader() http.Header {
	header := tab.browser.sameOrigin(http.MethodPost, "")
	header.Set("Content-Type", "application/json")
	return header
}

func (tab *webTab) finish(code, name string) webReply {
	tab.t.Helper()
	return tab.finishWith(tab.finishHeader(), tab.finishBody(code, name))
}

// providerReturn is the browser coming back from the provider with its code.
func (tab *webTab) providerReturn(asked authorizeRequest, providerCode string) webReply {
	tab.t.Helper()
	header := http.Header{}
	header.Set("Sec-Fetch-Site", "cross-site")
	query := url.Values{"code": {providerCode}, "state": {asked.state}}.Encode()
	return webSend(tab.t, tab.browser.client, http.MethodGet, tab.browser.base+"/api/v1/sign-in/return?"+query, header, nil)
}

// promise makes the stand-in provider give subject's ID token for the code, as
// a provider does after the person proves who they are at authTime. A zero
// authTime leaves auth_time out.
func (web *webServer) promise(asked authorizeRequest, subject, providerCode string, authTime time.Time) {
	web.t.Helper()
	claims := web.issuer.claimsFor(subject, asked.nonce, nil)
	if !authTime.IsZero() {
		claims["auth_time"] = authTime.Unix()
	}
	web.issuer.on(providerCode, web.issuer.grants(providerCode, claims))
}

// newTag is a provider code and refresh token name no other sign-in of this server uses.
func (web *webServer) newTag() string { return fmt.Sprintf("web-%d", web.sign.Add(1)) }

// lastTag is the tag newTag gave last.
func (web *webServer) lastTag() string { return fmt.Sprintf("web-%d", web.sign.Load()) }

// fragmentOf reads the values after the # of an address the server sent the browser to.
func fragmentOf(t *testing.T, location string) url.Values {
	t.Helper()
	_, fragment, found := strings.Cut(location, "#")
	if !found {
		t.Fatalf("the address %q has no fragment", location)
	}
	values, err := url.ParseQuery(fragment)
	if err != nil {
		t.Fatalf("the fragment of %q: %v", location, err)
	}
	return values
}

// reachCode runs a web sign-in as far as the code the page holds: started, the
// provider's proof a moment ago, and the browser back at the server.
type reached struct {
	tab     *webTab
	asked   authorizeRequest
	back    webReply
	code    string // jellyscale's single-use code, from the fragment.
	pending string // The web pending cookie's value, as it was when the browser came back.
}

func (web *webServer) reach(visitor *webBrowser, subject, returnPath string) reached {
	web.t.Helper()
	tab := visitor.tab()
	_, asked := tab.start(returnPath)
	tag := web.newTag()
	web.promise(asked, subject, tag, time.Now())
	pending := visitor.holds(loopbackPendingCookie)
	back := tab.providerReturn(asked, tag)
	if back.status != http.StatusFound {
		web.t.Fatalf("the return to a web sign-in: status %d, want a redirect with a code: %s", back.status, back.body)
	}
	code := fragmentOf(web.t, back.location).Get("code")
	if !tokenText.MatchString(code) {
		web.t.Fatalf("the return's fragment holds no code: %s", back.location)
	}
	return reached{tab: tab, asked: asked, back: back, code: code, pending: pending}
}

// signIn runs a whole web sign-in of subject in the browser, and returns the
// tab that holds the key and the finish answer, which must be a 201.
func (web *webServer) signIn(visitor *webBrowser, subject, name string) (*webTab, webReply) {
	web.t.Helper()
	got := web.reach(visitor, subject, "/")
	done := got.tab.finish(got.code, name)
	if done.status != http.StatusCreated {
		web.t.Fatalf("finishing a web sign-in: status %d, want 201: %s", done.status, done.body)
	}
	return got.tab, done
}

// phone signs subject in on a phone through the stand-in provider and returns its credential.
func (web *webServer) phone(subject string) string {
	web.t.Helper()
	return web.issuer.fakeProvider.signIn(web.t, web.base, subject, "android-mobile")
}

// wantRedirectTo fails unless the answer is a redirect to the address given up to its fragment.
func wantRedirectTo(t *testing.T, label string, answer webReply, prefix string) {
	t.Helper()
	if answer.status != http.StatusFound || !strings.HasPrefix(answer.location, prefix) {
		t.Fatalf("%s: status %d to %q, want a redirect to %s: %s", label, answer.status, answer.location, prefix, answer.body)
	}
}

// wantToServersAddress fails unless the answer sends the browser to the server's
// own address with only a reason and an action in the query, no state and no
// cookie, and nothing of the request in it.
func wantToServersAddress(t *testing.T, label string, answer webReply, base, reason, action string) {
	t.Helper()
	if answer.status != http.StatusFound || !strings.HasPrefix(answer.location, base+"/?") {
		t.Fatalf("%s: status %d to %q, want a redirect to %s/?reason=%s&action=%s", label, answer.status, answer.location, base, reason, action)
	}
	parsed, err := url.Parse(answer.location)
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	query := parsed.Query()
	if len(query) != 2 || query.Get("reason") != reason || query.Get("action") != action || parsed.Fragment != "" {
		t.Fatalf("%s: %s, want only reason %s and action %s", label, answer.location, reason, action)
	}
	if lines := answer.header.Values("Set-Cookie"); len(lines) != 0 {
		t.Fatalf("%s: the refusal sets cookies %q, want none", label, lines)
	}
}

// wantInFragment fails unless the answer sends the browser to the return address
// with the state and exactly the reason and action in the fragment.
func wantInFragment(t *testing.T, label string, answer webReply, prefix, state, reason, action string) {
	t.Helper()
	wantRedirectTo(t, label, answer, prefix+"#")
	values := fragmentOf(t, answer.location)
	if len(values) != 3 || values.Get("state") != state || values.Get("reason") != reason || values.Get("action") != action {
		t.Fatalf("%s: the fragment of %s, want only state %s, reason %s and action %s", label, answer.location, state, reason, action)
	}
}

// wantUncached fails unless the answer is kept by nobody and shared with nobody
// else, and allows no other origin to read it.
func wantUncached(t *testing.T, label string, answer webReply) {
	t.Helper()
	if got := answer.header.Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Fatalf("%s: Cache-Control %q, want no-store", label, got)
	}
	vary := strings.ToLower(strings.Join(answer.header.Values("Vary"), ","))
	for _, name := range []string{"authorization", "cookie", "jellyscale-page-key"} {
		if !strings.Contains(vary, name) {
			t.Fatalf("%s: Vary %q, want it to name %s", label, answer.header.Values("Vary"), name)
		}
	}
	wantNoCrossOriginAccess(t, label, answer)
}

func wantNoCrossOriginAccess(t *testing.T, label string, answer webReply) {
	t.Helper()
	for name := range answer.header {
		if strings.HasPrefix(strings.ToLower(name), "access-control-") {
			t.Fatalf("%s: the answer carries %s, want no Access-Control header at all", label, name)
		}
	}
}

// wantNoCookies fails when the answer sets or clears any cookie.
func wantNoCookies(t *testing.T, label string, answer webReply) {
	t.Helper()
	if lines := answer.header.Values("Set-Cookie"); len(lines) != 0 {
		t.Fatalf("%s: the answer sets cookies %q, want the browser's cookies left as they are", label, lines)
	}
}

// wantWebSessionCookie fails unless the cookie is the web sign-in's session
// cookie as the design gives it.
func wantWebSessionCookie(t *testing.T, label string, cookie *http.Cookie, name string, secure bool) {
	t.Helper()
	if cookie == nil {
		t.Fatalf("%s: no %s cookie is set", label, name)
	}
	const thirtyDays = 30 * 24 * 60 * 60
	if !tokenText.MatchString(cookie.Value) || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode ||
		cookie.Path != "/" || cookie.Domain != "" || cookie.Secure != secure || cookie.MaxAge > thirtyDays || cookie.MaxAge < thirtyDays-3600 {
		t.Fatalf("%s: the session cookie is %q, want 43 base64url characters, HttpOnly, SameSite=Strict, Path=/, no Domain, Secure %t and Max-Age of about 30 days", label, cookie.String(), secure)
	}
}

// wantWebPendingCookie fails unless the cookie is the pending web sign-in's.
func wantWebPendingCookie(t *testing.T, label string, cookie *http.Cookie, name string, secure bool) {
	t.Helper()
	if cookie == nil {
		t.Fatalf("%s: no %s cookie is set", label, name)
	}
	if cookie.Value == "" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" ||
		cookie.Domain != "" || cookie.Secure != secure || cookie.MaxAge != 600 {
		t.Fatalf("%s: the pending cookie is %q, want HttpOnly, SameSite=Lax, Path=/, no Domain, Secure %t and Max-Age 600", label, cookie.String(), secure)
	}
	if size := len(cookie.Name) + 1 + len(cookie.Value); size > 4000 {
		t.Fatalf("%s: the pending cookie's name and value are %d bytes, want at most 4000 (a browser drops one over 4096)", label, size)
	}
}

// wantExpired fails unless the cookie is the named one, ended at once, with the attributes it was set with.
func wantExpired(t *testing.T, label string, cookie *http.Cookie, name string, sameSite http.SameSite, secure bool) {
	t.Helper()
	if cookie == nil {
		t.Fatalf("%s: no %s cookie is cleared", label, name)
	}
	if cookie.MaxAge >= 0 || !cookie.HttpOnly || cookie.SameSite != sameSite || cookie.Path != "/" || cookie.Domain != "" || cookie.Secure != secure {
		t.Fatalf("%s: the cleared cookie is %q, want Max-Age=0 and the attributes it was set with", label, cookie.String())
	}
}

// wantNotSignedIn fails unless the answer is the refusal of a request with no sign-in.
// It says nothing of why, however the sign-in ended: the answer holds only the service, the reason and the action.
func wantNotSignedIn(t *testing.T, label string, answer webReply) {
	t.Helper()
	wantRefusal(t, label, answer.reply, http.StatusUnauthorized, "not-signed-in", "sign-in")
	if got := answer.object(t); len(got) != 3 {
		t.Fatalf("%s: the refusal is %s, want only the service, the reason and the action: it must not say why the sign-in ended", label, answer.body)
	}
}

// devicesOf is the device list the browser's tab reads.
func (tab *webTab) devices() []map[string]any {
	tab.t.Helper()
	answer := tab.request(http.MethodGet, "/api/v1/devices")
	if answer.status != http.StatusOK {
		tab.t.Fatalf("the browser's device list: status %d, want 200: %s", answer.status, answer.body)
	}
	return devicesIn(tab.t, answer.reply)
}

// webDevices is how many web sign-ins the database holds.
func (web *webServer) webDevices() int {
	return web.deploy.count("select count(*)::text from devices where app = 'web'")
}

// anyDevices is how many sign-ins of any kind the database holds.
func (web *webServer) anyDevices() int {
	return web.deploy.count("select count(*)::text from devices")
}

// ago moves every web sign-in's stored times back, as a Postgres interval, so that
// an end by time is set up by moving what is stored and never by waiting.
func (web *webServer) ago(column, interval string) {
	web.t.Helper()
	servertest.RunSQL(web.t, web.deploy.db.Name, "UPDATE devices SET "+column+" = now() - $1::interval WHERE app = 'web'", interval)
}

// wantCodeAt fails unless the answer sends the browser to the return address with
// a code and the page's state in the fragment, whatever their order, and
// nothing else, and returns the code.
func wantCodeAt(t *testing.T, label string, answer webReply, returnPath, base, state string) string {
	t.Helper()
	wantRedirectTo(t, label, answer, base+returnPath+"#")
	if strings.Count(answer.location, "#") != 1 {
		t.Fatalf("%s: the address %q has more than one #", label, answer.location)
	}
	values := fragmentOf(t, answer.location)
	if len(values) != 2 || values.Get("state") != state || !tokenText.MatchString(values.Get("code")) {
		t.Fatalf("%s: the fragment of %s, want only the page's state and a code", label, answer.location)
	}
	return values.Get("code")
}

// wantEnded fails unless the cookie is the named one, told to go at once: by
// Max-Age or by an Expires in the past, which the design leaves open for the
// pending cookie. The path must be the one it was set with, or it would not go.
func wantEnded(t *testing.T, label string, cookie *http.Cookie, name string, secure bool) {
	t.Helper()
	if cookie == nil {
		t.Fatalf("%s: no %s cookie is cleared", label, name)
	}
	gone := cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && cookie.Expires.Before(time.Now()))
	if !gone || cookie.Path != "/" || cookie.Domain != "" || cookie.Secure != secure {
		t.Fatalf("%s: the cleared cookie is %q, want it ended at once with Path=/ and no Domain", label, cookie.String())
	}
}

// wantCookiesKept fails when the answer sets a session cookie or ends the
// browser's pending sign-in: the browser's cookies stay as they are. The
// design leaves open whether the pending cookie is sent again unchanged.
func wantCookiesKept(t *testing.T, label string, answer webReply) {
	t.Helper()
	for _, cookie := range answer.cookies() {
		ended := cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && cookie.Expires.Before(time.Now()))
		if cookie.Name == loopbackSessionCookie || cookie.Name == secureSessionCookie || ended {
			t.Fatalf("%s: the answer sets or clears the cookie %q, want the browser's cookies kept", label, cookie.String())
		}
	}
}

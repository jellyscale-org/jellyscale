//go:build integration

package people_test

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// A browser's sign-in needs both halves: the page key alone, the cookie alone
// and the cookie with another key are not signed in. Neither half is read from
// a link, a bearer credential is never a cookie, and a cookie is never a bearer.
func TestThePageKeyAloneTheCookieAloneAndAnotherKeyAreNotSignedIn(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "browser-viewer", "Chrome on Linux")
	cookie := visitor.holds(loopbackSessionCookie)
	phone := web.phone("browser-viewer")

	call := func(target string, cookies []string, keys []string, extra map[string]string) webReply {
		header := visitor.sameOrigin(http.MethodGet, "")
		for _, key := range keys {
			header.Add(pageKeyHeader, key)
		}
		if len(cookies) > 0 {
			header.Set("Cookie", strings.Join(cookies, "; "))
		}
		for name, value := range extra {
			header.Set(name, value)
		}
		return webSend(t, appClient, http.MethodGet, web.base+target, header, nil)
	}
	session := loopbackSessionCookie + "=" + cookie
	right := []string{session}
	if got := call("/api/v1/me", right, []string{tab.key}, nil); got.status != http.StatusOK {
		t.Fatalf("the cookie with its key: status %d, want 200: %s", got.status, got.body)
	}
	refused := map[string]webReply{
		"the key alone":                      call("/api/v1/me", nil, []string{tab.key}, nil),
		"the cookie alone":                   call("/api/v1/me", right, nil, nil),
		"the cookie with another key":        call("/api/v1/me", right, []string{randomToken(t, 32)}, nil),
		"the cookie with a key one short":    call("/api/v1/me", right, []string{tab.key[:42]}, nil),
		"another cookie with the key":        call("/api/v1/me", []string{loopbackSessionCookie + "=" + randomToken(t, 32)}, []string{tab.key}, nil),
		"a phone's credential as the cookie": call("/api/v1/me", []string{loopbackSessionCookie + "=" + phone}, []string{tab.key}, nil),
		"the cookie sent twice":              call("/api/v1/me", []string{session, session}, []string{tab.key}, nil),
		"the key sent twice":                 call("/api/v1/me", right, []string{tab.key, tab.key}, nil),
		"the cookie as a bearer credential":  call("/api/v1/me", nil, nil, map[string]string{"Authorization": "Bearer " + cookie}),
		"both halves beside a wrong bearer":  call("/api/v1/me", right, []string{tab.key}, map[string]string{"Authorization": "Bearer " + randomToken(t, 32)}),
		"both halves in the link":            call("/api/v1/me?"+loopbackSessionCookie+"="+cookie+"&pageKey="+tab.key+"&access_token="+cookie, nil, nil, nil),
	}
	for name, answer := range refused {
		wantNotSignedIn(t, name, answer)
		wantNoCookies(t, name, answer)
		wantUncached(t, name, answer)
	}
	// A phone's own credential is served as it always was, also when the request
	// carries a stale cookie and a wrong page key and names no origin: a native
	// app with a browser's leftovers is not a browser request.
	leftovers := http.Header{}
	leftovers.Set("Authorization", "Bearer "+phone)
	leftovers.Set("Cookie", loopbackSessionCookie+"="+randomToken(t, 32))
	leftovers.Set(pageKeyHeader, randomToken(t, 32))
	if got := webSend(t, appClient, http.MethodGet, web.base+"/api/v1/me", leftovers, nil); got.status != http.StatusOK {
		t.Fatalf("a phone's credential beside a stale cookie and a wrong page key: status %d, want 200: %s", got.status, got.body)
	}
	if got := me(t, web.base, phone); got.status != http.StatusOK {
		t.Fatalf("a phone's credential: status %d, want 200: %s", got.status, got.body)
	}

	// What is stored is never what could be presented, nor what an earlier release would take for a credential.
	stored := web.deploy.storedValues("devices")
	rawHash := sha256.Sum256([]byte(cookie))
	for _, value := range stored {
		if string(value) == cookie || string(value) == tab.key || string(value) == string(rawHash[:]) || strings.Contains(string(value), cookie) {
			t.Fatalf("the devices table holds %q, which is the cookie, the page key or the cookie's plain hash", value)
		}
	}
	if got := web.deploy.count("select count(*)::text from devices where app = 'web' and credential_hash = decode('" + hexOf(rawHash[:]) + "', 'hex')"); got != 0 {
		t.Fatalf("the web sign-in is stored under the plain hash of its cookie: an earlier release would take the cookie for a native credential")
	}
	if got := tab.me(); got.status != http.StatusOK {
		t.Fatalf("after every refused request the sign-in is still there: status %d, want 200: %s", got.status, got.body)
	}
}

func hexOf(data []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(data)*2)
	for _, value := range data {
		out = append(out, digits[value>>4], digits[value&15])
	}
	return string(out)
}

// A request from another origin can't act as the viewer, whatever the cookie and
// key it carries: each of the headers a browser sends is checked, a request that
// says nothing is told to update, and a refused write changes nothing.
func TestARequestFromAnotherOriginCantActAsTheViewerWhateverItCarries(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, done := web.signIn(visitor, "origin-viewer", "")
	ownID := stringField(t, done.object(t)["device"].(map[string]any), "id")
	cookies := loopbackSessionCookie + "=" + visitor.holds(loopbackSessionCookie)
	own, other := web.base, "http://127.0.0.1:1"

	rows := []struct {
		name   string
		header map[string]string
		action string // Empty: served.
	}{
		{"the server's own page", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": own}, ""},
		{"a read that names no origin", map[string]string{"Sec-Fetch-Site": "same-origin"}, ""},
		{"an old browser that sends only the origin", map[string]string{"Origin": own}, ""},
		{"another site", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://elsewhere.test"}, "ask-operator"},
		{"another site, with the server's origin", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": own}, "ask-operator"},
		{"another port of the host", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": other}, "ask-operator"},
		{"another port that says it is the same origin", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": other}, "ask-operator"},
		{"another port, in an old browser", map[string]string{"Origin": other}, "ask-operator"},
		{"an origin of null", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "null"}, "ask-operator"},
		{"a browser that says nothing", map[string]string{}, "update-app"},
	}
	calls := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/me"}, {http.MethodGet, "/api/v1/devices"},
		{http.MethodPost, "/api/v1/sign-out"}, {http.MethodDelete, "/api/v1/devices/" + ownID},
	}
	for _, row := range rows {
		for _, call := range calls {
			header := http.Header{}
			for name, value := range row.header {
				header.Set(name, value)
			}
			header.Set(pageKeyHeader, tab.key)
			header.Set("Cookie", cookies)
			label := row.name + ": " + call.method + " " + call.path
			if row.action == "" {
				if call.method != http.MethodGet {
					continue // A served write would end the sign-in this check goes on with.
				}
				if got := webSend(t, appClient, call.method, web.base+call.path, header, nil); got.status != http.StatusOK {
					t.Fatalf("%s: status %d, want 200: %s", label, got.status, got.body)
				}
				continue
			}
			answer := webSend(t, appClient, call.method, web.base+call.path, header, nil)
			wantRefusal(t, label, answer.reply, http.StatusForbidden, "wrong-origin", row.action)
			wantUncached(t, label, answer)
			wantNoCookies(t, label, answer)
		}
	}
	if got := tab.me(); got.status != http.StatusOK || web.webDevices() != 1 {
		t.Fatalf("after the refused requests: status %d with %d web sign-ins, want 200 and the one: a refused write changed something", got.status, web.webDevices())
	}
}

// No other method is offered, so a preflight fails: no answer lets another origin
// read an answer or send the page key.
func TestNoPreflightIsAnsweredAndNoOtherMethodIsOffered(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "preflight-viewer", "")
	header := http.Header{}
	header.Set("Origin", "https://elsewhere.test")
	header.Set("Access-Control-Request-Method", "GET")
	header.Set("Access-Control-Request-Headers", "jellyscale-page-key")
	for _, path := range []string{"/api/v1/me", "/api/v1/devices", webSignInRoute, "/api/v1/sign-in/return"} {
		answer := webSend(t, appClient, http.MethodOptions, web.base+path, header, nil)
		wantNoCrossOriginAccess(t, "a preflight of "+path, answer)
		if answer.status < 400 {
			t.Fatalf("a preflight of %s: status %d, want a refusal", path, answer.status)
		}
	}
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		answer := tab.request(method, "/api/v1/me")
		wantNoCrossOriginAccess(t, method, answer)
		if answer.status < 400 || web.webDevices() != 1 {
			t.Fatalf("%s /api/v1/me: status %d with %d web sign-ins, want a refusal that changes nothing", method, answer.status, web.webDevices())
		}
	}
}

// A request whose sign-in can't be a sign-in by its shape, or whose origin is
// wrong, is refused without asking the database: with the database away it is
// still answered as refused, while a well-shaped one is told to try again.
func TestAMalformedBrowserSignInNeedsNoDatabase(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, proxy := deploy.servePublicThroughProxy()
	web := &webServer{t: t, deploy: deploy, issuer: issuer, base: base, sign: new(atomic.Int32)}
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "no-query-viewer", "")
	cookie := loopbackSessionCookie + "=" + visitor.holds(loopbackSessionCookie)
	proxy.Away()
	t.Cleanup(proxy.Back)

	call := func(origin map[string]string, cookies []string, keys []string) webReply {
		header := http.Header{}
		for name, value := range origin {
			header.Set(name, value)
		}
		for _, key := range keys {
			header.Add(pageKeyHeader, key)
		}
		if len(cookies) > 0 {
			header.Set("Cookie", strings.Join(cookies, "; "))
		}
		return webSend(t, appClient, http.MethodGet, base+"/api/v1/me", header, nil)
	}
	same := map[string]string{"Sec-Fetch-Site": "same-origin"}
	wantRefusal(t, "a well-shaped request with the database away", call(same, []string{cookie}, []string{tab.key}).reply,
		http.StatusServiceUnavailable, "unavailable", "retry")
	short := loopbackSessionCookie + "=" + strings.Repeat("a", 42)
	for name, answer := range map[string]webReply{
		"a cookie one short":    call(same, []string{short}, []string{tab.key}),
		"a cookie with a plus":  call(same, []string{loopbackSessionCookie + "=" + strings.Repeat("a", 42) + "+"}, []string{tab.key}),
		"a key with a space":    call(same, []string{cookie}, []string{strings.Repeat("a", 42) + " "}),
		"a key far too long":    call(same, []string{cookie}, []string{strings.Repeat("a", 4000)}),
		"a key one short":       call(same, []string{cookie}, []string{tab.key[:42]}),
		"two cookies":           call(same, []string{cookie, cookie}, []string{tab.key}),
		"two keys":              call(same, []string{cookie}, []string{tab.key, tab.key}),
		"an empty cookie value": call(same, []string{loopbackSessionCookie + "="}, []string{tab.key}),
	} {
		wantNotSignedIn(t, name, answer)
	}
	wantRefusal(t, "another origin with the database away", call(map[string]string{"Sec-Fetch-Site": "cross-site"}, []string{cookie}, []string{tab.key}).reply,
		http.StatusForbidden, "wrong-origin", "ask-operator")
}

// Nothing a person's answers are, or say about their devices, is kept or shared
// by a browser or anything between: every answer of the web sign-in's operations
// and of every signed-in one, refusals included, says no-store and varies by what
// signs the request in, and none allows another origin to read it.
func TestNoAnswerAboutWhoAPersonIsIsKeptOrSharedByAnyCache(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab := visitor.tab()
	answers := map[string]webReply{}

	started, asked := tab.start("/titles/1")
	answers["a start"] = started
	answers["a start from another site"] = tab.startWith(tab.startQuery("/"), http.Header{"Sec-Fetch-Site": {"cross-site"}})
	answers["a start with a malformed challenge"] = tab.startWith("challenge=x&state=y", tab.navigation())
	tag := web.newTag()
	web.promise(asked, "cached-viewer", tag, time.Now())
	back := tab.providerReturn(asked, tag)
	answers["a return"] = back
	answers["a return nobody started"] = webSend(t, appClient, http.MethodGet, web.base+"/api/v1/sign-in/return?code=x&state=y", http.Header{"Sec-Fetch-Site": {"cross-site"}}, nil)
	notAsked := web.browser().tab()
	_, notAskedAsked := notAsked.start("/")
	notAskedTag := web.newTag()
	web.promise(notAskedAsked, "cached-viewer", notAskedTag, time.Time{})
	answers["a return the provider did not ask again for"] = notAsked.providerReturn(notAskedAsked, notAskedTag)

	code := fragmentOf(t, back.location).Get("code")
	answers["a finish with a code nobody was given"] = tab.finish(randomToken(t, 32), "")
	answers["a finish that is malformed"] = tab.finishWith(tab.finishHeader(), []byte("{"))
	answers["a finish from another site"] = tab.finishWith(http.Header{"Sec-Fetch-Site": {"cross-site"}, "Content-Type": {"application/json"}}, tab.finishBody(code, ""))
	finished := tab.finish(code, "Chrome")
	answers["a finish"] = finished
	answers["me"] = tab.me()
	answers["the device list"] = tab.request(http.MethodGet, "/api/v1/devices")
	answers["a request from another site"] = webSend(t, visitor.client, http.MethodGet, web.base+"/api/v1/me",
		http.Header{"Sec-Fetch-Site": {"cross-site"}, pageKeyHeader: {tab.key}}, nil)
	answers["a request with the wrong key"] = webSend(t, visitor.client, http.MethodGet, web.base+"/api/v1/me", visitor.sameOrigin(http.MethodGet, randomToken(t, 32)), nil)
	second := web.browser()
	_, secondDone := web.signIn(second, "cached-viewer", "")
	secondID := stringField(t, secondDone.object(t)["device"].(map[string]any), "id")
	answers["a device signed out"] = tab.request(http.MethodDelete, "/api/v1/devices/"+secondID)
	answers["a sign-out"] = tab.request(http.MethodPost, "/api/v1/sign-out")
	for label, answer := range answers {
		wantUncached(t, label, answer)
	}
	if answers["a device signed out"].status != http.StatusNoContent || answers["a sign-out"].status != http.StatusNoContent {
		t.Fatalf("the sign-outs answered %d and %d, want 204 for both", answers["a device signed out"].status, answers["a sign-out"].status)
	}
}

// A refusal of a request sent with an old cookie, answered after another tab
// has signed the browser in again, leaves the new cookie in place. A refusal
// never sets or clears a cookie, so the answer to a stale request cannot undo a
// newer sign-in.
func TestAnOldCookiesRefusalAfterANewSignInLeavesTheNewCookie(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, proxy := deploy.servePublicThroughProxy()
	web := &webServer{t: t, deploy: deploy, issuer: issuer, base: base, sign: new(atomic.Int32)}
	visitor := web.browser()
	oldTab, _ := web.signIn(visitor, "two-tabs-viewer", "")
	oldCookie := visitor.holds(loopbackSessionCookie)
	if out, code := deploy.operate("account", "sign-out", "--account", deploy.accountOf("two-tabs-viewer")["id"], "--all"); code != 0 {
		t.Fatalf("the operator's sign-out: exit %d: %s", code, out)
	}

	held, release := holdDeviceRead(t, proxy)
	answers := make(chan webReply, 1)
	go func() {
		answer, err := rawSend(visitor.client, http.MethodGet, base+"/api/v1/me", visitor.sameOrigin(http.MethodGet, oldTab.key), nil)
		if err != nil {
			answer = webReply{reply: reply{status: -1, body: []byte(err.Error())}}
		}
		answers <- answer
	}()
	select {
	case <-held:
	case early := <-answers:
		t.Fatalf("the old request answered %d before its read was held: %s", early.status, early.body)
	}
	newTab, _ := web.signIn(visitor, "two-tabs-viewer", "")
	newCookie := visitor.holds(loopbackSessionCookie)
	if newCookie == oldCookie || newCookie == "" {
		t.Fatalf("the second sign-in left the cookie %q, want a new one (was %q)", newCookie, oldCookie)
	}
	// The old request is held inside the DB proxy until release, and the new sign-in already returned.
	release()
	stale := <-answers
	wantNotSignedIn(t, "the old cookie's request", stale)
	wantNoCookies(t, "the old cookie's request", stale)
	if visitor.holds(loopbackSessionCookie) != newCookie {
		t.Fatalf("the browser holds %q after the old request was refused, want the new cookie %q", visitor.holds(loopbackSessionCookie), newCookie)
	}
	if got := newTab.me(); got.status != http.StatusOK {
		t.Fatalf("the new sign-in after the old request was refused: status %d, want 200: %s", got.status, got.body)
	}
}

// holdDeviceRead keeps the first read of a device by its credential from reaching Postgres until release.
func holdDeviceRead(t *testing.T, proxy *testenv.DBProxy) (held <-chan struct{}, release func()) {
	t.Helper()
	arrived, until := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(until) })
	t.Cleanup(release)
	proxy.OnStatement(
		func(sent []byte) bool {
			text := strings.ToLower(string(sent))
			return strings.Contains(text, "credential_hash") && !strings.Contains(text, "insert")
		},
		func() {
			close(arrived)
			<-until
		}, nil)
	return arrived, release
}

// Signing in again in a browser without signing out leaves the older sign-in in
// the list, where it can be signed out, until it ends by its idle limit.
func TestSigningInAgainWithoutSigningOutLeavesTheOldSignInListedUntilItEnds(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	_, first := web.signIn(visitor, "again-viewer", "Firefox")
	oldID := stringField(t, first.object(t)["device"].(map[string]any), "id")
	tab, second := web.signIn(visitor, "again-viewer", "Firefox")
	newID := stringField(t, second.object(t)["device"].(map[string]any), "id")
	listed := tab.devices()
	if len(listed) != 2 {
		t.Fatalf("the list holds %d sign-ins after signing in again, want the old one and the new one: %v", len(listed), listed)
	}
	for _, device := range listed {
		if device["app"] != "web" || (device["id"] == newID) != (device["current"] == true) {
			t.Fatalf("the list entry %v, want a web sign-in, current only for the new one", device)
		}
	}
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE devices SET last_used_at = now() - interval '15 days' WHERE id = $1", oldID)
	if listed := tab.devices(); len(listed) != 1 || listed[0]["id"] != newID {
		t.Fatalf("the list %v after the old sign-in's idle limit, want only the new one", listed)
	}
}

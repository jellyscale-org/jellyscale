//go:build integration

package people_test

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A person signs in to Octave Web at the server's address through the provider
// and comes back to the page they were on. The provider's return gives the page
// only a single-use code, in the fragment; the session cookie is set by the
// page's own POST and by nothing before it.
func TestAPersonSignsInOnTheWebAndComesBackToThePageTheyWereOn(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab := visitor.tab()
	returnPath := "/titles/42?season=2&label=a%26b"

	start, asked := tab.start(returnPath)
	wantRedirectTo(t, "the start", start, web.issuer.URL+"/authorize?")
	// The provider asks for proof again whatever session the person has there, and
	// learns neither the page key, nor the state of the page, nor where they were.
	query := mustQuery(t, start.location)
	if query.Get("prompt") != "login" || query.Get("max_age") != "0" {
		t.Fatalf("the start asks the provider with prompt %q and max_age %q, want login and 0", query.Get("prompt"), query.Get("max_age"))
	}
	for _, secret := range []string{tab.key, tab.challenge(), tab.state, "titles", "label"} {
		if strings.Contains(start.location, secret) {
			t.Fatalf("the provider is sent %q, which is the page's own: %s", secret, start.location)
		}
	}
	if got := start.header.Get("Cache-Control"); !strings.Contains(got, "no-store") || start.header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("the start's Cache-Control %q and Referrer-Policy %q, want no-store and no-referrer", got, start.header.Get("Referrer-Policy"))
	}
	if lines := start.header.Values("Set-Cookie"); len(lines) != 1 {
		t.Fatalf("the start sets %d cookies %q, want only the pending sign-in", len(lines), lines)
	}
	wantWebPendingCookie(t, "the start", start.cookie(loopbackPendingCookie), loopbackPendingCookie, false)
	wantReturnNotInTheClear(t, start.cookie(loopbackPendingCookie).Value, returnPath)

	tag := web.newTag()
	web.promise(asked, "web-viewer", tag, time.Now())
	back := tab.providerReturn(asked, tag)
	// The return makes no sign-in: no cookie of any kind is set or cleared, and
	// the code is in the fragment, never the query.
	wantRedirectTo(t, "the return", back, web.base+returnPath+"#")
	wantCookiesKept(t, "the return", back)
	if got := back.header.Get("Cache-Control"); !strings.Contains(got, "no-store") || back.header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("the return's Cache-Control %q and Referrer-Policy %q, want no-store and no-referrer", got, back.header.Get("Referrer-Policy"))
	}
	if strings.Contains(mustQuery(t, back.location).Encode(), "code") || mustQuery(t, back.location).Get("season") != "2" {
		t.Fatalf("the return address %s, want the page's own query kept and no code in it", back.location)
	}
	fragment := fragmentOf(t, back.location)
	if len(fragment) != 2 || fragment.Get("state") != tab.state || !tokenText.MatchString(fragment.Get("code")) {
		t.Fatalf("the return's fragment %v, want only the page's state and a code", fragment)
	}
	if web.anyDevices() != 0 || visitor.holds(loopbackSessionCookie) != "" {
		t.Fatalf("a sign-in exists before the page has finished it: %d devices, cookie %q", web.anyDevices(), visitor.holds(loopbackSessionCookie))
	}
	wantNotSignedIn(t, "the page key with no cookie", tab.me())

	done := tab.finish(fragment.Get("code"), "Firefox on Android")
	if done.status != http.StatusCreated {
		t.Fatalf("finishing: status %d, want 201: %s", done.status, done.body)
	}
	wantUncached(t, "the finish", done)
	if lines := done.header.Values("Set-Cookie"); len(lines) != 2 {
		t.Fatalf("the finish sets %d cookies %q, want the session and the pending sign-in's end", len(lines), lines)
	}
	wantWebSessionCookie(t, "the finish", done.cookie(loopbackSessionCookie), loopbackSessionCookie, false)
	wantEnded(t, "the finish", done.cookie(loopbackPendingCookie), loopbackPendingCookie, false)
	body := done.object(t)
	device, _ := body["device"].(map[string]any)
	if len(body) != 1 || device == nil {
		t.Fatalf("the finish answer %s, want only the device and no credential", done.body)
	}
	wantEntry(t, "the finish's device", device, "web", "Firefox on Android", true)

	signedIn := tab.me()
	if signedIn.status != http.StatusOK {
		t.Fatalf("a request with the cookie and the page key: status %d, want 200: %s", signedIn.status, signedIn.body)
	}
	wantNoCookies(t, "a signed-in request", signedIn)
	listed := tab.devices()
	if len(listed) != 1 || listed[0]["id"] != device["id"] {
		t.Fatalf("the browser's device list %v, want the one web sign-in", listed)
	}
	wantEntry(t, "the browser's list", listed[0], "web", "Firefox on Android", true)
}

// Only a page of the server's own origin can start a web sign-in: another site,
// another port or name, and a browser too old to say where a request came from
// are sent to the server's address with a reason and no cookie.
func TestAWebSignInStartsOnlyFromAPageOfTheServersOwnOrigin(t *testing.T) {
	web := newWebServer(t)
	rows := []struct {
		name   string
		header map[string]string
		action string // Empty: the sign-in starts.
	}{
		{"the server's own page", map[string]string{"Sec-Fetch-Site": "same-origin"}, ""},
		{"the server's own page, with its address as the referrer", map[string]string{"Sec-Fetch-Site": "same-origin", "Referer": web.base + "/watch?x=1"}, ""},
		{"another site", map[string]string{"Sec-Fetch-Site": "cross-site"}, "ask-operator"},
		{"another port or name of the host", map[string]string{"Sec-Fetch-Site": "same-site"}, "ask-operator"},
		{"another port as the referrer", map[string]string{"Sec-Fetch-Site": "same-origin", "Referer": "http://127.0.0.1:1/"}, "ask-operator"},
		{"another site as the referrer", map[string]string{"Sec-Fetch-Site": "same-origin", "Referer": "https://elsewhere.test/"}, "ask-operator"},
		{"a referrer whose user name is the server's address", map[string]string{"Sec-Fetch-Site": "same-origin", "Referer": web.base + "@elsewhere.test/"}, "ask-operator"},
		{"a browser that says nothing", map[string]string{}, "update-app"},
	}
	for _, row := range rows {
		visitor := web.browser()
		tab := visitor.tab()
		header := http.Header{}
		for name, value := range row.header {
			header.Set(name, value)
		}
		answer := tab.startWith(tab.startQuery("/watch?x=1"), header)
		if row.action == "" {
			wantRedirectTo(t, row.name, answer, web.issuer.URL+"/authorize?")
			continue
		}
		wantToServersAddress(t, row.name, answer, web.base, "wrong-origin", row.action)
		wantUncached(t, row.name, answer)
		if visitor.holds(loopbackPendingCookie) != "" {
			t.Fatalf("%s: the refusal left a pending sign-in in the browser", row.name)
		}
	}
	if web.issuer.discoveryRequests() == 0 {
		t.Fatalf("no start reached the provider at all")
	}
}

// A start with a parameter that is missing, malformed or repeated, or a return
// address that could lead anywhere but a page of Octave Web, is sent to the
// server's address with only a reason and an action: nothing of the request is
// echoed and no cookie is set.
func TestAWebSignInStartRefusesWhatCouldLeadSomewhereElse(t *testing.T) {
	web := newWebServer(t)
	good := func(returnPath string) string {
		tab := web.browser().tab()
		return tab.startQuery(returnPath)
	}
	long := "/" + strings.Repeat("a", 1024)
	refused := map[string]string{
		"two slashes":                            good("//elsewhere.test"),
		"a slash and a backslash":                good(`/\elsewhere.test`),
		"another scheme":                         good("https://elsewhere.test/"),
		"no leading slash":                       good("titles/1"),
		"the api, dot segments encoded":          good("/%2e%2e/api/v1/me"),
		"the api under a dot segment":            good("/x/%2E%2e/api"),
		"the api, in capitals":                   good("/API"),
		"the api itself":                         good("/api"),
		"under the api":                          good("/Api/v1/me"),
		"the api behind a dot":                   good("/./api/x"),
		"a fragment":                             good("/x#y"),
		"a tab":                                  good("/x\ty"),
		"a space":                                good("/x y"),
		"a delete character":                     good("/x\x7f"),
		"a null byte":                            good("/x\x00"),
		"a backslash in the middle":              good(`/a\b`),
		"a malformed escape":                     good("/a%zz"),
		"a lone percent":                         good("/a%"),
		"a non-ASCII byte":                       good("/é"),
		"a double quote":                         good(`/"`),
		"an angle bracket":                       good("/<"),
		"a curly brace":                          good("/{"),
		"one byte too long":                      good(long),
		"a repeated challenge":                   good("/") + "&challenge=" + strings.Repeat("a", 43),
		"a repeated challenge in other capitals": good("/") + "&CHALLENGE=" + strings.Repeat("a", 43),
		"a repeated state":                       good("/") + "&state=" + strings.Repeat("a", 43),
		"a repeated return":                      good("/") + "&return=%2Fother",
		"a repeated return in other capitals":    good("/") + "&Return=%2Fother",
		"a TV code to approve and to prove for":  good("/") + "&approve=BDFG-HJKL&proveFor=BDFG-HJKL",
		"a repeated proveFor in other capitals":  good("/") + "&proveFor=BDFG-HJKL&PROVEFOR=BDFG-HJKL",
		"a proveFor with a vowel":                good("/") + "&proveFor=BDFG-HJKA",
		"no challenge":                           "state=" + strings.Repeat("a", 43),
		"no state":                               "challenge=" + strings.Repeat("a", 43),
		"a challenge one short":                  "challenge=" + strings.Repeat("a", 42) + "&state=" + strings.Repeat("a", 43),
		"a challenge one long":                   "challenge=" + strings.Repeat("a", 44) + "&state=" + strings.Repeat("a", 43),
		"a challenge with a plus":                "challenge=" + strings.Repeat("a", 42) + "%2B&state=" + strings.Repeat("a", 43),
		"a state one short":                      "challenge=" + strings.Repeat("a", 43) + "&state=" + strings.Repeat("a", 42),
		"a state one long":                       "challenge=" + strings.Repeat("a", 43) + "&state=" + strings.Repeat("a", 129),
		"a state with a reserved character":      "challenge=" + strings.Repeat("a", 43) + "&state=" + strings.Repeat("a", 42) + "%21",
	}
	for name, query := range refused {
		visitor := web.browser()
		answer := visitor.tab().startWith(query, visitor.tab().navigation())
		wantToServersAddress(t, name, answer, web.base, "invalid-request", "update-app")
		wantUncached(t, name, answer)
		if strings.Contains(answer.location, "elsewhere") || strings.Contains(answer.location, "aaaa") {
			t.Fatalf("%s: the refusal echoes the request: %s", name, answer.location)
		}
	}
	// What is allowed keeps its path and query exactly as it came.
	for _, returnPath := range []string{"/", "/watch/abc?t=10&q=a%20b", "/apiary", "/a/b/api/x", long[:1024]} {
		visitor := web.browser()
		tab := visitor.tab()
		_, asked := tab.start(returnPath)
		tag := web.newTag()
		web.promise(asked, "return-viewer", tag, time.Now())
		back := tab.providerReturn(asked, tag)
		wantCodeAt(t, "a return to "+returnPath[:min(len(returnPath), 30)], back, returnPath, web.base, tab.state)
	}
}

// A person's own browser is never left on a bare page of JSON by a refusal at the
// start: the provider being unreachable goes to the return address, in its
// fragment, as on phones; and an authorize address that is plain HTTP elsewhere
// is never followed.
func TestAWebSignInThatCannotReachTheProviderComesBackWithAReason(t *testing.T) {
	web := newWebServer(t)
	web.issuer.script(func() { web.issuer.discoveryDown = true })
	visitor := web.browser()
	tab := visitor.tab()
	answer := tab.startWith(tab.startQuery("/watch?x=1"), tab.navigation())
	wantInFragment(t, "the provider down", answer, web.base+"/watch?x=1", tab.state, "provider-unavailable", "retry")
	wantUncached(t, "the provider down", answer)
	wantCookiesKept(t, "the provider down", answer)

	plain, reached := bystander(t, "127.0.0.2")
	// The server keeps the discovery it read for a time, so a fresh server reads the plain address.
	other := newWebServer(t)
	other.issuer.script(func() {
		other.issuer.editDiscovery = func(document map[string]any) { document["authorization_endpoint"] = plain + "/authorize" }
	})
	tab = other.browser().tab()
	answer = tab.startWith(tab.startQuery("/"), tab.navigation())
	wantInFragment(t, "a plain-HTTP authorize address elsewhere", answer, other.base+"/", tab.state, "provider-unavailable", "retry")
	if reached.Load() != 0 {
		t.Fatalf("the server connected to a plain-HTTP address elsewhere %d times, want nothing sent", reached.Load())
	}
}

func mustQuery(t *testing.T, location string) url.Values {
	t.Helper()
	parsed, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse %q: %v", location, err)
	}
	return parsed.Query()
}

// wantReturnNotInTheClear fails when the pending cookie holds the page the person
// was on, in the clear or as plain base64, where anything between could read it.
func wantReturnNotInTheClear(t *testing.T, value, returnPath string) {
	t.Helper()
	seen := []string{value}
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if decoded, err := encoding.DecodeString(value); err == nil {
			seen = append(seen, string(decoded))
		}
	}
	for _, text := range seen {
		for _, secret := range []string{returnPath, "titles", "season"} {
			if strings.Contains(text, secret) {
				t.Fatalf("the pending cookie holds %q in the clear", secret)
			}
		}
	}
}

// Starting a web sign-in writes nothing: not an account, a sign-in, a grant or a
// code, whether it is sent to the provider or refused, and nothing already stored
// is changed.
func TestStartingAWebSignInWritesNothing(t *testing.T) {
	web := newWebServer(t)
	web.signIn(web.browser(), "stored-viewer", "")
	tables := []string{"accounts", "profiles", "devices", "provider_grants", "sign_in_codes", "used_sign_ins"}
	snapshot := func() []string {
		var out []string
		for _, table := range tables {
			out = append(out, web.deploy.row("select count(*)::text || ' ' || coalesce(md5(string_agg(t::text, ',' order by t::text)), '') from "+table+" t"))
		}
		return out
	}
	before := snapshot()
	tab := web.browser().tab()
	tab.start("/titles/1")
	tab.startWith(tab.startQuery("/"), http.Header{"Sec-Fetch-Site": {"cross-site"}})
	tab.startWith("challenge=x&state=y", tab.navigation())
	for index, after := range snapshot() {
		if after != before[index] {
			t.Fatalf("starting web sign-ins changed %s: %s, was %s", tables[index], after, before[index])
		}
	}
}

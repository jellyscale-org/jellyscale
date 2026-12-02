//go:build integration

package people_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// A return address whose path uses repeated slashes or percent-encoded slashes
// or backslashes could normalize differently in a browser and land under /api,
// so the server refuses it with no cookie while keeping those characters legal
// in the query string.
func TestAWebSignInRefusesPathsThatNormalizeDifferentlyInABrowser(t *testing.T) {
	web := newWebServer(t)
	refused := map[string]string{
		"double slash before dot-dot to api":           "/api//../v1/me",
		"encoded slash before dot-dot to api":          "/a%2Fb/../api/v1/me",
		"lowercase encoded slash before dot-dot":       "/a%2fb/../api/v1/me",
		"encoded slash and encoded dot-dot to sign-in": "/a%2Fb/%2e%2e/api/v1/sign-in?x=1",
		"double slash before trailing dot-dot on api":  "/api//..",
		"double slash anywhere in path":                "/titles//1",
		"encoded backslash before dot-dot to api":      "/a%5Cb/../api/v1/me",
		"encoded leading slash":                        "/%2felsewhere.test",
		"encoded leading backslash":                    "/%5celsewhere.test",
		"encoded slash right after api":                "/api%2f..",
	}
	for name, returnPath := range refused {
		visitor := web.browser()
		tab := visitor.tab()
		answer := tab.startWith(tab.startQuery(returnPath), tab.navigation())
		wantToServersAddress(t, name, answer, web.base, "invalid-request", "update-app")
		wantUncached(t, name, answer)
		if visitor.holds(loopbackPendingCookie) != "" {
			t.Fatalf("%s: the refusal set a pending cookie", name)
		}
	}

	// Slashes, encoded slashes and semicolons in the query string stay allowed.
	for _, returnPath := range []string{"/titles/42?next=https%3A%2F%2Fexample.test&a=1%3B2", "/watch;x=1"} {
		visitor := web.browser()
		tab := visitor.tab()
		_, asked := tab.start(returnPath)
		tag := web.newTag()
		web.promise(asked, "browser-path-viewer", tag, time.Now())
		back := tab.providerReturn(asked, tag)
		wantCodeAt(t, "allowed return "+returnPath, back, returnPath, web.base, tab.state)
	}
}

// A malformed declared query parameter is refused rather than silently dropped,
// while any stray parameter—even malformed or carrying a semicolon—is ignored
// and never changes an answer.
func TestSignInRoutesRefuseMalformedQueries(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab := visitor.tab()
	prefix := "challenge=" + tab.challenge() + "&state=" + tab.state

	webBad := map[string]string{
		"bad percent escape in return":              prefix + "&return=%zz",
		"raw semicolon in return":                   prefix + "&return=/watch;x=1",
		"truncated percent escape in uppercase key": prefix + "&Return=%",
		"repeated return with raw semicolon":        prefix + "&return=/ok&return=/x;y",
	}
	for name, query := range webBad {
		holder := web.browser()
		answer := holder.tab().startWith(query, holder.tab().navigation())
		wantToServersAddress(t, name, answer, web.base, "invalid-request", "update-app")
		wantUncached(t, name, answer)
		if holder.holds(loopbackPendingCookie) != "" {
			t.Fatalf("%s: the refusal set a pending cookie", name)
		}
	}

	// Stray parameters with malformed escapes or semicolons never break web sign-in.
	for name, suffix := range map[string]string{
		"bad percent escape in stray parameter": "&extra=%zz",
		"raw semicolon in stray parameter":      "&utm=a;b",
		"trailing percent in stray parameter":   "&x=100%",
	} {
		strayTab := web.browser().tab()
		query := "challenge=" + strayTab.challenge() + "&state=" + strayTab.state + suffix
		answer := strayTab.startWith(query, strayTab.navigation())
		wantRedirectTo(t, "web "+name, answer, web.issuer.URL+"/authorize?")
	}

	// A percent-encoded semicolon in return is parsed cleanly and preserved.
	semicolonTab := web.browser().tab()
	start := semicolonTab.startWith("challenge="+semicolonTab.challenge()+"&state="+semicolonTab.state+"&return=%2Fwatch%3Bx%3D1", semicolonTab.navigation())
	wantRedirectTo(t, "encoded semicolon in return", start, web.issuer.URL+"/authorize?")
	asked := parseAuthorize(t, start.location)
	tag := web.newTag()
	web.promise(asked, "semicolon-viewer", tag, time.Now())
	back := semicolonTab.providerReturn(asked, tag)
	wantCodeAt(t, "encoded semicolon return", back, "/watch;x=1", web.base, semicolonTab.state)

	// Phone sign-in refuses malformed declared parameters and ignores stray ones.
	phone := newPhone(t, web.base)
	phonePrefix := "app=android-mobile&challenge=" + phone.challenge() + "&state=" + phone.appState
	for name, query := range map[string]string{
		"bad escape in redirected":    phonePrefix + "&redirected=%zz",
		"raw semicolon in redirected": phonePrefix + "&redirected=1;x=2",
		"repeated app with semicolon": phonePrefix + "&app=a;b",
	} {
		response, body := rawGet(t, web.base+"/api/v1/sign-in?"+query, "", "")
		if response.StatusCode != http.StatusBadRequest || !strings.Contains(body, `"reason":"invalid-request"`) {
			t.Fatalf("phone %s: status %d, body %q; want 400 invalid-request", name, response.StatusCode, body)
		}
		if response.Header.Get("Location") != "" || len(response.Cookies()) != 0 {
			t.Fatalf("phone %s: redirected to %q with %d cookies, want neither", name, response.Header.Get("Location"), len(response.Cookies()))
		}
	}
	for name, suffix := range map[string]string{
		"raw semicolon in utm":             "&utm=a;b",
		"bad percent escape in stray":      "&x=%zz",
		"trailing percent in stray":        "&x=100%",
		"raw semicolon in stray parameter": "&extra=a;b",
	} {
		response, body := rawGet(t, web.base+"/api/v1/sign-in?"+phonePrefix+suffix, "", "")
		if response.StatusCode != http.StatusFound || !strings.HasPrefix(response.Header.Get("Location"), web.issuer.URL+"/authorize?") {
			t.Fatalf("phone %s: status %d location %q body %q; want 302 to provider", name, response.StatusCode, response.Header.Get("Location"), body)
		}
	}

	// A malformed declared parameter on signInReturn matches no pending sign-in,
	// touches no cookie and makes no exchange.
	returnHolder := web.browser()
	returnTab := returnHolder.tab()
	_, returnAsked := returnTab.start("/")
	exchanges := web.issuer.exchanges()
	for name, query := range map[string]string{
		"bad escape in code on return":    "state=" + returnAsked.state + "&code=%zz",
		"raw semicolon in code on return": "state=" + returnAsked.state + "&code=real;x=1",
		"bad escape in error on return":   "state=" + returnAsked.state + "&error=%zz",
	} {
		answer := webSend(t, returnHolder.client, http.MethodGet, web.base+"/api/v1/sign-in/return?"+query, http.Header{"Sec-Fetch-Site": {"cross-site"}}, nil)
		if answer.status != http.StatusBadRequest || string(answer.body) != endedSignInLine+"\n" {
			t.Fatalf("%s: status %d %q, want 400 ended sign-in page", name, answer.status, answer.body)
		}
		wantCookiesKept(t, name, answer)
	}
	if web.issuer.exchanges() != exchanges {
		t.Fatalf("malformed return queries reached the provider %d times", web.issuer.exchanges()-exchanges)
	}

	// Stray parameters added by a provider or proxy never break phone or web signInReturn.
	for name, suffix := range map[string]string{
		"session_state with semicolon": "&session_state=a;b",
		"error_uri with bad escape":    "&error_uri=%zz",
	} {
		ph := newPhone(t, web.base)
		phStart := ph.open()
		phAsked := parseAuthorize(t, phStart.location)
		phTag := web.newTag()
		web.promise(phAsked, "stray-return-phone", phTag, time.Now())
		phBack := send(t, ph.browser, http.MethodGet,
			web.base+"/api/v1/sign-in/return?code="+phTag+"&state="+phAsked.state+suffix, nil, nil)
		if phBack.status != http.StatusFound || !strings.HasPrefix(phBack.location, returnAddress+"?") || queryParam(t, phBack.location, "code") == "" {
			t.Fatalf("phone return with %s: status %d location %q body %q; want 302 to app with code", name, phBack.status, phBack.location, phBack.body)
		}

		webHolder := web.browser()
		webTab := webHolder.tab()
		_, webAsked := webTab.start("/titles/7")
		webTag := web.newTag()
		web.promise(webAsked, "stray-return-web", webTag, time.Now())
		webBack := webSend(t, webHolder.client, http.MethodGet,
			web.base+"/api/v1/sign-in/return?code="+webTag+"&state="+webAsked.state+suffix,
			http.Header{"Sec-Fetch-Site": {"cross-site"}}, nil)
		wantCodeAt(t, "web return with "+name, webBack, "/titles/7", web.base, webTab.state)
	}
}

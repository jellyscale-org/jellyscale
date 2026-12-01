//go:build integration

package people_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// Signing in reads no sign-in the browser holds: a dead, foreign or malformed
// cookie, page key or bearer credential never refuses a start, a return, a
// finish or a phone's device request, even though the return is a cross-site
// navigation that carries the cookie.
func TestAStaleForeignOrMalformedSignInNeverRefusesASignIn(t *testing.T) {
	web := newWebServer(t)
	stale := map[string]string{
		"a dead cookie":          randomToken(t, 32),
		"a cookie that is short": "x",
		"a cookie far too long":  strings.Repeat("a", 3000),
	}
	for name, value := range stale {
		visitor := web.browser()
		visitor.plant(loopbackSessionCookie, value)
		tab := visitor.tab()
		bad := func(header http.Header) http.Header {
			header.Set(pageKeyHeader, randomToken(t, 32))
			header.Set("Authorization", "Bearer "+randomToken(t, 32))
			return header
		}
		start := tab.startWith(tab.startQuery("/"), bad(tab.navigation()))
		wantRedirectTo(t, name+": the start", start, web.issuer.URL+"/authorize?")
		asked := parseAuthorize(t, start.location)
		tag := web.newTag()
		web.promise(asked, "stale-viewer", tag, time.Now())
		back := webSend(t, visitor.client, http.MethodGet, web.base+"/api/v1/sign-in/return?code="+tag+"&state="+asked.state,
			bad(http.Header{"Sec-Fetch-Site": {"cross-site"}}), nil)
		wantRedirectTo(t, name+": the return", back, web.base+"/#state="+tab.state+"&code=")
		code := fragmentOf(t, back.location).Get("code")
		done := tab.finishWith(bad(tab.finishHeader()), tab.finishBody(code, ""))
		if done.status != http.StatusCreated {
			t.Fatalf("%s: the finish: status %d, want 201: %s", name, done.status, done.body)
		}
		wantWebSessionCookie(t, name+": the finish", done.cookie(loopbackSessionCookie), loopbackSessionCookie, false)
		if got := tab.me(); got.status != http.StatusOK {
			t.Fatalf("%s: the new sign-in: status %d, want 200: %s", name, got.status, got.body)
		}
	}

	// A phone's sign-in and its device request, from a browser and an app that carry them too.
	phone := newPhone(t, web.base)
	junk := map[string]string{"Cookie": loopbackSessionCookie + "=" + randomToken(t, 32), pageKeyHeader: randomToken(t, 32), "Authorization": "Bearer " + randomToken(t, 32)}
	start := send(t, phone.browser, http.MethodGet,
		web.base+"/api/v1/sign-in?app=android-mobile&challenge="+phone.challenge()+"&state="+phone.appState, junk, nil)
	asked := parseAuthorize(t, start.location)
	tag := web.newTag()
	web.promise(asked, "stale-phone-viewer", tag, time.Now())
	back := send(t, phone.browser, http.MethodGet, web.base+"/api/v1/sign-in/return?code="+tag+"&state="+asked.state, junk, nil)
	created := send(t, appClient, http.MethodPost, web.base+"/api/v1/devices", junk,
		map[string]string{"code": queryParam(t, back.location, "code"), "verifier": phone.verifier})
	if created.status != http.StatusCreated {
		t.Fatalf("a phone's device request that carries a stale sign-in: status %d, want 201: %s", created.status, created.body)
	}
}

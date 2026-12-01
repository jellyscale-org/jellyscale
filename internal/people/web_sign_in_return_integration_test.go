//go:build integration

package people_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The provider must have asked the person to prove who they are just then: an ID
// token with no auth_time, an old one, or one from the future signs no one in,
// and nothing is kept. A proof from a moment before the sign-in began is let in.
func TestAProviderThatDidNotAskAgainSignsNoOneInAndKeepsNothing(t *testing.T) {
	web := newWebServer(t)
	rows := []struct {
		name     string
		authTime func() time.Time // The zero time leaves auth_time out.
		signedIn bool
	}{
		{"a proof a moment ago", func() time.Time { return time.Now() }, true},
		{"a proof half a minute before the sign-in began", func() time.Time { return time.Now().Add(-30 * time.Second) }, true},
		{"no proof time at all", func() time.Time { return time.Time{} }, false},
		{"a proof two minutes before the sign-in began", func() time.Time { return time.Now().Add(-2 * time.Minute) }, false},
		{"a proof two minutes from now", func() time.Time { return time.Now().Add(2 * time.Minute) }, false},
	}
	for _, row := range rows {
		visitor := web.browser()
		tab := visitor.tab()
		_, asked := tab.start("/titles/1")
		tag := web.newTag()
		subject := "proof-viewer-" + tag
		web.promise(asked, subject, tag, row.authTime())
		accounts := web.deploy.count("select count(*)::text from accounts")
		codes := web.deploy.count("select count(*)::text from sign_in_codes")
		back := tab.providerReturn(asked, tag)
		if row.signedIn {
			wantRedirectTo(t, row.name, back, web.base+"/titles/1#state="+tab.state+"&code=")
			continue
		}
		wantInFragment(t, row.name, back, web.base+"/titles/1", tab.state, "provider-did-not-ask", "ask-operator")
		wantUncached(t, row.name, back)
		wantExpired(t, row.name, back.cookie(loopbackPendingCookie), loopbackPendingCookie, http.SameSiteLaxMode, false)
		if got := web.deploy.count("select count(*)::text from accounts"); got != accounts {
			t.Fatalf("%s: an account was made for a sign-in that was not fresh (%d accounts, was %d)", row.name, got, accounts)
		}
		if got := web.deploy.count("select count(*)::text from sign_in_codes"); got != codes {
			t.Fatalf("%s: a code was made for a sign-in that was not fresh (%d codes, was %d)", row.name, got, codes)
		}
		if got := web.deploy.count("select count(*)::text from provider_grants where account_id in (select id from accounts where subject = '" + subject + "')"); got != 0 {
			t.Fatalf("%s: the provider's grant is kept for a sign-in that was not fresh", row.name)
		}
	}
	if web.anyDevices() != 0 {
		t.Fatalf("a device exists, and no page has finished a sign-in")
	}
}

// A service on another port of the server's host, with its own page key and the
// headers a browser would send, can plant its pending sign-in in a person's
// browser, because cookies ignore ports. The person then proves who they are at
// the provider. Nobody is signed in: the return makes only a code, in the
// fragment of the person's own address, and the service has no way to redeem it.
func TestAServiceOnAnotherPortCannotTurnAPersonsSignInIntoItsOwn(t *testing.T) {
	web := newWebServer(t)
	service := web.browser()
	servicesTab := service.tab()
	start, asked := servicesTab.start("/")
	pending := start.cookie(loopbackPendingCookie)
	if pending == nil {
		t.Fatalf("the service's own start set no pending cookie")
	}

	person := web.browser()
	person.plant(pending.Name, pending.Value)
	personsPage := person.tab()
	tag := web.newTag()
	web.promise(asked, "the-person", tag, time.Now())
	back := personsPage.providerReturn(asked, tag)

	wantNoCookies(t, "the return the person's browser followed", back)
	if person.holds(loopbackSessionCookie) != "" || web.anyDevices() != 0 {
		t.Fatalf("a session exists after the person proved who they are for the service's sign-in: cookie %q, %d devices", person.holds(loopbackSessionCookie), web.anyDevices())
	}
	fragment := fragmentOf(t, back.location)
	if strings.Contains(back.location, "?") && mustQuery(t, back.location).Has("code") || !tokenText.MatchString(fragment.Get("code")) {
		t.Fatalf("the return %s, want the code in the fragment only", back.location)
	}

	// The service receives every cookie the browser holds, and has its own key. It has not the code.
	cookies := person.cookieHeader() + "; " + service.cookieHeader()
	for _, call := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/me"}, {http.MethodGet, "/api/v1/devices"}, {http.MethodPost, "/api/v1/sign-out"},
	} {
		header := service.sameOrigin(call.method, servicesTab.key)
		header.Set("Cookie", cookies)
		wantNotSignedIn(t, "the service's "+call.method+" "+call.path, webSend(t, appClient, call.method, web.base+call.path, header, nil))
	}
	// The person's own page has the code, but not the key the pending sign-in is bound to.
	wantRefusal(t, "the person's page finishing the service's sign-in", personsPage.finish(fragment.Get("code"), "").reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	if web.anyDevices() != 0 {
		t.Fatalf("a device exists after the person's page and the service both failed to finish")
	}

	// A pending sign-in planted after the person's own start only ends their sign-in.
	second := web.browser()
	ownTab := second.tab()
	_, ownAsked := ownTab.start("/")
	second.plant(pending.Name, pending.Value)
	ownTag := web.newTag()
	web.promise(ownAsked, "the-person", ownTag, time.Now())
	exchanges := web.issuer.exchanges()
	ended := ownTab.providerReturn(ownAsked, ownTag)
	if ended.status != http.StatusBadRequest || string(ended.body) != endedSignInLine+"\n" || strings.HasPrefix(ended.header.Get("Content-Type"), "application/json") {
		t.Fatalf("the person's own return after the planting: status %d %q, want the page that says the sign-in has ended", ended.status, ended.body)
	}
	if web.issuer.exchanges() != exchanges || web.anyDevices() != 0 || second.holds(loopbackSessionCookie) != "" {
		t.Fatalf("a sign-in the pending cookie did not match went on: %d exchanges, %d devices", web.issuer.exchanges()-exchanges, web.anyDevices())
	}
}

// The browser holding both a phone's and a web pending sign-in is returned by
// whichever one the provider's state names. A state that names neither gets the
// plain page and leaves both cookies as they are.
func TestAReturnOpensWhicheverPendingSignInItsStateNames(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	phone := newPhone(t, web.base)
	phone.browser = visitor.client
	phoneStart := webSend(t, visitor.client, http.MethodGet,
		web.base+"/api/v1/sign-in?app=android-mobile&challenge="+phone.challenge()+"&state="+phone.appState, nil, nil)
	phoneCookie := phoneStart.cookie(phonePendingCookie)
	if phoneCookie == nil || phoneCookie.Path != "/api/v1/sign-in" || !phoneCookie.HttpOnly || phoneCookie.SameSite != http.SameSiteLaxMode || phoneCookie.Secure {
		t.Fatalf("the phone's pending cookie is %v, want %s with Path=/api/v1/sign-in, HttpOnly and SameSite=Lax as before", phoneCookie, phonePendingCookie)
	}
	phoneAsked := parseAuthorize(t, phoneStart.location)
	tab := visitor.tab()
	_, webAsked := tab.start("/")
	if visitor.holds(loopbackPendingCookie) == "" || visitor.holdsOn("/api/v1/sign-in", phonePendingCookie) == "" {
		t.Fatalf("the browser does not hold both pending sign-ins")
	}

	neither := tab.providerReturn(authorizeRequest{state: randomToken(t, 32)}, "no-such-code")
	if neither.status != http.StatusBadRequest || string(neither.body) != endedSignInLine+"\n" {
		t.Fatalf("a state of neither: status %d %q, want the page that says the sign-in has ended", neither.status, neither.body)
	}
	wantNoCookies(t, "a state of neither", neither)

	webTag := web.newTag()
	web.promise(webAsked, "both-pending", webTag, time.Now())
	webBack := tab.providerReturn(webAsked, webTag)
	webCode := fragmentOf(t, webBack.location).Get("code")
	if !strings.HasPrefix(webBack.location, web.base+"/#") || !tokenText.MatchString(webCode) {
		t.Fatalf("the web state's return: %s, want the server's address and a code in the fragment", webBack.location)
	}

	phoneTag := web.newTag()
	web.promise(phoneAsked, "both-pending", phoneTag, time.Now())
	phoneBack := tab.providerReturn(phoneAsked, phoneTag)
	if !strings.HasPrefix(phoneBack.location, returnAddress+"?") || mustQuery(t, phoneBack.location).Get("state") != phone.appState {
		t.Fatalf("the phone state's return: %s, want the phone app's address with its own state", phoneBack.location)
	}
	if created := phone.exchange(queryParam(t, phoneBack.location, "code")); created.status != http.StatusCreated {
		t.Fatalf("the phone's device request: status %d, want 201: %s", created.status, created.body)
	}
	if done := tab.finish(webCode, ""); done.status != http.StatusCreated {
		t.Fatalf("the web code after the phone's return: status %d, want 201: %s", done.status, done.body)
	}
}

// A web code and a phone code are not interchangeable: a web code with the page
// key makes no phone credential, and a phone's code makes no web sign-in.
func TestAWebCodeIsNeverAPhoneCredentialAndAPhoneCodeNeverAWebSignIn(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	got := web.reach(visitor, "crossing-viewer", "/")
	asDevice := send(t, appClient, http.MethodPost, web.base+"/api/v1/devices", nil, map[string]string{"code": got.code, "verifier": got.tab.key})
	wantRefusal(t, "a web code at the phone's device request", asDevice, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	if web.anyDevices() != 0 {
		t.Fatalf("a web code made a device at the phone's request")
	}

	phone := newPhone(t, web.base)
	start := phone.open()
	asked := parseAuthorize(t, start.location)
	phoneTag := web.newTag()
	web.promise(asked, "crossing-viewer", phoneTag, time.Now())
	back := send(t, phone.browser, http.MethodGet,
		web.base+"/api/v1/sign-in/return?"+url.Values{"code": {phoneTag}, "state": {asked.state}}.Encode(), nil, nil)
	phoneCode := queryParam(t, back.location, "code")
	// A web sign-in whose pending cookie and key are right, with the phone's code.
	second := web.browser().tab()
	second.start("/")
	wantRefusal(t, "a phone's code at the web finish", second.finish(phoneCode, "").reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	if web.anyDevices() != 0 {
		t.Fatalf("a phone's code made a device at the web finish")
	}
	if created := phone.exchange(phoneCode); created.status != http.StatusCreated {
		t.Fatalf("the phone's code after the web finish refused it: status %d, want 201: %s", created.status, created.body)
	}
}

// The pending cookie's name and value stay at most 4,000 bytes for the longest
// return the server accepts, with the longest state, so that no browser drops
// it silently; and the return comes back byte for byte.
func TestTheWebPendingCookieStaysInsideWhatABrowserKeepsForTheLongestReturn(t *testing.T) {
	web := newWebServer(t)
	state := strings.Repeat("s", 128)
	units := map[string]string{
		"ampersands":  strings.Repeat("&", 1023),
		"percent":     strings.Repeat("%22", 341),
		"reserved":    strings.Repeat("!$&'()*+,;=:@/?[]", 60) + "&&&",
		"unreserved":  strings.Repeat("a-._~", 204) + "aaa",
		"query-heavy": "x?" + strings.Repeat("a=b&", 255) + "c",
	}
	for name, unit := range units {
		returnPath := "/" + unit
		if len(returnPath) != 1024 {
			t.Fatalf("the check's own return for %s is %d bytes, want 1024", name, len(returnPath))
		}
		visitor := web.browser()
		tab := visitor.tab()
		tab.state = state
		start := tab.startWith(tab.startQuery(returnPath), tab.navigation())
		wantRedirectTo(t, name, start, web.issuer.URL+"/authorize?")
		wantWebPendingCookie(t, name, start.cookie(loopbackPendingCookie), loopbackPendingCookie, false)
		asked := parseAuthorize(t, start.location)
		tag := web.newTag()
		web.promise(asked, "long-return-viewer", tag, time.Now())
		back := tab.providerReturn(asked, tag)
		wantRedirectTo(t, name, back, web.base+returnPath+"#state="+state+"&code=")
	}
}

// A person's own return is refused in the fragment, with the state, a reason and
// an action, and the pending sign-in is ended with it.
func TestAWebReturnThatIsRefusedGoesToTheReturnAddressWithItsReason(t *testing.T) {
	web := newWebServer(t)
	denied := web.browser().tab()
	_, deniedAsked := denied.start("/titles/9?x=1")
	query := url.Values{"error": {"access_denied"}, "state": {deniedAsked.state}}.Encode()
	header := http.Header{}
	header.Set("Sec-Fetch-Site", "cross-site")
	answer := webSend(t, denied.browser.client, http.MethodGet, web.base+"/api/v1/sign-in/return?"+query, header, nil)
	wantInFragment(t, "a person the provider refused", answer, web.base+"/titles/9?x=1", denied.state, "no-access", "ask-operator")
	wantUncached(t, "a person the provider refused", answer)
	wantExpired(t, "a person the provider refused", answer.cookie(loopbackPendingCookie), loopbackPendingCookie, http.SameSiteLaxMode, false)
}

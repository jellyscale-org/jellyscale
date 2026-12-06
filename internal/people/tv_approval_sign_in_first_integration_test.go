//go:build integration

package people_test

import (
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// startProving starts a web sign-in from a TV's code, as Octave Web does when
// it isn't signed in: proveFor, the tab's own key and state, and a return to
// the TV's page.
func (tab *webTab) startProving(code string) webReply {
	tab.t.Helper()
	query := url.Values{
		"proveFor":  {code},
		"challenge": {tab.challenge()},
		"state":     {tab.state},
		"return":    {tvReturn(code)},
	}.Encode()
	return tab.startWith(query, tab.navigation())
}

// provingReturn runs a sign-in from a TV's code in the tab as far as the
// browser back at the server, with the provider saying subject proved who
// they are at authTime. It also gives the pending sign-in the start left in
// the browser.
func (web *webServer) provingReturn(tab *webTab, code, subject string, authTime time.Time) (webReply, string) {
	web.t.Helper()
	start := tab.startProving(code)
	if start.status != http.StatusFound {
		web.t.Fatalf("starting a sign-in from a TV's code: status %d to %q, want a redirect to the provider: %s", start.status, start.location, start.body)
	}
	asked := parseAuthorize(web.t, start.location)
	if queryParam(web.t, asked.address, "prompt") != "login" || queryParam(web.t, asked.address, "max_age") != "0" {
		web.t.Fatalf("a sign-in from a TV's code went to the provider at %s, want prompt=login and max_age=0", asked.address)
	}
	tag := web.newTag()
	web.promise(asked, subject, tag, authTime)
	pending := tab.browser.holds(loopbackPendingCookie)
	return tab.providerReturn(asked, tag), pending
}

// provenSignIn is a sign-in from a TV's code back at the server: the code the
// page finishes the sign-in with, and the proof it approves with.
type provenSignIn struct {
	tab     *webTab
	back    webReply
	pending string // The pending sign-in the start left in the browser.
	code    string
	proof   string
	tag     string // Names the provider's refresh token for this trip.
}

// reachProving runs a sign-in from the TV's code in the tab, which must come
// back with the page's state, a code and a proof, and nothing else.
func (web *webServer) reachProving(tab *webTab, tvCode, subject string) provenSignIn {
	web.t.Helper()
	back, pending := web.provingReturn(tab, tvCode, subject, time.Now())
	wantRedirectTo(web.t, "the return of a sign-in from a TV's code", back, web.base+tvReturn(tvCode)+"#")
	values := fragmentOf(web.t, back.location)
	if len(values) != 3 || values.Get("state") != tab.state || !tokenText.MatchString(values.Get("code")) || !tokenText.MatchString(values.Get("proof")) {
		web.t.Fatalf("the return of a sign-in from a TV's code %s, want only the page's state, a code and a proof", back.location)
	}
	return provenSignIn{tab: tab, back: back, pending: pending, code: values.Get("code"), proof: values.Get("proof"), tag: web.lastTag()}
}

// signInProving runs a sign-in from the TV's code in a new tab of visitor and
// finishes it, as the page does, which must sign the browser in and leave its
// pending sign-in in place for the proof.
func (web *webServer) signInProving(visitor *webBrowser, tvCode, subject string) provenSignIn {
	web.t.Helper()
	got := web.reachProving(visitor.tab(), tvCode, subject)
	done := got.tab.finish(got.code, "")
	if done.status != http.StatusCreated {
		web.t.Fatalf("finishing a sign-in from a TV's code: status %d, want 201: %s", done.status, done.body)
	}
	if cookie := done.cookie(loopbackPendingCookie); cookie != nil {
		web.t.Fatalf("finishing a sign-in from a TV's code set the pending cookie %q, want it kept for the proof", cookie.String())
	}
	return got
}

// wantProofPendingCookie fails unless the return sets the browser's pending
// sign-in again to last as long as its proof.
func wantProofPendingCookie(t *testing.T, label string, back webReply, before string) {
	t.Helper()
	cookie := back.cookie(loopbackPendingCookie)
	if cookie == nil || cookie.Value != before || cookie.MaxAge != 300 || !cookie.HttpOnly ||
		cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" || cookie.Secure {
		t.Fatalf("%s: the pending cookie is %v, want the same pending sign-in set again, HttpOnly, SameSite=Lax, Path=/ and Max-Age 300", label, cookie)
	}
}

// tvsOf is how many TVs are signed in as subject.
func (web *webServer) tvsOf(subject string) int {
	return web.deploy.count("select count(*)::text from devices where app = '" + tvApp + "' and account_id in (select id from accounts where subject = '" + subject + "')")
}

// A browser that isn't signed in, arriving from a TV's code, goes to the
// provider once: it comes back signed in with a proof, sees what is asking,
// and one press of Approve signs the TV in as that person. Identity tells the
// page the server takes it.
func TestABrowserNotSignedInSignsInAndApprovesATVInOneTrip(t *testing.T) {
	web := newWebServer(t)
	identity := webSend(t, appClient, http.MethodGet, web.base+"/api", nil, nil).object(t)
	versions, _ := identity["versions"].([]any)
	version, _ := versions[0].(map[string]any)
	optional, _ := version["optionalFields"].(map[string]any)
	if fields, _ := optional["webSignIn"].([]any); !slices.Equal(fields, []any{"proveFor"}) {
		t.Fatalf("identity's optional fields are %v, want webSignIn to take proveFor", optional)
	}

	const subject = "one-trip-viewer"
	tv := newTV(t, web.base)
	tv.start("Living Room TV")
	exchanges := web.issuer.exchanges()
	got := web.reachProving(web.browser().tab(), tv.code, subject)
	wantProofPendingCookie(t, "the return of a sign-in from a TV's code", got.back, got.pending)
	wantUncached(t, "the return of a sign-in from a TV's code", got.back)

	done := got.tab.finish(got.code, "")
	if done.status != http.StatusCreated {
		t.Fatalf("finishing the sign-in: status %d, want 201: %s", done.status, done.body)
	}
	if cookie := done.cookie(loopbackPendingCookie); cookie != nil {
		t.Fatalf("finishing the sign-in set the pending cookie %q, want it kept for the proof", cookie.String())
	}
	found := got.tab.findTV(tv.code)
	if found.status != http.StatusOK || found.object(t)["code"] != tv.code || found.object(t)["name"] != "Living Room TV" {
		t.Fatalf("the page finding the TV once signed in: status %d, want 200 with its code and name: %s", found.status, found.body)
	}
	tv.wantWaiting("after the sign-in, before Approve")
	if approved := got.tab.approveTV(tv.code, got.proof); approved.status != http.StatusNoContent {
		t.Fatalf("Approve with the proof the sign-in carried: status %d, want 204: %s", approved.status, approved.body)
	}
	credential := tv.signedIn("a TV approved by a browser that signed in from its code")
	if got := me(t, web.base, credential); got.status != http.StatusOK {
		t.Fatalf("the TV's credential: status %d, want 200: %s", got.status, got.body)
	}
	if got := web.tvsOf(subject); got != 1 {
		t.Fatalf("%d TVs are signed in as the person who approved, want 1", got)
	}
	if asked := web.issuer.exchanges() - exchanges; asked != 1 {
		t.Fatalf("the provider redeemed %d codes, want 1: one trip signs in and proves", asked)
	}
}

// Signing in from a TV's code approves nothing: a person who stops at the
// approval screen leaves the TV waiting, and its code ends by itself.
func TestASignInFromATVsCodeApprovesNothingByItself(t *testing.T) {
	web := newWebServer(t)
	tv := newTV(t, web.base)
	tv.start("")
	web.signInProving(web.browser(), tv.code, "stopping-viewer")
	tv.wantWaiting("after the sign-in, with no Approve")

	// Moved, never waited for.
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE tv_sign_ins SET expires_at = now() - interval '1 second'")
	wantRefusal(t, "the TV's finish once its code ended", tv.finish().reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	if got := web.tvsOf("stopping-viewer"); got != 0 {
		t.Fatalf("%d TVs are signed in with no Approve", got)
	}
}

// A proof a sign-in carries lasts five minutes from the provider's return, not
// a sign-in code's minute.
func TestAProofASignInCarriesLastsFiveMinutes(t *testing.T) {
	web := newWebServer(t)
	const subject = "waiting-viewer"

	inTime := newTV(t, web.base)
	inTime.start("")
	got := web.signInProving(web.browser(), inTime.code, subject)
	// Moved, never waited for.
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE sign_in_codes SET expires_at = expires_at - interval '61 seconds' WHERE app = 'tv-approval'")
	if approved := got.tab.approveTV(inTime.code, got.proof); approved.status != http.StatusNoContent {
		t.Fatalf("Approve 61 seconds after the return: status %d, want 204: %s", approved.status, approved.body)
	}
	inTime.signedIn("a TV approved 61 seconds after the return")

	late := newTV(t, web.base)
	late.start("")
	got = web.signInProving(web.browser(), late.code, subject)
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE sign_in_codes SET expires_at = expires_at - interval '5 minutes 1 second' WHERE app = 'tv-approval'")
	wantRefusal(t, "Approve 5 minutes and 1 second after the return", got.tab.approveTV(late.code, got.proof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	late.wantWaiting("after a proof past its five minutes")
}

// A proof a sign-in carries approves only its own code, once, from the browser
// that made it with its own page key and pending sign-in.
func TestAProofASignInCarriesIsBoundToItsCodeAndItsBrowser(t *testing.T) {
	web := newWebServer(t)
	const subject = "bound-viewer"
	first := web.browser()

	asked, other := newTV(t, web.base), newTV(t, web.base)
	asked.start("")
	other.start("")
	got := web.signInProving(first, asked.code, subject)
	wantRefusal(t, "a proof for another code", got.tab.approveTV(other.code, got.proof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	other.wantWaiting("after a proof for another code")
	if approved := got.tab.approveTV(asked.code, got.proof); approved.status != http.StatusNoContent {
		t.Fatalf("the proof for its own code after it was tried on another: status %d, want 204: %s", approved.status, approved.body)
	}
	asked.signedIn("a TV approved with its own code's proof")
	again := newTV(t, web.base)
	again.start("")
	wantRefusal(t, "a proof used a second time", got.tab.approveTV(again.code, got.proof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	wantRefusal(t, "a proof used a second time, for its own code", got.tab.approveTV(asked.code, got.proof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")

	// The same person in a second browser, holding the first browser's pending
	// sign-in: only the page key differs.
	keyed := newTV(t, web.base)
	keyed.start("")
	got = web.signInProving(first, keyed.code, subject)
	second := web.browser()
	secondTab, _ := web.signIn(second, subject, "")
	second.plant(loopbackPendingCookie, first.holds(loopbackPendingCookie))
	wantRefusal(t, "a proof from another browser's page key", secondTab.approveTV(keyed.code, got.proof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	keyed.wantWaiting("after a proof from another page key")
	if approved := got.tab.approveTV(keyed.code, got.proof); approved.status != http.StatusNoContent {
		t.Fatalf("the proof from its own browser after another's key was refused: status %d, want 204: %s", approved.status, approved.body)
	}

	bare := newTV(t, web.base)
	bare.start("")
	got = web.signInProving(first, bare.code, subject)
	header := first.sameOrigin(http.MethodPost, got.tab.key)
	header.Set("Cookie", loopbackSessionCookie+"="+first.holds(loopbackSessionCookie))
	wantRefusal(t, "a proof without the browser's pending sign-in", got.tab.approveTVWith(appClient, header, bare.code, got.proof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	bare.wantWaiting("after a proof without its pending sign-in")
}

// A browser that isn't signed in learns nothing about a TV by starting from
// its code: a code a TV waits with and one no TV holds come back alike, and
// neither counts against the person.
func TestASignInFromATVsCodeTellsNothingAboutTheTV(t *testing.T) {
	web := newWebServer(t)
	const subject = "curious-viewer"
	waiting := newTV(t, web.base)
	waiting.start("")

	held := web.reachProving(web.browser().tab(), waiting.code, subject)
	unheld := web.reachProving(web.browser().tab(), madeUpCode(7), subject)
	shape := func(back webReply) []string {
		var fields []string
		for key := range fragmentOf(t, back.location) {
			fields = append(fields, key)
		}
		for _, cookie := range back.cookies() {
			fields = append(fields, cookie.Name+" "+cookie.Path+" "+time.Duration(cookie.MaxAge*int(time.Second)).String())
		}
		slices.Sort(fields)
		return fields
	}
	if held.back.status != unheld.back.status || !slices.Equal(shape(held.back), shape(unheld.back)) {
		t.Fatalf("a return for a code a TV waits with is %d %v, and for a code no TV holds %d %v, want them alike",
			held.back.status, shape(held.back), unheld.back.status, shape(unheld.back))
	}
	if misses := web.deploy.count("select count(*)::text from tv_code_misses"); misses != 0 {
		t.Fatalf("signing in from TV codes counted %d misses, want none", misses)
	}
	waiting.wantWaiting("after sign-ins from its code and another")
}

// A provider that didn't ask the person just then signs nobody in and proves
// nothing, from a TV's code as from anywhere.
func TestASignInFromATVsCodeTheProviderDidNotAskForDoesNothing(t *testing.T) {
	web := newWebServer(t)
	tv := newTV(t, web.base)
	tv.start("")
	tab := web.browser().tab()
	devices := web.anyDevices()
	codes := web.deploy.count("select count(*)::text from sign_in_codes")
	back, _ := web.provingReturn(tab, tv.code, "unasked-viewer", time.Now().Add(-2*time.Minute))
	wantInFragment(t, "a sign-in from a TV's code two minutes old", back, web.base+tvReturn(tv.code), tab.state, "provider-did-not-ask", "ask-operator")
	if got := web.anyDevices(); got != devices {
		t.Fatalf("an unasked sign-in from a TV's code left %d devices, was %d", got, devices)
	}
	if got := web.deploy.count("select count(*)::text from sign_in_codes"); got != codes {
		t.Fatalf("an unasked sign-in from a TV's code left %d codes or proofs, was %d", got, codes)
	}
	tv.wantWaiting("after an unasked sign-in from its code")
}

// A sign-in from a TV's code keeps one provider grant, the one that signs the
// browser in, however the TV is approved: so a person removed at the provider
// still loses the browser's sign-in at the next check.
func TestASignInFromATVsCodeKeepsOneGrant(t *testing.T) {
	web := newWebServer(t)
	const subject = "one-grant-viewer"
	tv := newTV(t, web.base)
	tv.start("")
	got := web.signInProving(web.browser(), tv.code, subject)
	if approved := got.tab.approveTV(tv.code, got.proof); approved.status != http.StatusNoContent {
		t.Fatalf("Approve with the proof the sign-in carried: status %d, want 204: %s", approved.status, approved.body)
	}
	tv.signedIn("a TV approved by a browser that signed in from its code")
	grants := web.deploy.count("select count(*)::text from provider_grants where account_id in (select id from accounts where subject = '" + subject + "')")
	if grants != 1 {
		t.Fatalf("the sign-in and its approval kept %d provider grants, want the one from its trip", grants)
	}

	refresh := "refresh-" + got.tag
	web.issuer.on(refresh, answerWith(http.StatusBadRequest, []byte(`{"error":"invalid_grant"}`)))
	asked := web.issuer.tokenRequests("refresh_token", refresh)
	web.deploy.makeChecksDue()
	waitFor(t, "the browser's sign-in to end", func() bool { return got.tab.me().status == http.StatusUnauthorized })
	if web.issuer.tokenRequests("refresh_token", refresh) <= asked {
		t.Fatalf("the provider was not asked about the grant of the trip")
	}
}

// A sign-in from a TV's code keeps a code and a proof made on one trip apart:
// neither is taken for the other.
func TestASignInsCodeAndItsProofAreNeverTakenForEachOther(t *testing.T) {
	web := newWebServer(t)
	const subject = "two-rows-viewer"
	tab, _ := web.signIn(web.browser(), subject, "")
	tv := newTV(t, web.base)
	tv.start("")
	got := web.reachProving(tab, tv.code, subject)
	rows := web.deploy.row("select count(distinct challenge)::text || ' ' || count(distinct pending_hash)::text || ' ' || string_agg(app, ',' order by app) " +
		"from sign_in_codes where account_id in (select id from accounts where subject = '" + subject + "')")
	if rows != "1 1 tv-approval,web" {
		t.Fatalf("a sign-in from a TV's code stored %q (challenges, pending sign-ins, apps), want one of each kept apart by app", rows)
	}

	wantRefusal(t, "the sign-in's code as a proof", tab.approveTV(tv.code, got.code).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	tv.wantWaiting("after the sign-in's code was tried as a proof")
	webSignIns := web.webDevices()
	wantRefusal(t, "the proof as the sign-in's code", tab.finish(got.proof, "").reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	if got := web.webDevices(); got != webSignIns {
		t.Fatalf("the proof as the sign-in's code made a web sign-in: %d, was %d", got, webSignIns)
	}

	if done := tab.finish(got.code, ""); done.status != http.StatusCreated {
		t.Fatalf("the sign-in's code after it was tried as a proof: status %d, want 201: %s", done.status, done.body)
	}
	if approved := tab.approveTV(tv.code, got.proof); approved.status != http.StatusNoContent {
		t.Fatalf("the proof after it was tried as the sign-in's code: status %d, want 204: %s", approved.status, approved.body)
	}
	tv.signedIn("a TV approved after its proof and the code were each tried as the other")
}

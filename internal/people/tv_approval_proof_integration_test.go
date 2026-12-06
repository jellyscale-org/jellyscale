//go:build integration

package people_test

import (
	"net/http"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// A browser approves a TV only with a proof that the provider asked the person
// just then: one proof approves one code, once, from the browser that asked
// for it, within five minutes of the provider's return. A web approval with no proof, or with one used,
// ended, for another code, for another page key or without the browser's
// pending sign-in, approves nothing, and the TV goes on waiting. A proof is
// never a web sign-in's code.
func TestABrowsersProofApprovesOnlyItsOwnCodeOnceWithinFiveMinutes(t *testing.T) {
	const subject = "proving-viewer"
	web := newWebServer(t)
	visitor := web.browser()
	tab, _ := web.signIn(visitor, subject, "")
	waitingTV := func() *tvClient {
		tv := newTV(t, web.base)
		tv.start("")
		return tv
	}

	first := waitingTV()
	wantRefusal(t, "a web approval with no proof", tab.approveTV(first.code, "").reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	first.wantWaiting("after a web approval with no proof")
	found := tab.findTV(first.code)
	if found.status != http.StatusOK || found.object(t)["code"] != first.code {
		t.Fatalf("the page finding a waiting code: status %d, want 200 with the code: %s", found.status, found.body)
	}
	wantUncached(t, "findTvApproval from a browser", found)

	proof := web.prove(tab, first.code, subject)
	if approved := tab.approveTV(first.code, proof); approved.status != http.StatusNoContent {
		t.Fatalf("a web approval with its proof: status %d, want 204: %s", approved.status, approved.body)
	}
	first.signedIn("a TV a browser approved")
	wantRefusal(t, "a proof used a second time", tab.approveTV(first.code, proof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")

	inTime := waitingTV()
	inTimeProof := web.prove(tab, inTime.code, subject)
	// Moved, never waited for.
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE sign_in_codes SET expires_at = expires_at - interval '61 seconds' WHERE app = 'tv-approval'")
	if approved := tab.approveTV(inTime.code, inTimeProof); approved.status != http.StatusNoContent {
		t.Fatalf("a proof 61 seconds after the return: status %d, want 204: %s", approved.status, approved.body)
	}
	inTime.signedIn("a TV approved 61 seconds after the proof's return")

	late := waitingTV()
	lateProof := web.prove(tab, late.code, subject)
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE sign_in_codes SET expires_at = expires_at - interval '5 minutes 1 second' WHERE app = 'tv-approval'")
	wantRefusal(t, "a proof after its five minutes", tab.approveTV(late.code, lateProof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	late.wantWaiting("after a proof past its five minutes")

	asked, other := waitingTV(), waitingTV()
	forAsked := web.prove(tab, asked.code, subject)
	wantRefusal(t, "a proof for another code", tab.approveTV(other.code, forAsked).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	other.wantWaiting("after a proof for another code")

	keyed := waitingTV()
	foreign := web.proveWithKey(tab, keyed.code, randomToken(t, 32), subject)
	wantRefusal(t, "a proof asked for with another page's key", tab.approveTV(keyed.code, foreign).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	keyed.wantWaiting("after a proof for another page key")

	bare := waitingTV()
	bareProof := web.prove(tab, bare.code, subject)
	header := visitor.sameOrigin(http.MethodPost, tab.key)
	header.Set("Cookie", loopbackSessionCookie+"="+visitor.holds(loopbackSessionCookie))
	wantRefusal(t, "a proof without the browser's pending sign-in", tab.approveTVWith(appClient, header, bare.code, bareProof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	bare.wantWaiting("after a proof without its pending sign-in")

	redeemed := waitingTV()
	asSignIn := web.prove(tab, redeemed.code, subject)
	webSignIns := web.webDevices()
	wantRefusal(t, "a proof redeemed as a web sign-in's code", tab.finish(asSignIn, "").reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	if got := web.webDevices(); got != webSignIns {
		t.Fatalf("a proof redeemed as a web sign-in's code made a web sign-in: %d, was %d", got, webSignIns)
	}
	redeemed.wantWaiting("after its proof was tried as a web sign-in's code")

	if got := tab.me(); got.status != http.StatusOK {
		t.Fatalf("the browser's own sign-in after its proofs: status %d, want 200: %s", got.status, got.body)
	}
}

// A proof made by someone other than the person signed in at the browser
// approves nothing and says so, and is used up by the refusal. A proof for a
// person the server has never seen says the same at the return, and makes no
// account.
func TestAProofForAnotherPersonApprovesNothingAndIsUsedUp(t *testing.T) {
	web := newWebServer(t)
	web.signIn(web.browser(), "someone-else", "")
	tab, _ := web.signIn(web.browser(), "the-approver", "")
	tv := newTV(t, web.base)
	tv.start("")

	proof := web.prove(tab, tv.code, "someone-else")
	wantRefusal(t, "a proof by someone else", tab.approveTV(tv.code, proof).reply, http.StatusForbidden, "proof-other-person", "sign-in")
	wantRefusal(t, "the refused proof used again", tab.approveTV(tv.code, proof).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	tv.wantWaiting("after a proof by someone else")

	state, back := web.proofReturn(tab, tv.code, tab.key, "a-stranger", time.Now())
	wantInFragment(t, "a proof by a person the server has never seen", back, web.base+tvReturn(tv.code), state, "proof-other-person", "sign-in")
	if web.deploy.hasAccount("a-stranger") {
		t.Fatalf("a proof made an account for a person the server had never seen")
	}
	tv.wantWaiting("after a proof by a stranger")
	wantPublished(t, web.base, "/api/{version}/tv-approvals/{code}", "post", "proof-other-person", http.StatusForbidden, "sign-in")
}

// A proof the provider gave without asking the person just then, or one the
// provider can't be reached to finish, approves nothing and says which, while a
// TV already signed in keeps working.
func TestAnApprovalTheProviderDidNotAskForOrCouldNotFinishSaysWhichAndApprovesNothing(t *testing.T) {
	web := newWebServer(t)
	phone := web.phone("household")
	signedInTV := newTV(t, web.base)
	signedInTV.start("")
	signedInCredential := web.approvedByPhone(signedInTV, phone)
	tab, _ := web.signIn(web.browser(), "asking-viewer", "")
	tv := newTV(t, web.base)
	tv.start("")

	rows := []struct {
		name     string
		authTime time.Time // The zero time leaves auth_time out.
	}{
		{"a proof with no time", time.Time{}},
		{"a proof two minutes old", time.Now().Add(-2 * time.Minute)},
	}
	for _, row := range rows {
		state, back := web.proofReturn(tab, tv.code, tab.key, "asking-viewer", row.authTime)
		wantInFragment(t, row.name, back, web.base+tvReturn(tv.code), state, "provider-did-not-ask", "ask-operator")
		wantUncached(t, row.name, back)
		tv.wantWaiting("after " + row.name)
	}

	state, start := tab.startProof(tv.code, tab.key)
	if start.status != http.StatusFound {
		t.Fatalf("starting a proof: status %d, want a redirect to the provider: %s", start.status, start.body)
	}
	asked := parseAuthorize(t, start.location)
	tag := web.newTag()
	web.issuer.on(tag, answerWith(http.StatusServiceUnavailable, []byte(`{"error":"temporarily_unavailable"}`)))
	back := tab.providerReturn(asked, tag)
	wantInFragment(t, "a proof the provider could not finish", back, web.base+tvReturn(tv.code), state, "provider-unavailable", "retry")
	tv.wantWaiting("after a proof the provider could not finish")
	if got := me(t, web.base, signedInCredential); got.status != http.StatusOK {
		t.Fatalf("a TV signed in before the provider failed: status %d, want 200: %s", got.status, got.body)
	}
}

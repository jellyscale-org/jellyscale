//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// approving sends a phone's approval of a code in the background.
func approving(base, credential, code string) <-chan webReply {
	answers := make(chan webReply, 1)
	go func() {
		answer, err := rawSend(appClient, http.MethodPost, base+tvApprovalRoute+code, appHeader(credential), []byte(`{}`))
		if err != nil {
			answer = webReply{reply: reply{status: -1, body: []byte(err.Error())}}
		}
		answers <- answer
	}()
	return answers
}

// Two people approving one code at once, both waiting for the code, approve it
// once: one is told it is done, the other that no TV waits, and the TV is
// signed in as the first.
func TestTwoApprovalsOfOneCodeAtOnceSignTheTVInAsOnePerson(t *testing.T) {
	web := newWebServer(t)
	first, second := web.phone("first-approver"), web.phone("second-approver")
	tv := newTV(t, web.base)
	tv.start("")
	web.deploy.holdPeriodicChecks()
	queued, release := queueIn(t, web.deploy, "select 1 from tv_sign_ins for update")
	answers := []<-chan webReply{approving(web.base, first, tv.code), approving(web.base, second, tv.code)}
	servertest.WaitUntil(t, "both approvals to wait for the code", func() bool { return queued() == 2 })
	sleepBeforeMove()
	release()
	got := []webReply{<-answers[0], <-answers[1]}
	winner, loser := first, second
	if got[1].status == http.StatusNoContent {
		winner, loser = second, first
		got[0], got[1] = got[1], got[0]
	}
	if got[0].status != http.StatusNoContent {
		t.Fatalf("two approvals of one code at once: statuses %d and %d, want one 204", got[0].status, got[1].status)
	}
	wantRefusal(t, "the second approval of one code", got[1].reply, http.StatusNotFound, "code-ended", "reload")
	tv.signedIn("a TV two people approved at once")
	if tvDevices(t, web.base, winner) != 1 || tvDevices(t, web.base, loser) != 0 {
		t.Fatalf("the TV is in the lists of the one who approved first %d times and of the other %d times, want once and never",
			tvDevices(t, web.base, winner), tvDevices(t, web.base, loser))
	}
}

// A phone signed out after its approval was let in, and before the approval
// takes its account, approves nothing: the TV goes on waiting.
func TestAnApproverSignedOutWhileTheirApprovalWaitsApprovesNothing(t *testing.T) {
	web := newWebServer(t)
	phone := web.phone("leaving-approver")
	tv := newTV(t, web.base)
	tv.start("")
	web.deploy.holdPeriodicChecks()
	proxied, proxy := web.deploy.serveThroughProxy(fmt.Sprintf("127.0.0.1:%d", servertest.ClosedPort(t)))
	arrived, release := holdAccountApply(t, proxy)
	answers := approving(proxied, phone, tv.code)
	awaitHeld(t, "the approval to take its account", arrived)
	if out := send(t, appClient, http.MethodPost, web.base+"/api/v1/sign-out", bearer(phone), nil); out.status != http.StatusNoContent {
		t.Fatalf("signing the phone out on another replica: status %d, want 204: %s", out.status, out.body)
	}
	sleepBeforeMove()
	release()
	wantRefusal(t, "an approval by a phone signed out meanwhile", (<-answers).reply, http.StatusUnauthorized, "not-signed-in", "sign-in")
	tv.wantWaiting("after an approval by a phone signed out meanwhile")
}

// A TV's sign-in is a device like any other: a second TV leaves the first
// signed in; it stays however long it is unused; signed out from the person's list, by the account turned off, or
// by the provider refusing the person, it ends; and a TV can't approve another.
func TestATVSignInEndsAsAnyDeviceDoesAndCannotApproveAnother(t *testing.T) {
	web := newWebServer(t)
	phone := web.phone("tv-household")
	kitchen, lounge := newTV(t, web.base), newTV(t, web.base)
	kitchen.start("Kitchen TV")
	kitchenTV := web.approvedByPhone(kitchen, phone)
	lounge.start("Lounge TV")
	loungeTV := web.approvedByPhone(lounge, phone)
	for _, credential := range []string{kitchenTV, loungeTV} {
		if got := me(t, web.base, credential); got.status != http.StatusOK {
			t.Fatalf("a TV after a second TV signed in: status %d, want 200: %s", got.status, got.body)
		}
	}

	// A TV has no web sign-in's limits: unused for 40 days, 31 days after it signed in, it is still signed in.
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE devices SET last_used_at = now() - interval '40 days', created_at = now() - interval '31 days' WHERE id = $1",
		deviceIDOf(t, web.deploy, loungeTV))
	if got := me(t, web.base, loungeTV); got.status != http.StatusOK {
		t.Fatalf("a TV unused for 40 days, 31 days after it signed in: status %d, want 200: %s", got.status, got.body)
	}

	waiting := newTV(t, web.base)
	waiting.start("")
	wantRefusal(t, "a TV finding a code", findTV(t, web.base, loungeTV, waiting.code).reply, http.StatusForbidden, "cannot-approve", "update-app")
	wantRefusal(t, "a TV approving a code", approveTV(t, web.base, loungeTV, waiting.code).reply, http.StatusForbidden, "cannot-approve", "update-app")
	waiting.wantWaiting("after a TV tried to approve it")
	wantPublished(t, web.base, "/api/{version}/tv-approvals/{code}", "post", "cannot-approve", http.StatusForbidden, "update-app")

	if out := deleteDevice(t, web.base, phone, deviceIDOf(t, web.deploy, kitchenTV)); out.status != http.StatusNoContent {
		t.Fatalf("signing the TV out from the phone's list: status %d, want 204: %s", out.status, out.body)
	}
	wantRefusal(t, "a TV signed out from the list", me(t, web.base, kitchenTV), http.StatusUnauthorized, "not-signed-in", "sign-in")
	if got := me(t, web.base, loungeTV); got.status != http.StatusOK {
		t.Fatalf("the other TV after one was signed out: status %d, want 200: %s", got.status, got.body)
	}

	turnedOff := web.phone("tv-turned-off")
	den := newTV(t, web.base)
	den.start("")
	denTV := web.approvedByPhone(den, turnedOff)
	if out, code := web.deploy.operate("account", "off", "--account", web.deploy.accountOf("tv-turned-off")["id"]); code != 0 {
		t.Fatalf("account off exited %d:\n%s", code, out)
	}
	wantRefusal(t, "a TV of an account turned off", me(t, web.base, denTV), http.StatusUnauthorized, "not-signed-in", "sign-in")

	// The household's only grant is the phone's: the provider now refuses the person.
	web.issuer.on("refresh-tv-household-android-mobile", answerWith(http.StatusBadRequest, []byte(`{"error":"access_denied"}`)))
	web.deploy.makeChecksDue()
	waitFor(t, "the TV of a person the provider refuses to end", func() bool { return me(t, web.base, loungeTV).status == http.StatusUnauthorized })
}

//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// Trying again a code a TV really held is no guess: a double tap on a code the
// person approved, before and after the TV signed in, and a code that ended
// while they typed it, are told no TV waits, and leave a person with nine
// misses able to approve their own new TV. Different codes that matched no TV
// still count, and the eleventh is refused with when to try again.
func TestADoubleTapOrAJustEndedCodeIsNoMissButTheEleventhDifferentMissIsRefused(t *testing.T) {
	web := newWebServer(t)
	phone := web.phone("double-tapper")
	for index := range 9 {
		wantRefusal(t, fmt.Sprintf("miss %d", index+1), findTV(t, web.base, phone, madeUpCode(index)).reply, http.StatusNotFound, "code-ended", "reload")
	}

	tapped := newTV(t, web.base)
	tapped.start("")
	if first := approveTV(t, web.base, phone, tapped.code); first.status != http.StatusNoContent {
		t.Fatalf("approving a waiting code: status %d, want 204: %s", first.status, first.body)
	}
	wantRefusal(t, "a second tap before the TV signed in", approveTV(t, web.base, phone, tapped.code).reply, http.StatusNotFound, "code-ended", "reload")
	tapped.signedIn("a TV approved with a double tap")
	wantRefusal(t, "a third tap after the TV signed in", approveTV(t, web.base, phone, tapped.code).reply, http.StatusNotFound, "code-ended", "reload")

	ended := newTV(t, web.base)
	ended.start("")
	// Moved, never waited for.
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE tv_sign_ins SET expires_at = now() - interval '1 second' WHERE code = $1", ended.code[:4]+ended.code[5:])
	wantRefusal(t, "a code that ended while it was typed", findTV(t, web.base, phone, ended.code).reply, http.StatusNotFound, "code-ended", "reload")
	wantRefusal(t, "approving a code that ended while it was typed", approveTV(t, web.base, phone, ended.code).reply, http.StatusNotFound, "code-ended", "reload")

	own := newTV(t, web.base)
	own.start("")
	if got := me(t, web.base, web.approvedByPhone(own, phone)); got.status != http.StatusOK {
		t.Fatalf("the person's own new TV after nine misses, a double tap and an ended code: status %d, want 200: %s", got.status, got.body)
	}

	wantRefusal(t, "the tenth different miss", findTV(t, web.base, phone, madeUpCode(9)).reply, http.StatusNotFound, "code-ended", "reload")
	over := findTV(t, web.base, phone, madeUpCode(10))
	wantRefusal(t, "the eleventh different miss", over.reply, http.StatusTooManyRequests, "too-many-codes", "retry")
	wantRetryAfter(t, "the eleventh different miss", over)
}

// A TV request past the replica's places for TV sign-ins is told when to try again.
func TestATVRequestPastItsPlacesIsToldWhenToTryAgain(t *testing.T) {
	web := newWebServer(t)
	web.deploy.holdPeriodicChecks()
	blocked, release := lockIn(t, web.deploy, "lock table tv_sign_ins in access exclusive mode")
	var holding []<-chan webReply
	for range 4 {
		answers := make(chan webReply, 1)
		go func() {
			body := jsonBody(t, map[string]any{"code": madeUpCode(1), "verifier": randomToken(t, 32)})
			answer, err := rawSend(appClient, http.MethodPost, web.base+tvSignInsRoute+"/finish", appHeader(""), body)
			if err != nil {
				answer = webReply{reply: reply{status: -1, body: []byte(err.Error())}}
			}
			answers <- answer
		}()
		holding = append(holding, answers)
	}
	servertest.WaitUntil(t, "four TV requests to hold their places", func() bool { return blocked() == 4 })
	turned := newTV(t, web.base).startWith(appHeader(""), "")
	wantRefusal(t, "a TV start past its places", turned.reply, http.StatusTooManyRequests, "too-busy", "retry")
	wantRetryAfter(t, "a TV start past its places", turned)
	release()
	for _, answers := range holding {
		<-answers
	}
}

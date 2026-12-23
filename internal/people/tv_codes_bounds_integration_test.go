//go:build integration

package people_test

import (
	"bytes"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// Guessing is the guesser's own problem: an account whose tries matched no TV
// ten times in ten minutes is told to wait, whether it looked codes up or tried
// to approve them, while another person approves their own TV, whose code the
// guesser tried, as if nothing had happened. What is not a code at all is not a
// miss. The guesser may try again once its oldest miss is ten minutes old.
func TestAnotherAccountsMissesNeverStopAPersonApprovingTheirOwnTV(t *testing.T) {
	web := newWebServer(t)
	guesser := web.phone("guesser")
	owner := web.phone("owner")
	tv := newTV(t, web.base)
	tv.start("")

	for _, notACode := range []string{"AEIO-UAEI", "BCDF-GHJ", "BCDF-GHJKL", "BCDF-GHJ1", "BCDFGHJKLM", "IOIO-IOIO"} {
		for range 4 {
			wantRefusal(t, "a find of "+notACode, findTV(t, web.base, guesser, notACode).reply, http.StatusNotFound, "code-ended", "reload")
		}
	}
	for index := range 10 {
		code := madeUpCode(index)
		missed := findTV(t, web.base, guesser, code)
		if index%2 == 1 {
			missed = approveTV(t, web.base, guesser, code)
		}
		wantRefusal(t, fmt.Sprintf("miss %d", index+1), missed.reply, http.StatusNotFound, "code-ended", "reload")
	}
	over := findTV(t, web.base, guesser, madeUpCode(10))
	wantRefusal(t, "an eleventh miss in ten minutes", over.reply, http.StatusTooManyRequests, "too-many-codes", "retry")
	wantRetryAfter(t, "an eleventh miss in ten minutes", over)
	wantRefusal(t, "the guesser trying the owner's code", approveTV(t, web.base, guesser, tv.code).reply, http.StatusTooManyRequests, "too-many-codes", "retry")

	web.approvedByPhone(tv, owner)
	if got := tvDevices(t, web.base, guesser); got != 0 {
		t.Fatalf("the guesser has %d TVs", got)
	}

	// Moved, never waited for.
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE tv_code_misses SET at = at - interval '10 minutes'")
	wantRefusal(t, "a try once the misses are ten minutes old", findTV(t, web.base, guesser, madeUpCode(11)).reply, http.StatusNotFound, "code-ended", "reload")
	wantPublished(t, web.base, "/api/{version}/tv-approvals/{code}", "get", "too-many-codes", http.StatusTooManyRequests, "retry")
}

// Twenty misses from one account at once, on two replicas, all held where they
// count the account's misses, are counted one at a time: exactly ten are told
// no TV waits, and ten to wait.
func TestTwentyMissesFromOneAccountAtOnceAreCountedOneAtATime(t *testing.T) {
	web := newWebServer(t)
	guesser := web.phone("eager-guesser")
	second, _ := web.deploy.replica()
	web.deploy.holdPeriodicChecks()
	queued, release := queueIn(t, web.deploy, "lock table tv_code_misses in access exclusive mode")
	answers := make(chan webReply, 20)
	var group sync.WaitGroup
	for index := range 20 {
		base := web.base
		if index%2 == 1 {
			base = second
		}
		group.Add(1)
		go func() {
			defer group.Done()
			answer, err := rawSend(appClient, http.MethodGet, base+tvApprovalRoute+madeUpCode(index), appHeader(guesser), nil)
			if err != nil {
				answer = webReply{reply: reply{status: -1, body: []byte(err.Error())}}
			}
			answers <- answer
		}()
	}
	t.Cleanup(group.Wait)
	servertest.WaitUntil(t, "twenty finds to wait to count the misses", func() bool { return queued() == 20 })
	release()
	counts := map[string]int{}
	for range 20 {
		answer := <-answers
		reason := "none"
		if answer.status > 0 {
			reason, _ = answer.object(t)["reason"].(string)
		}
		counts[fmt.Sprintf("%d %s", answer.status, reason)]++
	}
	if counts["404 code-ended"] != 10 || counts["429 too-many-codes"] != 10 || len(counts) != 2 {
		t.Fatalf("twenty misses at once gave %v, want ten 404 code-ended and ten 429 too-many-codes", counts)
	}
}

// At most a thousand codes wait at once, across replicas. With 999 waiting and
// one start held after it took the bound's lock, a start on another replica is
// told at once to try again, without waiting for the lock; the held start is
// then admitted, and the next is turned away for the bound, which the operator
// is told of.
func TestAtMostAThousandTVCodesWaitAndAStartAtTheBoundTurnsOthersAwayAtOnce(t *testing.T) {
	web := newWebServer(t)
	for range 999 {
		newTV(t, web.base).start("")
	}
	// The sign-in checks, and the minute's clean-up of ended codes under their turn, send nothing meanwhile.
	web.deploy.holdPeriodicChecks()
	proxied, proxy := web.deploy.serveThroughProxy()
	arrived, releaseHeld := holdAfterTheBoundsLock(t, proxy)

	heldTV := newTV(t, proxied)
	admitted := make(chan webReply, 1)
	go func() {
		body := jsonBody(t, map[string]any{"app": tvApp, "challenge": heldTV.challenge()})
		answer, err := rawSend(appClient, http.MethodPost, proxied+tvSignInsRoute, appHeader(""), body)
		if err != nil {
			answer = webReply{reply: reply{status: -1, body: []byte(err.Error())}}
		}
		admitted <- answer
	}()
	awaitHeld(t, "a start to take the bound's lock", arrived)
	turned := newTV(t, web.base).startWith(appHeader(""), "")
	wantRefusal(t, "a start while another holds the bound's lock", turned.reply, http.StatusTooManyRequests, "too-busy", "retry")
	wantRetryAfter(t, "a start while another holds the bound's lock", turned)
	// The held start is blocked in the DB proxy after taking the bound's lock until releaseHeld.
	releaseHeld()
	if got := <-admitted; got.status != http.StatusCreated {
		t.Fatalf("the held start, the thousandth: status %d, want 201: %s", got.status, got.body)
	}

	over := newTV(t, web.base).startWith(appHeader(""), "")
	wantRefusal(t, "a start with a thousand codes waiting", over.reply, http.StatusTooManyRequests, "too-busy", "retry")
	if got := over.header.Get("Retry-After"); got != "60" {
		t.Fatalf("a start with a thousand codes waiting: Retry-After %q, want 60", got)
	}
	wantPublished(t, web.base, "/api/{version}/tv-sign-ins", "post", "too-busy", http.StatusTooManyRequests, "retry")
	awaitCounted(t, web.process, countedFailure("the TV code bound was reached", "startTvSignIn"))
}

// holdAfterTheBoundsLock keeps the first statement about the TV codes, or the
// commit, that the replica sends after it takes a transaction's advisory lock,
// until release: a TV start then holds the bound's lock, whether it counts,
// writes or commits next.
func holdAfterTheBoundsLock(t *testing.T, proxy *testenv.DBProxy) (<-chan struct{}, func()) {
	t.Helper()
	arrived, until := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(until) })
	t.Cleanup(release)
	var mu sync.Mutex
	locked := false
	proxy.OnStatement(func(sent []byte) bool {
		mu.Lock()
		defer mu.Unlock()
		lower := bytes.ToLower(sent)
		if bytes.Contains(lower, []byte("pg_try_advisory_xact_lock")) {
			locked = true
			return false
		}
		return locked && (bytes.Contains(lower, []byte("tv_sign_ins")) || bytes.Contains(lower, []byte("commit")))
	}, func() {
		close(arrived)
		<-until
	}, func() { <-until })
	return arrived, release
}

// A flood of TV sign-ins takes only the TV's few places on a replica: with them
// all held, every other TV request is told to try again, while a signed-in
// viewer is served and a phone signs in.
func TestAFloodOfTVSignInsLeavesEveryoneElseServed(t *testing.T) {
	web := newWebServer(t)
	viewer := web.phone("steady-viewer")
	web.deploy.holdPeriodicChecks()
	blocked, release := lockIn(t, web.deploy, "lock table tv_sign_ins in access exclusive mode")
	finishing := func() <-chan webReply {
		answers := make(chan webReply, 1)
		go func() {
			body := jsonBody(t, map[string]any{"code": madeUpCode(1), "verifier": randomToken(t, 32)})
			answer, err := rawSend(appClient, http.MethodPost, web.base+tvSignInsRoute+"/finish", appHeader(""), body)
			if err != nil {
				answer = webReply{reply: reply{status: -1, body: []byte(err.Error())}}
			}
			answers <- answer
		}()
		return answers
	}
	var holding []<-chan webReply
	for range 4 {
		holding = append(holding, finishing())
	}
	servertest.WaitUntil(t, "four TV requests to hold their places", func() bool { return blocked() == 4 })
	var flood []<-chan webReply
	for range 16 {
		flood = append(flood, finishing())
	}
	for _, answers := range flood {
		wantRefusal(t, "a TV request past its places", (<-answers).reply, http.StatusTooManyRequests, "too-busy", "retry")
	}
	wantRefusal(t, "a TV start past its places", newTV(t, web.base).startWith(appHeader(""), "").reply, http.StatusTooManyRequests, "too-busy", "retry")
	if got := me(t, web.base, viewer); got.status != http.StatusOK {
		t.Fatalf("a signed-in viewer during the flood: status %d, want 200: %s", got.status, got.body)
	}
	web.phone("newcomer")
	release()
	for _, answers := range holding {
		wantRefusal(t, "a held finish of a made-up code", (<-answers).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	}
}

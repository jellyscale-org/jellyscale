//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// madeUpRequest is a signed-in operation asked with a value shaped like a
// credential that is nobody's.
func madeUpRequest(t *testing.T, bodyLength int) string {
	t.Helper()
	return fmt.Sprintf("POST /api/v1/sign-out HTTP/1.1\r\nHost: server\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n",
		randomToken(t, 32), bodyLength)
}

// wantNewcomersServed opens two more connections to a full replica and wants
// both served.
func wantNewcomersServed(t *testing.T, base string) {
	t.Helper()
	first, second := dial(t, base, ""), dial(t, base, "")
	second.wantServed(t, "the second newcomer")
	first.wantServed(t, "the first newcomer")
}

// A value shaped like a credential protects nothing until the database has
// accepted it: while it is being looked up, its connection is dropped to make
// room like any other.
func TestCredentialsStillBeingLookedUpDontKeepNewcomersOut(t *testing.T) {
	t.Parallel()
	deploy := newFakeDeployment(t, newFakeProvider(t))
	// The replica's own address: connections reach it in the order opened here.
	base, _ := deploy.replica()
	deploy.holdPeriodicChecks()
	// Every look-up of a credential waits for the devices, which the check holds,
	// for as long as the server waits for its database.
	_, release := lockIn(t, deploy, "lock table devices in access exclusive mode")
	defer release()
	oldest := dial(t, base, madeUpRequest(t, 0))
	servertest.WaitUntil(t, "the oldest request's look-up to wait", func() bool {
		return deploy.count(`select count(*)::text from pg_stat_activity where datname = current_database()
			and wait_event_type = 'Lock' and query ilike '%credential_hash%'`) >= 1
	})
	others := []connection{oldest}
	for range connectionBound - 1 {
		others = append(others, dial(t, base, madeUpRequest(t, 0)))
	}
	wantNewcomersServed(t, base)
	others[0].wantClosedUnanswered(t, "the oldest look-up")
	others[1].wantClosedUnanswered(t, "the next oldest")
}

// A refused value protects nothing either, while the rest of its request is
// still to come.
func TestRefusedCredentialsWithUnfinishedBodiesDontKeepNewcomersOut(t *testing.T) {
	t.Parallel()
	_, _, base := plainServer(t)
	var refused []connection
	for range connectionBound {
		refused = append(refused, dial(t, base, madeUpRequest(t, 100)))
	}
	for i, conn := range refused {
		if resp, body := conn.answer(t, time.Minute); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("refused connection %d: status %d, want 401: %s", i, resp.StatusCode, body)
		}
	}
	wantNewcomersServed(t, base)
}

// beginStalled sends a request on a connection in use, without its body, and
// returns once the server has begun it: it then asks for the body.
func (conn connection) beginStalled(t *testing.T) {
	t.Helper()
	conn.write(t, strings.Replace(stalledBody, "Content-Length", "Expect: 100-continue\r\nContent-Length", 1))
	if err := conn.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HTTP/1.1 100 Continue\r\n", "\r\n"} {
		if line, err := conn.reader.ReadString('\n'); err != nil || line != want {
			t.Fatalf("the server did not ask for the body: %q, %v", line, err)
		}
	}
}

// A connection is protected only while it carries a verified request: a later
// request on it that signs nobody in is dropped to make room in its turn.
func TestAConnectionIsProtectedOnlyForItsVerifiedRequest(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	deploy.serve()
	credential := issuer.signInAsSubject(t, deploy.publicAddress, "once-verified", "first", nil)
	base, _ := deploy.replica()
	reused := dial(t, base, "GET /api/v1/me HTTP/1.1\r\nHost: server\r\nAuthorization: Bearer "+credential+"\r\n\r\n")
	if response, body := reused.answer(t, time.Minute); response.StatusCode != http.StatusOK {
		t.Fatalf("the verified request: status %d: %s", response.StatusCode, body)
	}
	reused.beginStalled(t)
	others := stall(t, base, connectionBound-1)
	newcomer := dial(t, base, "")
	reused.wantClosedUnanswered(t, "the signed-out request on a connection once verified")
	others[0].wantOpen(t, "a younger unfinished request")
	newcomer.wantServed(t, "the newcomer")
}

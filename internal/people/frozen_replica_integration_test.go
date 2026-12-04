//go:build integration

package people_test

import (
	"bytes"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// Each check here freezes a replica inside a save of a sign-in check, as a
// suspended or cut-off machine is, and has Postgres end what it held.

// awaitSessionEnded waits until Postgres has ended the transaction a frozen
// replica left idle: no session of the deployment is left in one.
func (deploy *deployment) awaitSessionEnded() {
	deploy.t.Helper()
	waitFor(deploy.t, "Postgres to end the frozen replica's transaction", func() bool {
		return servertest.CountRows(deploy.t, deploy.db.Name, `select count(*) from pg_stat_activity
			where datname = current_database() and state = 'idle in transaction'`) == 0
	})
}

// A renewal whose save Postgres ended while its replica was frozen is saved
// when the replica resumes: the provider is asked once, not again.
func TestARenewalSavedByAFrozenReplicaIsKeptWhenItResumes(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, proxy := deploy.servePublicThroughProxy()
	const subject = "frozen-save"
	provider.signIn(t, base, subject, "android-mobile")

	provider.queue("renewed", idClaims(provider.URL, subject, "", time.Now().Add(5*time.Minute)), provider.key)
	held, release := holdStatement(t, proxy, "failing_since = NULL")
	deploy.makeChecksDue()
	awaitHeld(t, "the renewal's save to be held", held)
	deploy.awaitSessionEnded()
	release()

	waitFor(t, "the renewal to be saved", deploy.checksSettled)
	if presented := provider.presentedRefreshTokens(); len(presented) != 1 {
		t.Fatalf("the provider was asked to renew %d times (%v), want once", len(presented), presented)
	}
}

// A person signs in through one replica while another is frozen holding their
// account, and once it resumes every device stays signed in.
func TestASignInGoesThroughWhileAReplicaIsFrozenHoldingTheAccount(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	frozenBase, proxy := deploy.servePublicThroughProxy()
	const subject = "frozen-account"
	first := provider.signIn(t, frozenBase, subject, "android-mobile")

	provider.queue("renewed", idClaims(provider.URL, subject, "", time.Now().Add(5*time.Minute)), provider.key)
	held, release := holdStatement(t, proxy, "failing_since = NULL")
	deploy.makeChecksDue()
	awaitHeld(t, "the renewal's save to be held with the account taken", held)
	other, _ := deploy.replica()
	deploy.awaitSessionEnded()
	// The sign-in starts at the public address. Its steps that take the account
	// go through the other replica.
	ph := newPhone(t, frozenBase)
	start := ph.open()
	nonce, state := queryParam(t, start.location, "nonce"), queryParam(t, start.location, "state")
	provider.queue("second", idClaims(provider.URL, subject, nonce, time.Now().Add(5*time.Minute)), provider.key)
	back := send(t, ph.browser, http.MethodGet, other+"/api/v1/sign-in/return?code=fake-code&state="+url.QueryEscape(state), nil, nil)
	ph.base = other
	created := ph.exchange(queryParam(t, back.location, "code"))
	if created.status != http.StatusCreated {
		t.Fatalf("signing in through the other replica: status %d, want 201: %s", created.status, created.body)
	}
	second := stringField(t, created.object(t), "credential")
	release()

	deploy.awaitPassOver()
	assertSignedIn(t, other, "after the frozen replica resumed", first, second)
}

// A replica frozen while storing a renewed token, whose turn to check Postgres
// ended, resumes after another replica renewed the same sign-in: the token kept
// is the provider's latest.
func TestAReplicaResumedAfterAnotherRenewedKeepsTheNewerToken(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, proxy, frozen := deploy.startThroughProxy(strings.TrimPrefix(deploy.publicAddress, "http://"))
	const subject = "frozen-token"
	provider.signIn(t, base, subject, "android-mobile")
	claims := idClaims(provider.URL, subject, "", time.Now().Add(5*time.Minute))

	provider.queue("frozen-renewal", claims, provider.key)
	stored, until := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(until) })
	t.Cleanup(release)
	answered := proxy.OnStatement(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("SET refresh_sealed")) },
		func() {
			close(stored)
			<-until
		}, nil)
	deploy.makeChecksDue()
	awaitHeld(t, "the renewed token's store to be held", stored)
	if err := frozen.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = frozen.Signal(syscall.SIGCONT) })
	// What Postgres does to a vanished machine's session on its keepalives.
	ended := servertest.CountRows(t, deploy.db.Name, `select count(pg_terminate_backend(pid)) from pg_locks
		where locktype = 'advisory' and granted and database = (select oid from pg_database where datname = current_database())`)
	if ended != 1 {
		t.Fatalf("ended %d sessions holding the frozen replica's turn, want 1", ended)
	}
	waitFor(t, "the frozen replica's turn to end", func() bool { return !deploy.passRunning() })

	provider.queue("newer-renewal", claims, provider.key)
	deploy.replica()
	waitFor(t, "the other replica's renewal", func() bool {
		return provider.tokenCalls() >= 3 && deploy.checksSettled()
	})
	release()
	awaitHeld(t, "the held store to be answered", answered)
	tries := leaseTries(proxy)
	if err := frozen.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	// Its next try shows that what it resumed is over.
	waitFor(t, "the resumed replica's check to end", func() bool { return leaseTries(proxy) > tries })

	provider.queue("next", claims, provider.key)
	deploy.makeChecksDue()
	waitFor(t, "the next renewal", func() bool { return provider.tokenCalls() >= 4 })
	// Each replica presented the first token once.
	presented := provider.presentedRefreshTokens()
	if next := presented[2]; next != "refresh-newer-renewal" {
		t.Fatalf("the next renewal presented %q, want the provider's latest, refresh-newer-renewal (all: %v)", next, presented)
	}
}

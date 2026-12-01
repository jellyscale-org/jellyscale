//go:build integration

package people_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The periodic checks have their own way to the provider: with every sign-in
// place taken and the provider holding them, a due account is still renewed.
func TestAccountsAreRenewedWhileEverySignInPlaceIsTaken(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	viewer := issuer.signInAsSubject(t, deploy.publicAddress, "due-viewer", "first", nil)
	setup.Kill()
	base, checkNow := deploy.serveWithChecksHeld(strings.TrimPrefix(deploy.publicAddress, "http://"))

	var begun []attempt
	for range exchangesAtOnce {
		begun = append(begun, beginAt(t, base))
	}
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	var holding, givenUp atomic.Int32
	var answers []<-chan inFlight
	for index, one := range begun {
		code := fmt.Sprintf("held-%d", index)
		right := issuer.grants(code, issuer.claimsFor(code, one.nonce, nil))
		issuer.on(code, func(writer http.ResponseWriter, request *http.Request) {
			holding.Add(1)
			select {
			case <-gate:
				right(writer, request)
			case <-request.Context().Done():
				givenUp.Add(1)
			}
		})
		answers = append(answers, one.returning(base, code))
	}
	waitFor(t, "every sign-in place to be taken", func() bool { return holding.Load() == exchangesAtOnce })

	// How many places were still taken when the renewal reached the provider.
	takenAtRenewal := make(chan int32, 1)
	renewed := issuer.grants("renewed", issuer.claimsFor("due-viewer", "", nil))
	issuer.on("refresh-first", func(writer http.ResponseWriter, request *http.Request) {
		select {
		case takenAtRenewal <- holding.Load() - givenUp.Load():
		default:
		}
		renewed(writer, request)
	})
	deploy.makeChecksDue()
	checkNow()
	// Ends when the renewal arrives, or when the server gives up on a held
	// sign-in, which is what would free a place for a renewal that waited.
	var taken int32 = -1
	bound, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	eventually(bound, func() bool {
		select {
		case taken = <-takenAtRenewal:
			return true
		default:
			return givenUp.Load() > 0
		}
	})
	if taken != exchangesAtOnce {
		t.Fatalf("the renewal did not reach the provider with all %d sign-in places taken (taken then: %d, -1 for no renewal)",
			exchangesAtOnce, taken)
	}
	waitFor(t, "the renewal to be applied", func() bool { return deploy.checksSettled() || givenUp.Load() > 0 })
	if got := givenUp.Load(); got != 0 {
		t.Fatalf("the renewal was not applied before %d held sign-ins ran out", got)
	}
	if got := me(t, base, viewer); got.status != http.StatusOK {
		t.Fatalf("the renewed viewer: status %d: %s", got.status, got.body)
	}
	open()
	for _, answer := range answers {
		codeOf(t, awaitAnswer(t, "a held sign-in", answer))
	}
}

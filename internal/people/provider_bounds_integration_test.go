//go:build integration

package people_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

const (
	discoveryCooldown = 5 * time.Second
	// The most exchanges for people not signed in at the provider at once, and
	// the most that wait for one of those places.
	exchangesAtOnce  = 8
	exchangesWaiting = 16
)

const boundSignInReturn = "the provider sign-in bound was reached"

// Sign-ins that arrive together on a replica that has not yet read the
// provider's discovery document share one read of it, and none is read again.
func TestSignInsArrivingAtAColdStartShareOneDiscoveryRead(t *testing.T) {
	issuer := newScriptedIssuer(t)
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	issuer.script(func() { issuer.discoveryHold = gate })
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	address := func() string {
		return base + "/api/v1/sign-in?app=android-mobile&challenge=" + randomToken(t, 32) + "&state=" + randomToken(t, 32)
	}
	var written atomic.Int32
	var answers []<-chan inFlight
	for range 20 {
		ch := make(chan inFlight, 1)
		target := address()
		go func() {
			ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
				WroteRequest: func(httptrace.WroteRequestInfo) { written.Add(1) },
			})
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				ch <- inFlight{err: err}
				return
			}
			response, err := appClient.Do(request)
			if err != nil {
				ch <- inFlight{err: err}
				return
			}
			defer response.Body.Close()
			var body bytes.Buffer
			_, err = body.ReadFrom(response.Body)
			ch <- inFlight{answer: reply{status: response.StatusCode, location: response.Header.Get("Location"), body: body.Bytes()}, err: err}
		}()
		answers = append(answers, ch)
	}
	waitFor(t, "all 20 sign-ins to be sent and the discovery read to start", func() bool {
		return written.Load() == 20 && issuer.discoveryRequests() >= 1
	})
	if got := issuer.discoveryRequests(); got != 1 {
		t.Fatalf("20 sign-ins at a cold start read the discovery document %d times at once, want 1", got)
	}
	open()
	for _, answer := range answers {
		if got := awaitAnswer(t, "a sign-in", answer); got.status != http.StatusFound || !strings.HasPrefix(got.location, issuer.URL+"/authorize?") {
			t.Fatalf("a sign-in sharing the read: status %d to %q, want the provider: %s", got.status, got.location, got.body)
		}
	}
	send(t, appClient, http.MethodGet, address(), nil, nil)
	if got := issuer.discoveryRequests(); got != 1 {
		t.Fatalf("the discovery document was read %d times, want once", got)
	}
}

// While discovery fails, the server asks at most once in each cooldown, answers
// everyone else at once to try again, tells the operator, and reads the document
// again once the provider is well. The count allowed grows with the time the
// requests took, so a slow machine can't fail it.
func TestAFailingDiscoveryIsAskedAtMostOnceInEachCooldown(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	issuer.script(func() { issuer.discoveryDown = true })
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, process := deploy.serve()
	before, started := issuer.discoveryRequests(), time.Now()
	for range 40 {
		wantSentBack(t, "a sign-in while discovery fails", newPhone(t, base).open(), "provider-unavailable", "retry")
	}
	allowed := 1 + int(time.Since(started)/discoveryCooldown)
	if asked := issuer.discoveryRequests() - before; asked > allowed {
		t.Fatalf("40 sign-ins while discovery fails asked the provider %d times, want at most %d", asked, allowed)
	}
	issuer.script(func() { issuer.discoveryDown = false })
	waitFor(t, "a sign-in to reach the provider once it is well", func() bool {
		return strings.HasPrefix(newPhone(t, base).open().location, issuer.URL+"/authorize?")
	})
	awaitCounted(t, process, countedFailure("the provider discovery bound was reached", "signIn"))
}

// A pending sign-in reaches the provider once, across every replica, whether its
// answers arrive together or one after another, and whatever the first one got.
func TestAPendingSignInReachesTheProviderOnceAcrossReplicas(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	other, _ := deploy.replica()

	begun := beginAt(t, base)
	first := issuer.hold("once")
	answers := []<-chan inFlight{begun.returning(base, "once")}
	awaitHeld(t, "the first exchange", first.arrived)
	for range 3 {
		answers = append(answers, begun.returning(base, "once"), begun.returning(other, "once"))
	}
	for _, answer := range answers[1:] {
		wantSentBack(t, "a repeated answer while the first is at the provider", awaitAnswer(t, "a repeat", answer), "sign-in-ended", "sign-in")
	}
	first.answer(issuer.grants("once", issuer.claimsFor("once-subject", begun.nonce, nil)))
	codeOf(t, awaitAnswer(t, "the first answer", answers[0]))
	if got := issuer.exchanges(); got != 1 {
		t.Fatalf("one pending sign-in sent the provider %d codes, want 1", got)
	}

	refused := beginAt(t, base)
	issuer.on("refused", answerWith(http.StatusBadRequest, []byte(`{"error":"invalid_grant"}`)))
	wantSentBack(t, "a code the provider refuses", refused.returnWith(t, base, "refused"), "sign-in-ended", "sign-in")
	sent := issuer.exchanges()
	for _, replica := range []string{base, other} {
		wantSentBack(t, "the same pending sign-in again", refused.returnWith(t, replica, "another-code"), "sign-in-ended", "sign-in")
	}
	if got := issuer.exchanges(); got != sent {
		t.Fatalf("a used pending sign-in sent the provider %d more codes, want none", got-sent)
	}
}

// What keeps a pending sign-in single-use is kept while its cookie could still
// be used, and cleared once it can't.
func TestUsedSignInsAreKeptUntilTheyExpireAndThenCleared(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, process := deploy.serve()
	begin := func(code string) attempt {
		begun := beginAt(t, base)
		issuer.on(code, answerWith(http.StatusBadRequest, []byte(`{"error":"invalid_grant"}`)))
		begun.returnWith(t, base, code)
		return begun
	}
	begin("expiring")
	if got := deploy.count("select count(*)::text from used_sign_ins"); got != 1 {
		t.Fatalf("%d used sign-ins are kept after one, want 1", got)
	}
	// The one row so far is made to have expired; the next one has not.
	servertest.RunSQL(t, deploy.db.Name, "update used_sign_ins set expires_at = now() - interval '1 second'")
	kept := begin("kept")
	base, _ = deploy.restartDue(process, deploy.serve)
	waitFor(t, "the expired row to be cleared", func() bool {
		return deploy.count("select count(*)::text from used_sign_ins") == 1
	})
	sent := issuer.exchanges()
	wantSentBack(t, "a used sign-in after a periodic check", kept.returnWith(t, base, "kept"), "sign-in-ended", "sign-in")
	if got := issuer.exchanges(); got != sent {
		t.Fatalf("after the periodic check a used sign-in reached the provider again")
	}
}

// A code longer than the bound never reaches the provider; one at the bound does.
func TestAnOverlongProviderCodeNeverReachesTheProvider(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	long := strings.Repeat("c", 4097)
	issuer.on(long, answerWith(http.StatusBadRequest, []byte(`{"error":"invalid_grant"}`)))
	wantSentBack(t, "a code over the bound", beginAt(t, base).returnWith(t, base, long), "sign-in-ended", "sign-in")
	if got := issuer.exchanges(); got != 0 {
		t.Fatalf("a code of 4,097 bytes reached the provider")
	}
	begun := beginAt(t, base)
	atBound := strings.Repeat("c", 4096)
	issuer.on(atBound, issuer.grants("bound", issuer.claimsFor("bound-subject", begun.nonce, nil)))
	codeOf(t, begun.returnWith(t, base, atBound))
	if got := issuer.exchanges(); got != 1 {
		t.Fatalf("a code of 4,096 bytes reached the provider %d times, want once", got)
	}
}

// With every exchange place taken and the provider holding them, no more reach
// it, everyone over is told to try again, the operator is told, signed-in
// viewers are served, and the refused get in once the places are free.
func TestTheProviderIsAskedAboutNoMoreThanEightSignInsAtOnce(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, process := deploy.serve()
	viewer := issuer.signInAsSubject(t, base, "signed-in-before", "viewer", nil)
	signedInExchanges := issuer.exchanges()

	const asking = 40
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	type returned struct {
		begun  attempt
		answer inFlight
	}
	answers := make(chan returned, asking)
	var givenUp atomic.Int32 // Held exchanges the server gave up on.
	var begun []attempt
	for index := range asking {
		one := beginAt(t, base)
		code := fmt.Sprintf("gated-%d", index)
		right := issuer.grants(code, issuer.claimsFor("gated-"+code, one.nonce, nil))
		issuer.on(code, func(writer http.ResponseWriter, request *http.Request) {
			select {
			case <-gate:
				right(writer, request)
			case <-request.Context().Done():
				givenUp.Add(1)
			}
		})
		begun = append(begun, one)
	}
	for index, one := range begun {
		waiting := one.returning(base, fmt.Sprintf("gated-%d", index))
		go func() { answers <- returned{begun: one, answer: <-waiting} }()
	}

	var refused []returned
	bound, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	settled := eventually(bound, func() bool {
		// Every answer waiting is read at once: the provider holds the exchanges
		// only as long as the server waits for it.
		for len(answers) > 0 {
			refused = append(refused, <-answers)
		}
		return len(refused) >= asking-exchangesAtOnce || issuer.exchanges()-signedInExchanges > exchangesAtOnce
	})
	if got := issuer.exchanges() - signedInExchanges; got != exchangesAtOnce || !settled {
		t.Fatalf("with the provider holding them, %d of %d returns reached it and %d were answered; want %d and %d (held exchanges run out: %d)",
			got, asking, len(refused), exchangesAtOnce, asking-exchangesAtOnce, givenUp.Load())
	}
	for _, got := range refused {
		if got.answer.err != nil {
			t.Fatalf("a return over the bound: %v", got.answer.err)
		}
		wantSentBack(t, "a return over the bound", got.answer.answer, "too-busy", "retry")
	}
	if got := me(t, base, viewer); got.status != http.StatusOK {
		t.Fatalf("a signed-in viewer while every exchange place is taken: status %d: %s", got.status, got.body)
	}
	open()
	for range exchangesAtOnce {
		got := <-answers
		if got.answer.err != nil {
			t.Fatalf("a held return: %v", got.answer.err)
		}
		codeOf(t, got.answer.answer)
	}
	if got := issuer.exchanges() - signedInExchanges; got != exchangesAtOnce {
		t.Fatalf("a refused return reached the provider later: %d codes, want %d", got, exchangesAtOnce)
	}
	issuer.signInAsSubject(t, base, "refused-then-in", "again", nil)
	wantPublished(t, base, "/api/{version}/sign-in/return", "get", "too-busy", http.StatusTooManyRequests, "retry")
	awaitCounted(t, process, countedFailure(boundSignInReturn, "signInReturn"))
	secrets := []string{"integration-only-client-secret"}
	for _, one := range begun {
		secrets = append(secrets, one.state, one.cookie)
	}
	wantUnlogged(t, process, append(secrets, "gated-")...)
}

// person is one of many signing in at once.
type person struct {
	subject    string
	credential string
}

// try is one person's try: a sign-in begun, with the code the provider will
// answer it with.
type try struct {
	someone *person
	begun   attempt
	code    string
}

// beginTry starts a try, whose exchange the provider answers once gate is open.
func (someone *person) beginTry(ph *phone, issuer *scriptedIssuer, code string, gate <-chan struct{}) (try, error) {
	begun, err := begin(ph)
	if err != nil {
		return try{}, err
	}
	right := issuer.grants(code, issuer.claimsFor(someone.subject, begun.nonce, nil))
	issuer.on(code, func(writer http.ResponseWriter, request *http.Request) {
		<-gate
		right(writer, request)
	})
	return try{someone: someone, begun: begun, code: code}, nil
}

// finish takes a try from the provider's answer to the person's device. tooBusy
// is true when the server asked for another try.
func (one try) finish(returned func(reply)) (tooBusy bool, err error) {
	back := <-one.begun.returning(one.begun.ph.base, one.code)
	if back.err != nil {
		return false, back.err
	}
	returned(back.answer)
	if strings.Contains(back.answer.location, "reason=too-busy") && strings.Contains(back.answer.location, "action=retry") {
		return true, nil
	}
	_, oneTime, found := strings.Cut(back.answer.location, "?code=")
	if !found {
		return false, fmt.Errorf("a return answered %d to %q: %s", back.answer.status, back.answer.location, back.answer.body)
	}
	oneTime, _, _ = strings.Cut(oneTime, "&")
	status, body, err := postDevice(one.begun.ph.base, oneTime, one.begun.ph.verifier)
	if err != nil {
		return false, err
	}
	if status == http.StatusTooManyRequests && body["reason"] == "too-busy" && body["action"] == "retry" {
		return true, nil
	}
	credential, ok := body["credential"].(string)
	if status != http.StatusCreated || !ok {
		return false, fmt.Errorf("the device request answered %d: %v", status, body)
	}
	one.someone.credential = credential
	return false, nil
}

// postDevice is the app's device request, for use from many goroutines at once.
func postDevice(base, code, verifier string) (int, map[string]any, error) {
	request, err := json.Marshal(map[string]string{"code": code, "verifier": verifier})
	if err != nil {
		return 0, nil, err
	}
	response, err := appClient.Post(base+"/api/v1/devices", "application/json", bytes.NewReader(request))
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	body := map[string]any{}
	err = json.NewDecoder(response.Body).Decode(&body)
	return response.StatusCode, body, err
}

// Two hundred people signing in at the same moment all get in: while the
// provider is held the exchange bound is reached, and each person refused starts
// again, wave after wave, until none is left. Nothing here is timed.
func TestTwoHundredPeopleSigningInTogetherAllGetIn(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, process := deploy.serve()

	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	var mu sync.Mutex
	refusals := 0
	returned := func(back reply) {
		if strings.Contains(back.location, "reason=too-busy") {
			mu.Lock()
			refusals++
			mu.Unlock()
		}
	}

	var waiting []*person
	var everyone []*person
	for index := range 200 {
		everyone = append(everyone, &person{subject: fmt.Sprintf("crowd-%d", index)})
	}
	waiting = everyone
	for wave := 1; len(waiting) > 0; wave++ {
		var again []*person
		var wait sync.WaitGroup
		failures := make(chan error, 2*len(waiting))
		tries := make([]try, len(waiting))
		for index, someone := range waiting {
			ph := newPhone(t, base)
			code := fmt.Sprintf("wave-%d-%d", wave, index)
			wait.Go(func() {
				one, err := someone.beginTry(ph, issuer, code, gate)
				if err != nil {
					failures <- err
				}
				tries[index] = one
			})
		}
		wait.Wait()
		if len(failures) > 0 {
			t.Fatalf("wave %d, starting the sign-ins: %v", wave, <-failures)
		}
		for _, one := range tries {
			wait.Go(func() {
				tooBusy, err := one.finish(returned)
				if err != nil {
					failures <- err
				}
				if tooBusy {
					mu.Lock()
					again = append(again, one.someone)
					mu.Unlock()
				}
			})
		}
		if wave == 1 {
			bound, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			eventually(bound, func() bool {
				mu.Lock()
				defer mu.Unlock()
				atProvider := 0
				issuer.script(func() { atProvider = issuer.inFlight })
				return atProvider > exchangesAtOnce || (atProvider == exchangesAtOnce && refusals > 0)
			})
			cancel()
			open()
		}
		wait.Wait()
		close(failures)
		for err := range failures {
			t.Fatalf("wave %d: %v", wave, err)
		}
		if len(again) == len(waiting) {
			t.Fatalf("wave %d let none of %d people in", wave, len(waiting))
		}
		t.Logf("wave %d: %d got in, %d asked to try again", wave, len(waiting)-len(again), len(again))
		waiting = again
	}
	most := 0
	issuer.script(func() { most = issuer.mostInFlight })
	if most > exchangesAtOnce || refusals == 0 {
		t.Fatalf("the provider held %d exchanges at once and %d returns were asked to try again; want at most %d and at least one",
			most, refusals, exchangesAtOnce)
	}
	for _, someone := range everyone {
		if got := me(t, base, someone.credential); got.status != http.StatusOK {
			t.Fatalf("%s after the burst: status %d: %s", someone.subject, got.status, got.body)
		}
	}
	awaitCounted(t, process, countedFailure(boundSignInReturn, "signInReturn"))
}

// All of a sign-in's return shares one deadline: provider requests that each
// stay inside their own bound, but together pass it, end in a refusal that says
// to try again, and no sign-in. The stalls are the provider's own, at the
// production bounds: three of eight seconds each.
func TestASignInReturnHasOneDeadlineForAllItAsksOfTheProvider(t *testing.T) {
	t.Parallel()
	const stall = 8 * time.Second
	issuer := newScriptedIssuer(t)
	stalled := func(request *http.Request) {
		select {
		case <-time.After(stall):
		case <-request.Context().Done():
		}
	}
	issuer.script(func() {
		issuer.userinfo = func(writer http.ResponseWriter, request *http.Request) {
			stalled(request)
			writeJSON(writer, map[string]any{"sub": "slow-subject", "groups": []string{}})
		}
		issuer.interceptors["/jwks"] = func(writer http.ResponseWriter, request *http.Request) {
			stalled(request)
			writeJSON(writer, issuer.keys())
		}
	})
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	begun := beginAt(t, base)
	claims := issuer.claimsFor("slow-subject", begun.nonce, nil)
	delete(claims, "groups") // So that the server asks userinfo too.
	right := issuer.grants("slow", claims)
	issuer.on("slow", func(writer http.ResponseWriter, request *http.Request) {
		stalled(request)
		right(writer, request)
	})
	patient := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: noRedirect}
	back := send(t, patient, http.MethodGet, base+"/api/v1/sign-in/return?"+begun.returnQuery("slow"),
		map[string]string{"Cookie": begun.cookie}, nil)
	if !strings.Contains(back.location, "reason=provider-unavailable") && !strings.Contains(back.location, "reason=unavailable") {
		t.Fatalf("a return whose provider requests together pass its deadline: status %d to %q, want a refusal to try again", back.status, back.location)
	}
	if !strings.Contains(back.location, "action=retry") || strings.Contains(back.location, "code=") {
		t.Fatalf("the refusal at the deadline is %q, want action retry and no code", back.location)
	}
}

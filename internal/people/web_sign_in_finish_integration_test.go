//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// A code finishes a web sign-in only with the page key it was bound to and only
// with the pending sign-in it came from, whichever other thing is wrong gives
// the same answer, and none of the refused tries uses the code up.
func TestAWebCodeFinishesOnlyWithItsOwnKeyAndItsOwnPendingSignIn(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	got := web.reach(visitor, "finishing-viewer", "/")
	header := got.tab.finishHeader()

	// Another pending sign-in: a second start with the same key.
	other := web.browser()
	otherTab := &webTab{t: t, browser: other, key: got.tab.key, state: randomToken(t, 32)}
	otherTab.start("/")
	// A phone's pending cookie, sealed by the same server, under the web name.
	phone := newPhone(t, web.base)
	phoneStart := webSend(t, phone.browser, http.MethodGet,
		web.base+"/api/v1/sign-in?app=android-mobile&challenge="+phone.challenge()+"&state="+phone.appState, nil, nil)
	phonePending := phoneStart.cookie(phonePendingCookie).Value

	withPending := func(value string) http.Header {
		clone := header.Clone()
		if value != "" {
			clone.Set("Cookie", loopbackPendingCookie+"="+value)
		}
		return clone
	}
	// No cookie jar: only the header's cookie travels.
	bare := func(header http.Header, body []byte) webReply {
		return webSend(t, appClient, http.MethodPost, web.base+webSignInRoute, header, body)
	}
	wrong := map[string]webReply{
		"another page key":                bare(withPending(got.pending), (&webTab{t: t, key: randomToken(t, 32)}).finishBody(got.code, "")),
		"no pending sign-in":              bare(withPending(""), got.tab.finishBody(got.code, "")),
		"another pending sign-in":         bare(withPending(other.holds(loopbackPendingCookie)), got.tab.finishBody(got.code, "")),
		"a phone's pending sign-in":       bare(withPending(phonePending), got.tab.finishBody(got.code, "")),
		"a code nobody was given":         bare(withPending(got.pending), got.tab.finishBody(randomToken(t, 32), "")),
		"a code that is shaped as a code": bare(withPending(got.pending), got.tab.finishBody(strings.Repeat("A", 43), "")),
	}
	var first webReply
	for name, answer := range wrong {
		wantRefusal(t, name, answer.reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
		wantUncached(t, name, answer)
		wantCookiesKept(t, name, answer)
		if first.body == nil {
			first = answer
		} else if string(answer.body) != string(first.body) {
			t.Fatalf("%s: the answer %s differs from another refusal's %s: nothing may say which part was wrong", name, answer.body, first.body)
		}
	}

	// Each shape that is not a finish request at all.
	tooLarge := []byte(`{"code":"` + got.code + `","pageKey":"` + got.tab.key + `","name":"` + strings.Repeat("x", 4096) + `"}`)
	notJSON := header.Clone()
	notJSON.Set("Content-Type", "text/plain")
	badShapes := map[string]webReply{
		"a code one short":        got.tab.finishWith(header, []byte(`{"code":"`+got.code[1:]+`","pageKey":"`+got.tab.key+`"}`)),
		"a page key too short":    got.tab.finishWith(header, []byte(`{"code":"`+got.code+`","pageKey":"`+got.tab.key[:42]+`"}`)),
		"a page key with plus":    got.tab.finishWith(header, []byte(`{"code":"`+got.code+`","pageKey":"`+got.tab.key[1:]+`+"}`)),
		"no page key":             got.tab.finishWith(header, []byte(`{"code":"`+got.code+`"}`)),
		"no code":                 got.tab.finishWith(header, []byte(`{"pageKey":"`+got.tab.key+`"}`)),
		"a name that is not text": got.tab.finishWith(header, []byte(`{"code":"`+got.code+`","pageKey":"`+got.tab.key+`","name":5}`)),
		"not JSON":                got.tab.finishWith(header, []byte(`{`)),
		"another content type":    got.tab.finishWith(notJSON, got.tab.finishBody(got.code, "")),
		"over four kilobytes":     got.tab.finishWith(header, tooLarge),
	}
	for name, answer := range badShapes {
		wantRefusal(t, name, answer.reply, http.StatusBadRequest, "invalid-request", "update-app")
		wantUncached(t, name, answer)
		wantCookiesKept(t, name, answer)
	}

	// None of those used the code up, and a name is cut to 64 characters, never refused.
	done := got.tab.finish(got.code, strings.Repeat("n", 70))
	if done.status != http.StatusCreated {
		t.Fatalf("the right finish after every wrong one: status %d, want 201: %s", done.status, done.body)
	}
	device, _ := done.object(t)["device"].(map[string]any)
	if name, _ := device["name"].(string); len(name) != 64 {
		t.Fatalf("a 70-character name is %d characters, want it cut to 64", len(name))
	}
	// The same code again, with everything right, is a refusal and makes nothing.
	replay := bare(withPending(got.pending), got.tab.finishBody(got.code, ""))
	wantRefusal(t, "the same code a second time", replay.reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	if web.anyDevices() != 1 {
		t.Fatalf("%d sign-ins exist, want the one", web.anyDevices())
	}
}

// A code lasts 60 seconds: its stored end is a minute from when it was made, and
// once that has passed it finishes nothing.
func TestAWebCodeLastsSixtySecondsAndFinishesNothingAfter(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	before := time.Now()
	got := web.reach(visitor, "slow-viewer", "/")
	after := time.Now()
	end, err := strconv.ParseFloat(web.deploy.row("select extract(epoch from expires_at)::text from sign_in_codes"), 64)
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Unix(0, int64(end*float64(time.Second)))
	if expires.Before(before.Add(59*time.Second)) || expires.After(after.Add(61*time.Second)) {
		t.Fatalf("the code ends at %v, want 60 seconds after it was made (between %v and %v)", expires, before.Add(60*time.Second), after.Add(60*time.Second))
	}
	// Moved, never waited for.
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE sign_in_codes SET expires_at = now() - interval '1 second'")
	wantRefusal(t, "a code after its minute", got.tab.finish(got.code, "").reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	if web.anyDevices() != 0 {
		t.Fatalf("an expired code made a sign-in")
	}
	fresh := web.reach(visitor, "slow-viewer", "/")
	if done := fresh.tab.finish(fresh.code, ""); done.status != http.StatusCreated {
		t.Fatalf("a new sign-in after an expired one: status %d, want 201: %s", done.status, done.body)
	}
}

// Two finishes of one code at once, both waiting on the code's row, make one
// sign-in: the first to get the row wins and the other is refused.
func TestTwoFinishesOfOneCodeAtOnceMakeOneSignIn(t *testing.T) {
	web := newWebServer(t)
	web.deploy.holdPeriodicChecks()
	got := web.reach(web.browser(), "racing-viewer", "/")
	queued, release := queueIn(t, web.deploy, "select 1 from sign_in_codes for update")
	answers := make(chan webReply, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			answer, err := rawSend(got.tab.browser.client, http.MethodPost, web.base+webSignInRoute, got.tab.finishHeader(), got.tab.finishBody(got.code, ""))
			if err != nil {
				answer = webReply{reply: reply{status: -1, body: []byte(err.Error())}}
			}
			answers <- answer
		}()
	}
	t.Cleanup(group.Wait)
	servertest.WaitUntil(t, "both finishes to wait for the code", func() bool { return queued() == 2 })
	sleepBeforeMove()
	release()
	statuses := []int{(<-answers).status, (<-answers).status}
	if !(statuses[0] == http.StatusCreated && statuses[1] == http.StatusUnauthorized) && !(statuses[0] == http.StatusUnauthorized && statuses[1] == http.StatusCreated) {
		t.Fatalf("two finishes of one code gave statuses %v, want one 201 and one 401", statuses)
	}
	if web.anyDevices() != 1 {
		t.Fatalf("%d sign-ins exist, want the one", web.anyDevices())
	}
}

// A finish takes one of the few places a device request takes, and no more: with
// them all taken by device requests and finishes, one more of either is told to
// try again, while a signed-in browser is served.
func TestWebFinishesShareTheDeviceRequestPlaces(t *testing.T) {
	web := newWebServer(t)
	browserTab, _ := web.signIn(web.browser(), "steady-viewer", "")
	web.deploy.holdPeriodicChecks()
	var tabs []*webTab
	for range 3 {
		tab := web.browser().tab()
		tab.start("/")
		tabs = append(tabs, tab)
	}
	blocked, release := lockIn(t, web.deploy, "lock table sign_in_codes in access exclusive mode")
	finishing := func(tab *webTab) <-chan webReply {
		answers := make(chan webReply, 1)
		go func() {
			answer, err := rawSend(tab.browser.client, http.MethodPost, web.base+webSignInRoute, tab.finishHeader(), tab.finishBody(randomToken(t, 32), ""))
			if err != nil {
				answer = webReply{reply: reply{status: -1, body: []byte(err.Error())}}
			}
			answers <- answer
		}()
		return answers
	}
	holding := []<-chan webReply{finishing(tabs[0]), finishing(tabs[1])}
	phoneHolding := make(chan inFlight, 2)
	for range 2 {
		go func() {
			status, body, err := postDevice(web.base, randomToken(t, 32), randomToken(t, 32))
			reason, _ := body["reason"].(string)
			phoneHolding <- inFlight{answer: reply{status: status, body: []byte(reason)}, err: err}
		}()
	}
	servertest.WaitUntil(t, "four requests to hold database places", func() bool { return blocked() == 4 })
	over := <-finishing(tabs[2])
	wantRefusal(t, "a fifth finish", over.reply, http.StatusTooManyRequests, "too-busy", "retry")
	if got := browserTab.me(); got.status != http.StatusOK {
		t.Fatalf("a signed-in browser while the places are taken: status %d: %s", got.status, got.body)
	}
	release()
	for _, answers := range holding {
		if got := <-answers; got.status != http.StatusUnauthorized {
			t.Fatalf("a held finish with a made-up code: status %d %s, want 401", got.status, got.body)
		}
	}
	for range 2 {
		if got := <-phoneHolding; got.answer.status != http.StatusUnauthorized {
			t.Fatalf("a held device request with a made-up code: status %d, want 401", got.answer.status)
		}
	}
	wantPublished(t, web.base, "/api/{version}/sign-in/web", "post", "too-busy", http.StatusTooManyRequests, "retry")
}

// A web return takes one of the few places the provider is asked about: with
// them all held by returns the provider has not answered, a web return is told
// to try again and the provider is not asked.
func TestAWebReturnSharesThePlacesThePhoneReturnsTake(t *testing.T) {
	web := newWebServer(t)
	var holds []held
	var phones []attempt
	for index := range exchangesAtOnce {
		one := beginAt(t, web.base)
		code := fmt.Sprintf("held-%d", index)
		hold := web.issuer.hold(code)
		holds = append(holds, hold)
		phones = append(phones, one)
		answers := one.returning(web.base, code)
		_ = answers
		<-hold.arrived
	}
	exchanges := web.issuer.exchanges()
	tab := web.browser().tab()
	_, asked := tab.start("/")
	tag := web.newTag()
	web.promise(asked, "late-web-viewer", tag, time.Now())
	back := tab.providerReturn(asked, tag)
	wantInFragment(t, "a web return with every place held", back, web.base+"/", tab.state, "too-busy", "retry")
	if got := web.issuer.exchanges(); got != exchanges {
		t.Fatalf("the provider was asked %d more times for a web return with every place held, want none", got-exchanges)
	}
	for index, hold := range holds {
		hold.answer(web.issuer.grants(fmt.Sprintf("held-%d", index), web.issuer.claimsFor(fmt.Sprintf("held-viewer-%d", index), phones[index].nonce, nil)))
	}
}

// The code and the cookies of a sign-in never reach the server's log.
func TestAWebSignInLeavesNoCodeCookieOrKeyInTheServersLog(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	got := web.reach(visitor, "logged-viewer", "/")
	tab, done := got.tab, got.tab.finish(got.code, "")
	if done.status != http.StatusCreated {
		t.Fatalf("finish: status %d: %s", done.status, done.body)
	}
	wantUnlogged(t, web.process, got.code, tab.key, got.pending, visitor.holds(loopbackSessionCookie))
}

// A finish from another origin is refused, whatever the code, key and pending
// sign-in it carries, and uses nothing up: the page's own finish, with the same
// code, key and pending cookie, still makes the sign-in.
func TestAFinishFromAnotherOriginIsRefusedAndConsumesNothing(t *testing.T) {
	web := newWebServer(t)
	got := web.reach(web.browser(), "origin-finishing-viewer", "/")
	rows := []struct {
		name   string
		header map[string]string
		action string
	}{
		{"another site", map[string]string{"Sec-Fetch-Site": "cross-site"}, "ask-operator"},
		{"another site naming a foreign origin", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://elsewhere.test"}, "ask-operator"},
		{"another site naming the server's origin", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": web.base}, "ask-operator"},
		{"another port or name of the host", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "http://127.0.0.1:1"}, "ask-operator"},
		{"another port that says it is the same origin", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://127.0.0.1:1"}, "ask-operator"},
		{"another port, in an old browser", map[string]string{"Origin": "http://127.0.0.1:1"}, "ask-operator"},
		{"an origin of null", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "null"}, "ask-operator"},
		{"a browser that says nothing", map[string]string{}, "update-app"},
	}
	for _, row := range rows {
		header := http.Header{"Content-Type": {"application/json"}}
		for name, value := range row.header {
			header.Set(name, value)
		}
		answer := got.tab.finishWith(header, got.tab.finishBody(got.code, ""))
		wantRefusal(t, row.name, answer.reply, http.StatusForbidden, "wrong-origin", row.action)
		wantUncached(t, row.name, answer)
		wantCookiesKept(t, row.name, answer)
	}
	if web.anyDevices() != 0 {
		t.Fatalf("a finish from another origin made %d sign-ins", web.anyDevices())
	}
	if done := got.tab.finish(got.code, ""); done.status != http.StatusCreated {
		t.Fatalf("the page's own finish after the refused ones: status %d, want 201: %s", done.status, done.body)
	}
}

// A finish after the account is turned off makes no sign-in: turning it off
// deleted the code, so the finish is refused as any ended sign-in is, and
// turning the account on again brings nothing back.
func TestAFinishForAnAccountTurnedOffMakesNoSignIn(t *testing.T) {
	web := newWebServer(t)
	got := web.reach(web.browser(), "turned-off-finishing-viewer", "/")
	id := web.deploy.accountOf("turned-off-finishing-viewer")["id"]
	for _, state := range []string{"off", "on"} {
		if out, code := web.deploy.operate("account", state, "--account", id); code != 0 {
			t.Fatalf("account %s exited %d:\n%s", state, code, out)
		}
		label := "a finish after account " + state
		answer := got.tab.finish(got.code, "")
		wantRefusal(t, label, answer.reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
		wantCookiesKept(t, label, answer)
		if web.anyDevices() != 0 {
			t.Fatalf("%s made a sign-in", label)
		}
	}
}

// An operator who ends an account's sign-ins while a browser is finishing one is
// not stopped by it: the command succeeds, the finish is refused and no sign-in
// is left. The command is first in line for the account, the finish behind it.
func TestEndingSignInsWhileAWebSignInFinishesStopsNeitherWithAnError(t *testing.T) {
	commands := map[string][]string{
		"account off":      {"account", "off"},
		"account sign-out": {"account", "sign-out", "--all"},
	}
	for name, command := range commands {
		t.Run(name, func(t *testing.T) {
			web := newWebServer(t)
			web.deploy.holdPeriodicChecks()
			got := web.reach(web.browser(), "ending-while-finishing-viewer", "/")
			id := web.deploy.accountOf("ending-while-finishing-viewer")["id"]
			queued, release := queueIn(t, web.deploy, "select 1 from accounts for update")

			var group sync.WaitGroup
			t.Cleanup(group.Wait)
			var output string
			var exit int
			group.Go(func() { output, exit = web.deploy.operate(append(command, "--account", id)...) })
			servertest.WaitUntil(t, "the command to wait for the account", func() bool { return queued() == 1 })
			var answer webReply
			var sendErr error
			group.Go(func() {
				answer, sendErr = rawSend(got.tab.browser.client, http.MethodPost, web.base+webSignInRoute, got.tab.finishHeader(), got.tab.finishBody(got.code, ""))
			})
			servertest.WaitUntil(t, "the finish to wait behind the command", func() bool { return queued() == 2 })
			release()
			group.Wait()

			if exit != 0 {
				t.Fatalf("%s exited %d:\n%s", name, exit, output)
			}
			if sendErr != nil {
				t.Fatal(sendErr)
			}
			wantRefusal(t, "the finish behind "+name, answer.reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
			if web.anyDevices() != 0 {
				t.Fatalf("%d sign-ins are left, want none", web.anyDevices())
			}
		})
	}
}

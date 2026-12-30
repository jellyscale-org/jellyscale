//go:build integration

package people_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// operators are the groups of a person the configuration makes an operator.
var operators = []string{"operators"}

var (
	unconfirmedWords = regexp.MustCompile(`^unconfirmed since [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z \(operator status\)$`)
	failingWords     = regexp.MustCompile(`^failing since [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
	delayedWords     = regexp.MustCompile(`^delayed since ([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z)$`)
)

func wantCheck(t *testing.T, deploy *deployment, label, subject string, words *regexp.Regexp) string {
	t.Helper()
	check := deploy.checkOf(subject)
	if !words.MatchString(check) {
		t.Fatalf("%s: the operator's list says %q, want %s", label, check, words)
	}
	return check
}

// wantOperator fails unless each device answers with this operator status.
func wantOperator(t *testing.T, label string, want bool, bases []string, credentials ...string) {
	t.Helper()
	for _, base := range bases {
		for index, credential := range credentials {
			if got := isOperatorAt(t, base, credential); got != want {
				t.Fatalf("%s: device %d at %s: isOperator %t, want %t", label, index, base, got, want)
			}
		}
	}
}

func (deploy *deployment) unconfirmedOrDueGrants() int {
	return deploy.count("select count(*)::text from provider_grants where check_at <= now() and failing_since is not null")
}

func (issuer *scriptedIssuer) refreshes() int {
	return issuer.tokenRequests("refresh_token", "")
}

// renewals waits until the provider has been asked for count more renewals than
// before, and the periodic check that asked has ended.
func (deploy *deployment) renewals(issuer *scriptedIssuer, before, count int) {
	deploy.t.Helper()
	waitFor(deploy.t, "the renewals", func() bool { return issuer.refreshes() >= before+count })
	deploy.awaitPassOver()
}

// A renewal that learned a person's groups before a newer sign-in did, and
// applies them after it, changes nothing: the newer answer holds on every device
// and replica.
func TestWhatWasLearnedEarlierNeverReplacesANewerAnswer(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	first := issuer.signInAsSubject(t, deploy.publicAddress, "demoted", "first", operators)
	setup.Kill()
	deploy.makeChecksDue()
	renewal := issuer.hold("refresh-first")
	base, proxy := deploy.servePublicThroughProxy()
	awaitHeld(t, "the renewal", renewal.arrived)
	applying, release := holdAccountApply(t, proxy)
	renewal.answer(issuer.grants("renewed", issuer.claimsFor("demoted", "", operators)))
	awaitHeld(t, "the renewal to be about to apply what it learned", applying)

	second := issuer.signInAsSubject(t, base, "demoted", "second", []string{})
	wantOperator(t, "after the newer sign-in", false, []string{base}, second)
	release()
	deploy.awaitPassOver()
	other, _ := deploy.replica()
	wantOperator(t, "after the earlier answer applied", false, []string{base, other}, first, second)
	if check := deploy.checkOf("demoted"); check != "ok" {
		t.Fatalf("an earlier answer that was ignored left the check %q, want ok", check)
	}
}

// A renewal asked again after a lost answer learns when it is answered, not when
// it first asked: a later answer on an older sign-in replaces what a sign-in
// learned in between.
func TestALaterAnswerOnAnOlderSignInWins(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	deploy.answerGrace = 10 * time.Second
	_, setup := deploy.serve()
	first := issuer.signInAsSubject(t, deploy.publicAddress, "retried", "first", operators)
	setup.Kill()
	deploy.makeChecksDue()
	var asked atomic.Int32
	lost, release := make(chan struct{}), make(chan struct{})
	later := issuer.grants("retried-renewal", issuer.claimsFor("retried", "", []string{}))
	issuer.on("refresh-first", func(writer http.ResponseWriter, request *http.Request) {
		if asked.Add(1) > 1 {
			later(writer, request)
			return
		}
		close(lost)
		<-release
		answerWith(http.StatusBadGateway, []byte("no answer from the provider"))(writer, request)
	})
	base, _ := deploy.serve()
	awaitHeld(t, "the renewal", lost)
	second := issuer.signInAsSubject(t, base, "retried", "second", operators)
	wantOperator(t, "after the sign-in in between", true, []string{base}, first, second)
	close(release)
	waitFor(t, "the renewal to be asked again", func() bool { return asked.Load() >= 2 })
	deploy.awaitPassOver()
	wantOperator(t, "after the later answer", false, []string{base}, first, second)
	if check := deploy.checkOf("retried"); check != "ok" {
		t.Fatalf("after the later answer the check says %q, want ok", check)
	}
}

// A renewal and a sign-in that overlap and disagree keep the last status, tell
// the operator it is unconfirmed, and leave the next clear answer to settle it.
func TestARenewalOverlappingADisagreeingSignInLeavesStatusUnconfirmed(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	first := issuer.signInAsSubject(t, deploy.publicAddress, "overlapped", "first", []string{})
	setup.Kill()
	deploy.makeChecksDue()
	renewal := issuer.hold("refresh-first")
	base, process := deploy.serve()
	awaitHeld(t, "the renewal", renewal.arrived)
	second := issuer.signInAsSubject(t, base, "overlapped", "second", operators)
	recheck := issuer.hold("refresh-second")
	// Both sign-ins are left due, so no other check may start before the replica ends.
	resume := deploy.endPassAndHoldChecks(func() {
		renewal.answer(issuer.grants("renewed", issuer.claimsFor("overlapped", "", []string{})))
	})

	wantOperator(t, "while the two answers disagree", true, []string{base}, first, second)
	wantCheck(t, deploy, "while the two answers disagree", "overlapped", unconfirmedWords)
	if got := deploy.unconfirmedOrDueGrants(); got != 2 {
		t.Fatalf("%d of the account's 2 sign-ins are due and unconfirmed, want both", got)
	}
	process.Kill()
	resume()
	base, _ = deploy.serve()
	awaitHeld(t, "the next check", recheck.arrived)
	recheck.answer(issuer.grants("settled", issuer.claimsFor("overlapped", "", []string{})))
	deploy.awaitPassOver()
	wantOperator(t, "after the next clear answer", false, []string{base}, first, second)
	if check := deploy.checkOf("overlapped"); check != "ok" || deploy.unconfirmedOrDueGrants() != 0 {
		t.Fatalf("after the next clear answer the check says %q with %d sign-ins unconfirmed, want ok and none",
			check, deploy.unconfirmedOrDueGrants())
	}
}

// Two sign-ins that overlap and disagree keep the last status. Until a clear
// answer, nothing confirms it: not an older renewal that agrees with it, not a
// device made meanwhile, and not a check that fails.
func TestNothingButAClearAnswerSettlesADisagreement(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	first := issuer.signInAsSubject(t, deploy.publicAddress, "disputed", "first", operators)
	setup.Kill()
	deploy.makeChecksDue()
	renewal := issuer.hold("refresh-first")
	base, process := deploy.serve()
	awaitHeld(t, "the renewal", renewal.arrived)

	// slow begins first and ends last, around quick.
	slow := beginAt(t, base)
	slowAtProvider := issuer.hold("slow")
	slowBack := slow.returning(base, "slow")
	awaitHeld(t, "the slow sign-in at the provider", slowAtProvider.arrived)
	quick := beginAt(t, base)
	issuer.on("quick", issuer.grants("quick", issuer.claimsFor("disputed", quick.nonce, operators)))
	quickReturn := quick.returnWith(t, base, "quick")
	slowAtProvider.answer(issuer.grants("slow", issuer.claimsFor("disputed", slow.nonce, []string{})))
	slowReturn := awaitAnswer(t, "the slow sign-in", slowBack)
	quickDevice := quick.createdBy(t, quickReturn)
	slowDevice := slow.createdBy(t, slowReturn)
	wantOperator(t, "after two overlapping sign-ins that disagree", true, []string{base}, first, quickDevice, slowDevice)
	wantCheck(t, deploy, "for a device made during the disagreement", "disputed", unconfirmedWords)

	// Every sign-in is left due, so no other check may start before the replica ends.
	resume := deploy.endPassAndHoldChecks(func() {
		renewal.answer(issuer.grants("renewed", issuer.claimsFor("disputed", "", operators)))
	})
	wantCheck(t, deploy, "after an older renewal that agrees", "disputed", unconfirmedWords)
	if got := deploy.unconfirmedOrDueGrants(); got != 3 {
		t.Fatalf("%d of the account's 3 sign-ins are due and unconfirmed, want all", got)
	}

	failed := issuer.hold("refresh-slow")
	process.Kill()
	resume()
	base, process = deploy.serve()
	awaitHeld(t, "the check that fails", failed.arrived)
	failed.answer(answerWith(http.StatusTooManyRequests, []byte(`{"error":"temporarily_unavailable"}`)))
	deploy.awaitPassOver()
	wantCheck(t, deploy, "after a check that fails", "disputed", unconfirmedWords)
	wantOperator(t, "after a check that fails", true, []string{base}, first)

	clearAnswer := issuer.hold("refresh-slow")
	base, _ = deploy.restartDue(process, deploy.serve)
	awaitHeld(t, "the next check", clearAnswer.arrived)
	clearAnswer.answer(issuer.grants("settled", issuer.claimsFor("disputed", "", []string{})))
	deploy.awaitPassOver()
	wantOperator(t, "after the next clear answer", false, []string{base}, first, quickDevice, slowDevice)
	if check := deploy.checkOf("disputed"); check != "ok" {
		t.Fatalf("after the next clear answer the check says %q, want ok", check)
	}
}

// A renewal that learned its answer wholly before two sign-ins disagreed, and
// applies after them, confirms nothing, though it agrees with the status kept.
func TestAWhollyOlderRenewalDoesNotSettleADisagreement(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	first := issuer.signInAsSubject(t, deploy.publicAddress, "outdated", "first", operators)
	setup.Kill()
	deploy.makeChecksDue()
	renewal := issuer.hold("refresh-first")
	base, proxy := deploy.servePublicThroughProxy()
	awaitHeld(t, "the renewal", renewal.arrived)
	applying, release := holdAccountApply(t, proxy)
	renewal.answer(issuer.grants("renewed", issuer.claimsFor("outdated", "", operators)))
	awaitHeld(t, "the renewal to be about to apply what it learned", applying)

	slow := beginAt(t, base)
	slowAtProvider := issuer.hold("slow")
	slowBack := slow.returning(base, "slow")
	awaitHeld(t, "the slow sign-in at the provider", slowAtProvider.arrived)
	quick := beginAt(t, base)
	issuer.on("quick", issuer.grants("quick", issuer.claimsFor("outdated", quick.nonce, operators)))
	codeOf(t, quick.returnWith(t, base, "quick"))
	slowAtProvider.answer(issuer.grants("slow", issuer.claimsFor("outdated", slow.nonce, []string{})))
	codeOf(t, awaitAnswer(t, "the slow sign-in", slowBack))
	deploy.endPassAndHoldChecks(release) // The sign-in is left due.

	wantOperator(t, "after the older renewal applied", true, []string{base}, first)
	wantCheck(t, deploy, "after the older renewal applied", "outdated", unconfirmedWords)
	if got := deploy.unconfirmedOrDueGrants(); got != 1 {
		t.Fatalf("%d of the account's 1 sign-in is due and unconfirmed, want it", got)
	}
}

// What a renewal learns is kept for the account even when its last device signs
// out while it applies, and a sign-in still on its way to a device gets it.
func TestARenewalAppliesWhenOnlyAPendingSignInIsLeft(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	first := issuer.signInAsSubject(t, deploy.publicAddress, "leaving", "first", operators)
	// Returned before the renewal begins, so that what the renewal learns is
	// strictly newer. Its code lives a minute: nothing below waits that long.
	pending := beginAt(t, deploy.publicAddress)
	issuer.on("pending", issuer.grants("pending", issuer.claimsFor("leaving", pending.nonce, operators)))
	back := pending.returnWith(t, deploy.publicAddress, "pending")
	codeOf(t, back)
	setup.Kill()
	deploy.makeChecksDue()
	renewal := issuer.hold("refresh-first")
	base, proxy := deploy.servePublicThroughProxy()
	awaitHeld(t, "the renewal", renewal.arrived)
	applying, release := holdAccountApply(t, proxy)
	renewal.answer(issuer.grants("renewed", issuer.claimsFor("leaving", "", []string{})))
	awaitHeld(t, "the renewal to be about to apply what it learned", applying)
	if got := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(first), nil); got.status != http.StatusNoContent {
		t.Fatalf("the last device's sign-out: status %d: %s", got.status, got.body)
	}
	release()
	deploy.awaitPassOver()
	late := pending.createdBy(t, back)
	wantOperator(t, "the device made after the renewal", false, []string{base}, late)
}

// unconfirmable is one way a renewal can't confirm operator status.
type unconfirmable struct {
	name     string
	userinfo bool // Whether the provider's discovery names a userinfo endpoint.
	// answer is the renewal's token answer, named name.
	answer func(t *testing.T, issuer *scriptedIssuer, subject, name string) []byte
	// info answers userinfo, for a provider that names the endpoint.
	info func(writer http.ResponseWriter)
}

func idTokenWith(mutate func(claims map[string]any)) func(*testing.T, *scriptedIssuer, string, string) []byte {
	return func(t *testing.T, issuer *scriptedIssuer, subject, name string) []byte {
		claims := issuer.claimsFor(subject, "", nil)
		delete(claims, "groups")
		mutate(claims)
		return issuer.tokenBody(name, signedToken(t, issuer.key, claims))
	}
}

func noIDToken(_ *testing.T, issuer *scriptedIssuer, _, name string) []byte {
	return issuer.tokenBody(name, "")
}

const providerWords = "PROVIDER-OWN-WORDS"

func userinfoFails(writer http.ResponseWriter) {
	http.Error(writer, providerWords, http.StatusInternalServerError)
}

// While the provider can't confirm operator status, the last status stays, the
// operator is told it is unconfirmed, the rotated token is kept, the check is
// tried again within minutes, and the next clear answer settles it with nothing
// for the operator to do.
func TestStatusThatCantBeConfirmedStaysAndIsReportedUntilAClearAnswer(t *testing.T) {
	t.Parallel()
	groupless := func(map[string]any) {}
	rows := []unconfirmable{
		{name: "userinfo fails", userinfo: true, answer: idTokenWith(groupless), info: userinfoFails},
		{name: "userinfo names another person", userinfo: true, answer: idTokenWith(groupless),
			info: func(writer http.ResponseWriter) {
				writeJSON(writer, map[string]any{"sub": "someone-else-entirely", "groups": []string{}})
			}},
		{name: "no ID token and userinfo fails", userinfo: true, answer: noIDToken, info: userinfoFails},
		{name: "the renewed ID token does not verify",
			answer: func(t *testing.T, issuer *scriptedIssuer, subject, name string) []byte {
				otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
				if err != nil {
					t.Fatal(err)
				}
				return issuer.tokenBody(name, signedToken(t, otherKey, issuer.claimsFor(subject, "", []string{})))
			}},
		{name: "the renewed ID token names another person",
			answer: idTokenWith(func(claims map[string]any) { claims["sub"], claims["groups"] = "someone-else-entirely", []string{} })},
		{name: "no groups claim and no userinfo endpoint", answer: idTokenWith(groupless)},
		{name: "no ID token and no userinfo endpoint", answer: noIDToken},
	}
	for index, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			issuer := newScriptedIssuer(t)
			if row.userinfo {
				issuer.script(func() {
					issuer.userinfo = func(writer http.ResponseWriter, _ *http.Request) { row.info(writer) }
				})
			}
			checkUnconfirmedStatus(t, issuer, row, "unconfirmed-subject-"+string(rune('a'+index)))
		})
	}
}

func checkUnconfirmedStatus(t *testing.T, issuer *scriptedIssuer, row unconfirmable, subject string) {
	t.Helper()
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	begun := beginAt(t, deploy.publicAddress)
	claims := issuer.claimsFor(subject, begun.nonce, operators)
	claims["name"], claims["email"] = "Private Name Marker", "private-address-marker@example.test"
	issuer.on("first", issuer.grants("first", claims))
	credential := begun.createdBy(t, begun.returnWith(t, deploy.publicAddress, "first"))
	account := deploy.accountOf(subject)["id"]

	issuer.on("refresh-first", answerWith(http.StatusOK, row.answer(t, issuer, subject, "second")))
	base, process := deploy.restartDue(setup, deploy.serve)
	deploy.renewals(issuer, 0, 1)
	wantOperator(t, "while unconfirmed", true, []string{base}, credential)
	wantCheck(t, deploy, "while unconfirmed", subject, unconfirmedWords)
	if deploy.count("select count(*)::text from provider_grants where check_at between now() + interval '3 minutes' and now() + interval '6 minutes'") != 1 {
		t.Fatalf("an unconfirmed status is not checked again in about five minutes: due at %s",
			deploy.row("select check_at::text from provider_grants"))
	}
	if !loggedWarning(process, account) {
		t.Fatalf("no warning names the account %s:\n%s", account, process.Out().String())
	}
	wantUnlogged(t, process, subject, "Private Name Marker", "private-address-marker", providerWords, "someone-else-entirely", "refresh-first", "refresh-second", "access-first", "access-second")

	// A second failure to confirm keeps the time the first one began. The stored
	// time is moved back, so that a new one would show.
	servertest.RunSQL(t, deploy.db.Name, "update provider_grants set failing_since = failing_since - interval '1 hour'")
	since := deploy.checkOf(subject)
	issuer.on("refresh-second", answerWith(http.StatusOK, row.answer(t, issuer, subject, "third")))
	base, process = deploy.restartDue(process, deploy.serve)
	deploy.renewals(issuer, 1, 1)
	if got := deploy.checkOf(subject); got != since {
		t.Fatalf("after a second failure to confirm the list says %q, want still %q", got, since)
	}

	issuer.on("refresh-third", issuer.grants("fourth", issuer.claimsFor(subject, "", []string{})))
	base, _ = deploy.restartDue(process, deploy.serve)
	deploy.renewals(issuer, 2, 1)
	wantOperator(t, "after a clear answer", false, []string{base}, credential)
	if got := deploy.checkOf(subject); got != "ok" {
		t.Fatalf("after a clear answer the list says %q, want ok; the provider was shown %v", got, issuer.presentedRefreshTokens())
	}
}

// loggedWarning is whether a warning in the server's log names the account.
func loggedWarning(process apiServer, account string) bool {
	return slices.ContainsFunc(strings.Split(process.Out().String(), "\n"), func(line string) bool {
		return strings.Contains(line, account) && strings.Contains(line, `"level":"WARN"`)
	})
}

// With no operator group there is no status for a renewal to confirm.
func TestWithNoOperatorGroupARenewalNeedsNoGroups(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	for index, line := range deploy.lines {
		if strings.HasPrefix(line, "identity.operatorGroup") {
			deploy.lines = servertest.WithLine(deploy.lines, index, "identity.operators = nobody-in-particular")
		}
	}
	deploy.config = servertest.ConfigFile(t, deploy.lines)
	_, setup := deploy.serve()
	issuer.signInAsSubject(t, deploy.publicAddress, "plain-viewer", "first", nil)
	issuer.on("refresh-first", answerWith(http.StatusOK, issuer.tokenBody("second", "")))
	deploy.restartDue(setup, deploy.serve)
	deploy.renewals(issuer, 0, 1)
	if got := deploy.checkOf("plain-viewer"); got != "ok" {
		t.Fatalf("with no operator group a renewal without groups left the check %q, want ok", got)
	}
}

// A renewal the provider throttles is reported as failing, keeping the time the
// trouble began, and warns the operator of the account.
func TestAThrottledRenewalIsReportedAsFailingAndKeepsItsStartTime(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	credential := issuer.signInAsSubject(t, deploy.publicAddress, "throttled", "first", operators)
	account := deploy.accountOf("throttled")["id"]
	issuer.on("refresh-first", answerWith(http.StatusOK, issuer.tokenBody("second", "")))
	_, process := deploy.restartDue(setup, deploy.serve)
	deploy.renewals(issuer, 0, 1)
	wantCheck(t, deploy, "while the status can't be confirmed", "throttled", unconfirmedWords)

	servertest.RunSQL(t, deploy.db.Name, "update provider_grants set failing_since = failing_since - interval '1 hour'")
	since := strings.Fields(deploy.checkOf("throttled"))[2]
	issuer.on("refresh-second", answerWith(http.StatusTooManyRequests, []byte("slow down")))
	base, process := deploy.restartDue(process, deploy.serve)
	// A throttled answer carries no verdict, so the same token is sent again for up
	// to a minute before the check gives up.
	deploy.renewals(issuer, 1, 1)
	if got := wantCheck(t, deploy, "after a throttled renewal", "throttled", failingWords); got != "failing since "+since {
		t.Fatalf("after a throttled renewal the list says %q, want the time the trouble began, %s", got, since)
	}
	if deploy.count("select count(*)::text from provider_grants where check_at between now() + interval '3 minutes' and now() + interval '6 minutes'") != 1 {
		t.Fatalf("a throttled renewal is not tried again in about five minutes")
	}
	if !loggedWarning(process, account) {
		t.Fatalf("no warning names the account %s:\n%s", account, process.Out().String())
	}
	wantOperator(t, "after a throttled renewal", true, []string{base}, credential)
}

// A brief database outage during a renewal does not hold back the retry, which
// the provider only takes for a minute. The new token is kept once the database
// answers, and what that retry learned is not taken as confirmed.
func TestARetryDuringADatabaseOutageStillAsksAndLeavesStatusUnconfirmed(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	deploy.answerGrace = 10 * time.Second
	_, setup := deploy.serve()
	credential := issuer.signInAsSubject(t, deploy.publicAddress, "outage", "first", operators)
	setup.Kill()
	deploy.makeChecksDue()
	var asked atomic.Int32
	firstAsked, secondAsked := make(chan struct{}), make(chan struct{})
	firstAnswer, secondAnswer := make(chan struct{}), make(chan struct{})
	retried := issuer.grants("second", issuer.claimsFor("outage", "", []string{}))
	issuer.on("refresh-first", func(writer http.ResponseWriter, request *http.Request) {
		switch asked.Add(1) {
		case 1:
			close(firstAsked)
			<-firstAnswer
			answerWith(http.StatusBadGateway, []byte("no answer from the provider"))(writer, request)
		case 2:
			close(secondAsked)
			<-secondAnswer
			retried(writer, request)
		default:
			retried(writer, request)
		}
	})
	base, proxy := deploy.servePublicThroughProxy()
	awaitHeld(t, "the renewal", firstAsked)
	proxy.Away()
	t.Cleanup(proxy.Back)
	close(firstAnswer)
	awaitHeld(t, "the renewal to be asked again with the database away", secondAsked)
	refusedBefore := proxy.Refused()
	close(secondAnswer)
	waitFor(t, "the renewal answer to meet the database away", func() bool { return proxy.Refused() > refusedBefore })
	proxy.Back()
	waitFor(t, "the renewal to be recorded", deploy.checksSettled)
	wantOperator(t, "after a retry during an outage", true, []string{base}, credential)
	wantCheck(t, deploy, "after a retry during an outage", "outage", unconfirmedWords)

	// The next periodic check presents the token the retry was given.
	issuer.on("refresh-second", issuer.grants("third", issuer.claimsFor("outage", "", []string{})))
	deploy.makeChecksDue()
	waitFor(t, "the next check to settle the status", func() bool { return deploy.checkOf("outage") == "ok" })
	wantOperator(t, "after the next clear answer, with the rotated token", false, []string{base}, credential)
}

// A check overdue by more than five minutes with nothing failing is reported as
// delayed; one overdue for less is not.
func TestAnOverdueAccountCheckIsReportedAsDelayed(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, process := deploy.serve()
	issuer.signInAsSubject(t, deploy.publicAddress, "overdue", "first", operators)
	process.Kill() // So that nothing checks it meanwhile.

	servertest.RunSQL(t, deploy.db.Name, "update provider_grants set check_at = now() - interval '4 minutes'")
	if got := deploy.checkOf("overdue"); got != "ok" {
		t.Fatalf("a check four minutes overdue is listed as %q, want ok", got)
	}
	servertest.RunSQL(t, deploy.db.Name, "update provider_grants set check_at = now() - interval '6 minutes'")
	check := wantCheck(t, deploy, "a check six minutes overdue", "overdue", delayedWords)
	since, err := time.Parse(time.RFC3339, delayedWords.FindStringSubmatch(check)[1])
	if err != nil || time.Since(since) < 0 || time.Since(since) > 20*time.Minute {
		t.Fatalf("delayed since %v (error %v), want when the check fell behind", since, err)
	}
	servertest.RunSQL(t, deploy.db.Name, "update provider_grants set failing_since = now() - interval '1 hour'")
	wantCheck(t, deploy, "an overdue check that failed", "overdue", failingWords)
}

// A periodic check that runs longer than its interval says that account checks
// are delayed, and how many accounts were due. The check is held past the real
// interval of a minute by locking the rows it must write.
func TestACheckThatOutrunsItsIntervalSaysChecksAreDelayed(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	deploy.checkInterval = 500 * time.Millisecond
	_, setup := deploy.serve()
	for _, tag := range []string{"one", "two", "three"} {
		issuer.signInAsSubject(t, deploy.publicAddress, "slow-"+tag, tag, operators)
		issuer.on("refresh-"+tag, issuer.grants(tag+"-renewed", issuer.claimsFor("slow-"+tag, "", operators)))
	}
	setup.Kill()
	deploy.makeChecksDue()
	holder := servertest.Connect(t, deploy.db.Name)
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	lock, err := holder.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Exec(context.Background(), "select 1 from provider_grants for update"); err != nil {
		t.Fatal(err)
	}
	_, process := deploy.serve()
	waitFor(t, "the three renewals", func() bool { return issuer.refreshes() >= 3 })
	// Hold the lock longer than the configured 500 ms interval so the finished pass reports delayed checks.
	time.Sleep(700 * time.Millisecond)
	if err := lock.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	deploy.awaitPassOver()
	servertest.WaitUntil(t, "the log to say account checks are delayed", func() bool {
		return strings.Contains(process.Out().String(), "Account checks are delayed")
	})
	for _, line := range strings.Split(process.Out().String(), "\n") {
		if !strings.Contains(line, "Account checks are delayed") {
			continue
		}
		fields := map[string]any{}
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("the line is not a JSON log line: %q", line)
		}
		delete(fields, "time")
		rest, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`\b3\b`).Match(rest) {
			t.Fatalf("the line does not say 3 accounts were due: %s", line)
		}
	}
}

// Against PocketID, a periodic check that takes an operator's status away asks
// for nothing but the token: no userinfo, and PocketID redirects none of the
// server's requests, at sign-in or at the check.
func TestAPocketIDDemotionNeedsNoUserinfoAndNoRedirect(t *testing.T) {
	deploy := newDeployment(t)
	_, setup := deploy.serve()
	subject := deploy.operator("viewer-op")
	credential, _ := signIn(t, deploy.publicAddress, deploy.provider.Person(subject))
	wantOperator(t, "after the operator signs in", true, []string{deploy.publicAddress}, credential)
	proxy := deploy.provider.Proxy()
	userinfo := mustPath(t, deploy.provider.Discovery(t)["userinfo_endpoint"].(string))
	deploy.leave(deploy.operators, subject)
	before := len(proxy.Requests())
	base, _ := deploy.restartDue(setup, deploy.serve)
	waitFor(t, "the periodic check to reach PocketID", func() bool { return proxy.RefreshCount() >= 1 && deploy.checksSettled() })
	deploy.awaitPassOver()
	wantOperator(t, "after the demotion's check", false, []string{base}, credential)
	if got := deploy.checkOf(subject); got != "ok" {
		t.Fatalf("after the demotion's check the list says %q, want ok", got)
	}
	for _, request := range proxy.Requests()[before:] {
		if request.Path == userinfo {
			t.Fatalf("the check asked PocketID's userinfo")
		}
	}
	if got := proxy.Redirects(); got != 0 {
		t.Fatalf("PocketID redirected %d of the server's requests, want none", got)
	}
}

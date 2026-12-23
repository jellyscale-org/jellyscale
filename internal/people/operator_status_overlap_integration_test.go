//go:build integration

package people_test

import (
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A sign-in that learned its answer wholly before a newer sign-in did, and
// applies it after, changes nothing: not who is an operator, nor the name.
func TestASignInLearnedEarlierNeverReplacesANewerSignIn(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	// A periodic check takes account rows too: none may be what is held below.
	deploy.holdPeriodicChecks()
	base, proxy := deploy.servePublicThroughProxy()

	older := beginAt(t, base)
	atProvider := issuer.hold("older")
	olderBack := older.returning(base, "older")
	awaitHeld(t, "the older sign-in at the provider", atProvider.arrived)
	applying, release := holdAccountApply(t, proxy)
	claims := issuer.claimsFor("signed-twice", older.nonce, operators)
	claims["name"] = "Earlier Name"
	atProvider.answer(issuer.grants("older", claims))
	awaitHeld(t, "the older sign-in to be about to apply what it learned", applying)

	newer := beginAt(t, base)
	claims = issuer.claimsFor("signed-twice", newer.nonce, []string{})
	claims["name"] = "Later Name"
	issuer.on("newer", issuer.grants("newer", claims))
	newerDevice := newer.createdBy(t, newer.returnWith(t, base, "newer"))
	wantOperator(t, "after the newer sign-in", false, []string{base}, newerDevice)
	release()
	olderDevice := older.createdBy(t, awaitAnswer(t, "the older sign-in", olderBack))

	other, _ := deploy.replica()
	wantOperator(t, "after the older sign-in applied", false, []string{base, other}, newerDevice, olderDevice)
	if listed := deploy.accountOf("signed-twice"); listed["name"] != "Later Name" || listed["check"] != "ok" {
		t.Fatalf("after the older sign-in applied the name is %q and the check %q, want Later Name and ok",
			listed["name"], listed["check"])
	}
}

// A sign-in that learned its answer wholly before a renewal did, and applies it
// after, does not replace what the renewal learned.
func TestASignInLearnedEarlierNeverReplacesANewerRenewal(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	first := issuer.signInAsSubject(t, deploy.publicAddress, "renewed-since", "first", operators)
	setup.Kill()
	// A replica ready to renew the moment it is let: what holds the sign-in's
	// apply has only seconds. It keeps the right to check, so the replica that
	// takes the sign-in runs no check whose statements could be held instead.
	_, renewNow := deploy.serveWithChecksHeld(servertest.Serve)
	base, proxy := deploy.servePublicThroughProxy()

	older := beginAt(t, base)
	atProvider := issuer.hold("older")
	olderBack := older.returning(base, "older")
	awaitHeld(t, "the older sign-in at the provider", atProvider.arrived)
	applying, release := holdAccountApply(t, proxy)
	atProvider.answer(issuer.grants("older", issuer.claimsFor("renewed-since", older.nonce, operators)))
	awaitHeld(t, "the older sign-in to be about to apply what it learned", applying)

	deploy.makeChecksDue()
	issuer.on("refresh-first", issuer.grants("renewed", issuer.claimsFor("renewed-since", "", []string{})))
	renewNow()
	waitFor(t, "the newer renewal to be applied", deploy.checksSettled)
	wantOperator(t, "after the newer renewal", false, []string{base}, first)
	release()
	olderDevice := older.createdBy(t, awaitAnswer(t, "the older sign-in", olderBack))

	wantOperator(t, "after the older sign-in applied", false, []string{base}, first, olderDevice)
	if got := deploy.checkOf("renewed-since"); got != "ok" {
		t.Fatalf("after the older sign-in applied the check says %q, want ok", got)
	}
}

// wantConfirmed fails unless the operator is told nothing is unconfirmed, no
// sign-in is marked so, and every device is an operator's.
func wantConfirmed(t *testing.T, deploy *deployment, subject, base string, credentials ...string) {
	t.Helper()
	wantOperator(t, "after answers that agree", true, []string{base}, credentials...)
	marked := deploy.count("select count(*)::text from provider_grants where failing_since is not null")
	if check := deploy.checkOf(subject); check != "ok" || marked != 0 {
		t.Fatalf("after answers that agree the check says %q with %d sign-ins unconfirmed, want ok and none", check, marked)
	}
}

// Overlapping answers with the same groups agree, whatever order the provider
// gives them in and however often it repeats one: nothing is unconfirmed.
func TestOverlappingSignInsThatAgreeStayConfirmed(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	slow := beginAt(t, base)
	atProvider := issuer.hold("slow")
	slowBack := slow.returning(base, "slow")
	awaitHeld(t, "the slow sign-in at the provider", atProvider.arrived)
	quick := beginAt(t, base)
	issuer.on("quick", issuer.grants("quick", issuer.claimsFor("agreeing", quick.nonce, []string{"operators", "viewers"})))
	quickReturn := quick.returnWith(t, base, "quick")
	atProvider.answer(issuer.grants("slow", issuer.claimsFor("agreeing", slow.nonce, []string{"viewers", "operators", "viewers"})))
	slowReturn := awaitAnswer(t, "the slow sign-in", slowBack)
	quickDevice := quick.createdBy(t, quickReturn)
	slowDevice := slow.createdBy(t, slowReturn)
	wantConfirmed(t, deploy, "agreeing", base, quickDevice, slowDevice)
}

// A renewal that overlaps a sign-in and agrees with it is confirmed.
func TestARenewalOverlappingAnAgreeingSignInStaysConfirmed(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	_, setup := deploy.serve()
	first := issuer.signInAsSubject(t, deploy.publicAddress, "agreed", "first", []string{"operators", "viewers"})
	setup.Kill()
	deploy.makeChecksDue()
	renewal := issuer.hold("refresh-first")
	base, _ := deploy.serve()
	awaitHeld(t, "the renewal", renewal.arrived)
	second := issuer.signInAsSubject(t, base, "agreed", "second", []string{"viewers", "operators"})
	renewal.answer(issuer.grants("renewed", issuer.claimsFor("agreed", "", []string{"operators", "viewers", "operators"})))
	deploy.awaitPassOver()
	wantConfirmed(t, deploy, "agreed", base, first, second)
	if due := deploy.count("select count(*)::text from provider_grants where check_at <= now()"); due != 0 {
		t.Fatalf("after a renewal that agrees, %d sign-ins are still due, want none", due)
	}
}

// A sign-in begun after a disagreement is a clear answer: it settles the status
// for every device, with nothing left unconfirmed.
func TestAClearSignInSettlesADisagreement(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	// So that only the sign-in can settle anything.
	deploy.holdPeriodicChecks()
	first := issuer.signInAsSubject(t, base, "settled-by-sign-in", "first", operators)

	slow := beginAt(t, base)
	atProvider := issuer.hold("slow")
	slowBack := slow.returning(base, "slow")
	awaitHeld(t, "the slow sign-in at the provider", atProvider.arrived)
	quick := beginAt(t, base)
	issuer.on("quick", issuer.grants("quick", issuer.claimsFor("settled-by-sign-in", quick.nonce, operators)))
	quickReturn := quick.returnWith(t, base, "quick")
	atProvider.answer(issuer.grants("slow", issuer.claimsFor("settled-by-sign-in", slow.nonce, []string{})))
	slowReturn := awaitAnswer(t, "the slow sign-in", slowBack)
	quickDevice := quick.createdBy(t, quickReturn)
	slowDevice := slow.createdBy(t, slowReturn)
	wantCheck(t, deploy, "while the sign-ins disagree", "settled-by-sign-in", unconfirmedWords)
	wantOperator(t, "while the sign-ins disagree", true, []string{base}, first, quickDevice, slowDevice)

	clearDevice := issuer.signInAsSubject(t, base, "settled-by-sign-in", "clear", []string{})
	wantOperator(t, "after a clear sign-in", false, []string{base}, first, quickDevice, slowDevice, clearDevice)
	marked := deploy.count("select count(*)::text from provider_grants where failing_since is not null")
	if check := deploy.checkOf("settled-by-sign-in"); check != "ok" || marked != 0 {
		t.Fatalf("after a clear sign-in the check says %q with %d sign-ins unconfirmed, want ok and none", check, marked)
	}
}

// A fresh sign-in overlapping a background renewal still stores its account
// name and email updates (or clears the name when the claim is gone), without
// renaming any profile and while keeping the overlap's operator-status verdict.
func TestASignInOverlappingARenewalKeepsTheUpdatedAccountName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		groups      []string // nil deletes the groups claim so the sign-in has unknown groups.
		nextName    string   // Empty omits the name claim.
		nextEmail   string
		wantGiven   bool
		unconfirmed bool
		wantOp      bool
	}{
		{
			name:      "changed name with agreeing groups",
			groups:    operators,
			nextName:  "Updated Name",
			nextEmail: "updated@example.test",
			wantGiven: true,
			wantOp:    true,
		},
		{
			name:        "removed name with disagreeing groups",
			groups:      []string{},
			nextName:    "",
			nextEmail:   "updated@example.test",
			wantGiven:   false,
			unconfirmed: true,
			wantOp:      true,
		},
		{
			name:        "changed name with unknown groups",
			groups:      nil,
			nextName:    "Updated Name",
			nextEmail:   "updated@example.test",
			wantGiven:   true,
			unconfirmed: true,
			wantOp:      true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const subject = "name-overlap"
			issuer := newScriptedIssuer(t)
			deploy := newFakeDeployment(t, issuer.fakeProvider)
			setupBase, setup := deploy.serve()

			initial := beginAt(t, setupBase)
			initialClaims := issuer.claimsFor(subject, initial.nonce, operators)
			initialClaims["name"] = "Initial Name"
			initialClaims["email"] = "initial@example.test"
			issuer.on("first", issuer.grants("first", initialClaims))
			first := initial.createdBy(t, initial.returnWith(t, setupBase, "first"))
			if got, given := accountNameAt(t, setupBase, first); got != "Initial Name" || !given {
				t.Fatalf("after initial sign-in: account name is %q (given: %t), want Initial Name", got, given)
			}
			setup.Kill()

			_, renewNow := deploy.serveWithChecksHeld(servertest.Serve)
			base, _ := deploy.serve()
			overlap := beginAt(t, base)
			atProvider := issuer.hold("overlap")
			overlapBack := overlap.returning(base, "overlap")
			awaitHeld(t, "the overlapping sign-in at the provider", atProvider.arrived)

			// Complete a renewal while the sign-in is in flight so its interval
			// overlaps the renewal's committed groups interval.
			deploy.makeChecksDue()
			issuer.on("refresh-first", issuer.grants("renewed", issuer.claimsFor(subject, "", operators)))
			renewNow()
			waitFor(t, "the overlapping renewal to settle", deploy.checksSettled)
			beforeEnd := deploy.row("select groups_end_order::text from accounts where subject = '" + subject + "'")

			claims := issuer.claimsFor(subject, overlap.nonce, tc.groups)
			if tc.groups == nil {
				delete(claims, "groups")
			}
			if tc.nextName != "" {
				claims["name"] = tc.nextName
			}
			claims["email"] = tc.nextEmail
			atProvider.answer(issuer.grants("overlap", claims))
			second := overlap.createdBy(t, awaitAnswer(t, "the overlapping sign-in", overlapBack))

			for label, credential := range map[string]string{"the earlier device": first, "the new device": second} {
				got, given := accountNameAt(t, base, credential)
				if got != tc.nextName || given != tc.wantGiven {
					t.Errorf("%s: account name is %q (given: %t), want %q (given: %t)", label, got, given, tc.nextName, tc.wantGiven)
				}
			}
			listed := deploy.accountOf(subject)
			if listed["name"] != tc.nextName {
				t.Errorf("stored account name is %q, want %q", listed["name"], tc.nextName)
			}
			if listed["email"] != tc.nextEmail {
				t.Errorf("stored account email is %q, want %q", listed["email"], tc.nextEmail)
			}
			if tc.groups == nil {
				if afterEnd := deploy.row("select groups_end_order::text from accounts where subject = '" + subject + "'"); afterEnd != beforeEnd {
					t.Errorf("unknown-groups overlap moved groups_end_order from %s to %s; want unchanged", beforeEnd, afterEnd)
				}
			}
			wantProfileNames(t, "profiles after overlapping sign-in", listProfilesAt(t, base, first), "Initial Name")
			wantOperator(t, "after overlapping sign-in", tc.wantOp, []string{base}, first, second)
			if tc.unconfirmed {
				wantCheck(t, deploy, "after overlapping sign-in", subject, unconfirmedWords)
			} else if check := deploy.checkOf(subject); check != "ok" {
				t.Errorf("check says %q, want ok", check)
			}
		})
	}
}

//go:build integration

package people_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// promiseChanged is promise with the provider's token answer changed by change:
// a refresh token left out, a permission unticked.
func (web *webServer) promiseChanged(asked authorizeRequest, subject, providerCode string, change func(answer map[string]any)) {
	web.t.Helper()
	claims := web.issuer.claimsFor(subject, asked.nonce, nil)
	claims["auth_time"] = time.Now().Unix()
	answer := map[string]any{}
	if err := json.Unmarshal(web.issuer.tokenBody(providerCode, signedToken(web.t, web.issuer.key, claims)), &answer); err != nil {
		web.t.Fatal(err)
	}
	change(answer)
	body, err := json.Marshal(answer)
	if err != nil {
		web.t.Fatal(err)
	}
	web.issuer.on(providerCode, answerWith(http.StatusOK, body))
}

// A web return the account or the provider's answer refuses goes back to the
// return address with the reason and its action in the fragment, ends the pending
// sign-in, and keeps no code, no sign-in and, where the person was never let in,
// no account.
func TestAWebReturnTheAccountOrTheProviderRefusesGoesBackWithItsReason(t *testing.T) {
	web := newWebServer(t)
	rows := []struct {
		name    string
		prepare func(subject string)
		change  func(answer map[string]any)
		reason  string
		action  string
		account bool // The person has an account afterwards.
	}{
		{"an account turned off", func(subject string) {
			web.signIn(web.browser(), subject, "")
			if out, code := web.deploy.operate("account", "off", "--account", web.deploy.accountOf(subject)["id"]); code != 0 {
				t.Fatalf("account off exited %d:\n%s", code, out)
			}
		}, func(map[string]any) {}, "account-off", "ask-operator", true},
		{"a provider that gives no refresh token", func(string) {}, func(answer map[string]any) { delete(answer, "refresh_token") },
			"provider-cannot-renew", "ask-operator", false},
		{"a person who unticked the groups permission", func(string) {}, func(answer map[string]any) { answer["scope"] = "openid profile email offline_access" },
			"permission-left-out", "sign-in", false},
	}
	for _, row := range rows {
		subject := "refused-" + web.newTag()
		row.prepare(subject)
		tab := web.browser().tab()
		_, asked := tab.start("/titles/5")
		tag := web.newTag()
		web.promiseChanged(asked, subject, tag, row.change)
		codes := web.deploy.count("select count(*)::text from sign_in_codes")
		devices := web.anyDevices()
		back := tab.providerReturn(asked, tag)
		wantInFragment(t, row.name, back, web.base+"/titles/5", tab.state, row.reason, row.action)
		wantUncached(t, row.name, back)
		wantEnded(t, row.name, back.cookie(loopbackPendingCookie), loopbackPendingCookie, false)
		if got := web.deploy.count("select count(*)::text from sign_in_codes"); got != codes || web.anyDevices() != devices {
			t.Fatalf("%s: the refusal left a code or a sign-in: %d codes (was %d), %d devices (was %d)", row.name, got, codes, web.anyDevices(), devices)
		}
		if row.account != web.deploy.hasAccount(subject) {
			t.Fatalf("%s: the person has an account is %t, want %t", row.name, !row.account, row.account)
		}
		if row.reason == "account-off" {
			// Turning the account on signs the ended web sign-in in again no more than it did a phone's.
			if out, code := web.deploy.operate("account", "on", "--account", web.deploy.accountOf(subject)["id"]); code != 0 {
				t.Fatalf("account on exited %d:\n%s", code, out)
			}
			if web.webDevices() != 0 {
				t.Fatalf("turning the account on brought back %d web sign-ins", web.webDevices())
			}
		}
	}
}

// A person the provider removes loses their web sign-in at the next periodic
// check, with nothing done in jellyscale: the check renews the grant of an
// account whose only device is a browser, and a removal ends the browser's
// sign-in as it ends a phone's.
func TestAPersonRemovedAtTheProviderLosesTheirWebSignInAtTheNextCheck(t *testing.T) {
	web := newWebServer(t)
	rows := []struct {
		name  string
		phone bool // The account has a phone too, signed in first so that the browser's grant is the newest.
		error string
	}{
		{"the provider refuses the person", true, "access_denied"},
		{"the provider no longer accepts the only grant", false, "invalid_grant"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			web := web.at(t)
			subject := "removed-" + web.newTag()
			var phone string
			if row.phone {
				phone = web.phone(subject)
			}
			tab, _ := web.signIn(web.browser(), subject, "")
			refresh := "refresh-" + web.lastTag()
			web.issuer.on(refresh, answerWith(http.StatusBadRequest, []byte(`{"error":"`+row.error+`"}`)))
			asked := web.issuer.tokenRequests("refresh_token", refresh)
			web.deploy.makeChecksDue()
			waitFor(t, "the browser's sign-in to end", func() bool { return tab.me().status == http.StatusUnauthorized })
			if got := web.issuer.tokenRequests("refresh_token", refresh); got <= asked {
				t.Fatalf("the provider was not asked about the browser's grant")
			}
			wantNotSignedIn(t, "the browser after the provider removed the person", tab.me())
			if row.phone {
				wantNotSignedIn(t, "the phone after the provider removed the person", webReply{reply: me(t, web.base, phone)})
			}
		})
	}
}

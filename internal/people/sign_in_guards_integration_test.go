//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// When a phone sign-in arrives for a host other than publicAddress, signIn
// redirects to publicAddress once with redirected=1. A request that already
// carries redirected=1 (in any letter case) is served where it arrived so a
// reverse proxy rewriting Host cannot loop the browser.
func TestPhoneSignInRedirectsToPublicAddressOnceAndDoesNotLoop(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	deploy.publicAddress = "https://films.example.test"
	deploy.lines = servertest.WithSetting(t, deploy.lines, "publicAddress", deploy.publicAddress)
	deploy.config = servertest.ConfigFile(t, deploy.lines)
	base, _ := deploy.serve()

	phone := newPhone(t, base)
	params := "app=android-mobile&challenge=" + phone.challenge() + "&state=" + phone.appState

	first, body := rawGet(t, base+"/api/v1/sign-in?"+params, "", "rewritten.internal")
	if first.StatusCode != http.StatusFound {
		t.Fatalf("first request from another host: status %d, want 302: %s", first.StatusCode, body)
	}
	firstLoc := first.Header.Get("Location")
	if !strings.HasPrefix(firstLoc, deploy.publicAddress+"/api/v1/sign-in?") {
		t.Fatalf("first request redirected to %q, want %s/api/v1/sign-in?...", firstLoc, deploy.publicAddress)
	}
	firstQuery, err := url.Parse(firstLoc)
	if err != nil {
		t.Fatal(err)
	}
	if firstQuery.Query().Get("redirected") != "1" || firstQuery.Query().Get("app") != "android-mobile" ||
		firstQuery.Query().Get("challenge") != phone.challenge() || firstQuery.Query().Get("state") != phone.appState {
		t.Fatalf("first redirect query %v lacks app/challenge/state/redirected=1", firstQuery.Query())
	}
	if len(first.Cookies()) != 0 {
		t.Fatalf("first redirect to publicAddress set %d cookies, want none", len(first.Cookies()))
	}

	for name, flag := range map[string]string{
		"lowercase redirected=1": "redirected=1",
		"uppercase REDIRECTED=1": "REDIRECTED=1",
	} {
		second, secondBody := rawGet(t, base+"/api/v1/sign-in?"+params+"&"+flag, "", "rewritten.internal")
		if second.StatusCode != http.StatusFound {
			t.Fatalf("%s: status %d, want 302: %s", name, second.StatusCode, secondBody)
		}
		secondLoc := second.Header.Get("Location")
		if !strings.HasPrefix(secondLoc, issuer.URL+"/authorize?") {
			t.Fatalf("%s: redirected to %q, want provider authorize URL %s/authorize?...", name, secondLoc, issuer.URL)
		}
		if len(second.Cookies()) != 1 || second.Cookies()[0].Name != phonePendingCookie || !second.Cookies()[0].Secure {
			t.Fatalf("%s: cookies %v, want one secure %s cookie", name, second.Cookies(), phonePendingCookie)
		}
	}
}

// Signing in a sixth device for the same account keeps only the five newest
// provider grants while all six devices continue to work, and removal at the
// provider still ends every device of the account.
func TestASixthSignInKeepsFiveGrantsWhileAllSixDevicesWorkAndRemovalEndsAll(t *testing.T) {
	web := newWebServer(t)
	subject := "six-device-viewer"

	var phones []string
	var browsers []*webTab
	for range 3 {
		phones = append(phones, web.phone(subject))
	}
	for index := range 2 {
		tab, _ := web.signIn(web.browser(), subject, fmt.Sprintf("Browser %d", index+1))
		browsers = append(browsers, tab)
	}
	accountID := web.deploy.accountOf(subject)["id"]
	grantsOf := func() int {
		return web.deploy.count("select count(*)::text from provider_grants where account_id = '" + accountID + "'")
	}
	if got := grantsOf(); got != 5 {
		t.Fatalf("after 5 sign-ins: %d provider grants stored, want 5", got)
	}

	sixthTab, _ := web.signIn(web.browser(), subject, "Browser 3")
	browsers = append(browsers, sixthTab)
	newestRefresh := "refresh-" + web.lastTag()

	if got := grantsOf(); got != 5 {
		t.Fatalf("after 6th sign-in: %d provider grants stored, want cap of 5", got)
	}
	for index, credential := range phones {
		if got := me(t, web.base, credential); got.status != http.StatusOK {
			t.Fatalf("phone %d after 6th sign-in: status %d, want 200: %s", index+1, got.status, got.body)
		}
	}
	for index, tab := range browsers {
		if got := tab.me(); got.status != http.StatusOK {
			t.Fatalf("browser %d after 6th sign-in: status %d, want 200: %s", index+1, got.status, got.body)
		}
	}
	if listed := deviceList(t, web.base, phones[0]); len(listed) != 6 {
		t.Fatalf("device list has %d devices, want all 6", len(listed))
	}

	// Removal at the provider on the newest grant still ends all six devices.
	web.issuer.on(newestRefresh, answerWith(http.StatusBadRequest, []byte(`{"error":"access_denied"}`)))
	web.deploy.makeChecksDue()
	waitFor(t, "the sixth device to end after provider removal", func() bool {
		return sixthTab.me().status == http.StatusUnauthorized
	})
	for index, credential := range phones {
		wantNotSignedIn(t, fmt.Sprintf("phone %d after removal", index+1), webReply{reply: me(t, web.base, credential)})
	}
	for index, tab := range browsers {
		wantNotSignedIn(t, fmt.Sprintf("browser %d after removal", index+1), tab.me())
	}
	if got := grantsOf(); got != 0 {
		t.Fatalf("after removal: %d provider grants remain, want 0", got)
	}
}

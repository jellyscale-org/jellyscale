//go:build integration

package people_test

import (
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// signInWithClaims signs a phone in through the fake provider with these claims
// added to its ID token, and returns the device's credential.
func signInWithClaims(t *testing.T, provider *fakeProvider, base, subject, tag string, extra map[string]any) string {
	t.Helper()
	ph := newPhone(t, base)
	start := ph.open()
	if start.status != http.StatusFound {
		t.Fatalf("starting a sign-in for %s: status %d, want a redirect to the provider: %s", subject, start.status, start.body)
	}
	claims := idClaims(provider.URL, subject, queryParam(t, start.location, "nonce"), time.Now().Add(5*time.Minute))
	maps.Copy(claims, extra)
	provider.queue(tag, claims, provider.key)
	back := send(t, ph.browser, http.MethodGet,
		base+"/api/v1/sign-in/return?code=fake-code&state="+queryParam(t, start.location, "state"), nil, nil)
	created := ph.exchange(queryParam(t, back.location, "code"))
	if created.status != http.StatusCreated {
		t.Fatalf("the device request for %s: status %d, want 201: %s", subject, created.status, created.body)
	}
	return stringField(t, created.object(t), "credential")
}

// signInWithName signs subject in at the browser with this name in the provider's
// ID token, and returns the tab that holds the sign-in's page key.
func (web *webServer) signInWithName(visitor *webBrowser, subject, name string) *webTab {
	web.t.Helper()
	tab := visitor.tab()
	_, asked := tab.start("/")
	tag := web.newTag()
	claims := web.issuer.claimsFor(subject, asked.nonce, nil)
	claims["auth_time"] = time.Now().Unix()
	claims["name"] = name
	web.issuer.on(tag, web.issuer.grants(tag, claims))
	back := tab.providerReturn(asked, tag)
	if back.status != http.StatusFound {
		web.t.Fatalf("the return to a web sign-in: status %d, want a redirect with a code: %s", back.status, back.body)
	}
	if done := tab.finish(fragmentOf(web.t, back.location).Get("code"), ""); done.status != http.StatusCreated {
		web.t.Fatalf("finishing a web sign-in: status %d, want 201: %s", done.status, done.body)
	}
	return tab
}

// accountNameIn is the display name an answer from me gives, and whether it gave one.
func accountNameIn(t *testing.T, answer reply) (string, bool) {
	t.Helper()
	if answer.status != http.StatusOK {
		t.Fatalf("me: status %d, want 200: %s", answer.status, answer.body)
	}
	value, given := answer.object(t)["accountName"]
	if !given {
		return "", false
	}
	name, isText := value.(string)
	if !isText {
		t.Fatalf("me gives the account name %v, which is not text: %s", value, answer.body)
	}
	return name, true
}

func accountNameAt(t *testing.T, base, credential string) (string, bool) {
	t.Helper()
	return accountNameIn(t, me(t, base, credential))
}

// The account's name is what the provider's name claim says, cleaned as every
// account text is and cut at 128 characters. A person the provider gave no usable
// name has none, and the answer then leaves the field out rather than send an
// empty one.
func TestMeGivesTheNameTheProviderGaveTheAccount(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	rows := []struct {
		label string
		claim any    // nil leaves the claim out.
		want  string // Empty: the field is left out.
	}{
		{"an ordinary name", "Ada Example", "Ada Example"},
		{"a name in another script", "أحمد العلي ကြွေး", "أحمد العلي ကြွေး"},
		{"a name with breaks and direction marks", "  Al\u202eice\u2028Evil\tand\u2029more\u0085\u200b ", "Alice Evil and more"},
		{"a name with tags and mongolian vowel separator", "A\u180eB\U000E0001C\U000E0068\U000E0069D\U0001F3F4\U000E0068\U000E007FE", "ABCD\U0001F3F4E"},
		{"a name with a valid subdivision flag", "Ada \U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F", "Ada \U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F"},
		{"a subdivision flag cut mid-tag", strings.Repeat("a", 125) + "\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F", strings.Repeat("a", 125) + "\U0001F3F4"},
		{"a name past the limit", strings.Repeat("က", 200), strings.Repeat("က", 128)},
		{"a cut that leaves a space at its end", strings.Repeat("a", 127) + " b", strings.Repeat("a", 127)},
		{"no claim", nil, ""},
		{"an empty claim", "", ""},
		{"spaces only", " \t\u00a0 ", ""},
		{"nothing that shows", "\u200c\u200d\u202e\u200b", ""},
		{"a claim that is a list", []string{"Ada"}, ""},
		{"a claim that is a number", 7, ""},
	}
	for index, row := range rows {
		extra := map[string]any{}
		if row.claim != nil {
			extra["name"] = row.claim
		}
		subject := fmt.Sprintf("named-%d", index)
		got, given := accountNameAt(t, base, signInWithClaims(t, provider, base, subject, subject, extra))
		if got != row.want || given != (row.want != "") {
			t.Errorf("%s: the account's name is %q (given: %t), want %q (given: %t)", row.label, got, given, row.want, row.want != "")
		}
	}
}

// An operator who names another claim has the account's name read from it, and
// the claim read before is no longer the account's name. The name also gives the
// account's first person its name, as it always has.
func TestTheOperatorsNameClaimHoldsTheAccountsName(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	deploy.lines = append(deploy.lines, "identity.nameClaim = preferred_username")
	deploy.config = servertest.ConfigFile(t, deploy.lines)
	base, _ := deploy.serve()

	both := signInWithClaims(t, provider, base, "both", "both", map[string]any{"name": "Ada Example", "preferred_username": "ada"})
	if got, given := accountNameAt(t, base, both); got != "ada" || !given {
		t.Errorf("a person with both claims: the account's name is %q (given: %t), want ada", got, given)
	}
	wantProfileNames(t, "the first person", listProfilesAt(t, base, both), "ada")
	onlyName := signInWithClaims(t, provider, base, "only-name", "only-name", map[string]any{"name": "Ada Example"})
	if got, given := accountNameAt(t, base, onlyName); given {
		t.Errorf("a person with only the name claim: the account's name is %q, want none", got)
	}
}

// The account's name follows the provider at each sign-in, as a device that was
// already signed in reads it, and no person's name changes with it. A provider
// that stops sending a name takes the account's away.
func TestTheAccountNameRefreshesAtTheNextSignIn(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()

	first := signInWithClaims(t, provider, base, "renamed", "renamed-1", map[string]any{"name": "Ada"})
	if got, given := accountNameAt(t, base, first); got != "Ada" || !given {
		t.Fatalf("after the first sign-in: the account's name is %q (given: %t), want Ada", got, given)
	}
	second := signInWithClaims(t, provider, base, "renamed", "renamed-2", map[string]any{"name": "Ada Example"})
	for label, credential := range map[string]string{"the earlier device": first, "the new device": second} {
		if got, given := accountNameAt(t, base, credential); got != "Ada Example" || !given {
			t.Errorf("after the second sign-in, as %s reads it: the account's name is %q (given: %t), want Ada Example", label, got, given)
		}
	}
	wantProfileNames(t, "the people after the name changed", listProfilesAt(t, base, first), "Ada")

	signInWithClaims(t, provider, base, "renamed", "renamed-3", nil)
	if got, given := accountNameAt(t, base, first); given {
		t.Errorf("after a sign-in with no name: the account's name is %q, want none", got)
	}
}

// A device reads only its own account's name: each of two accounts gets its own,
// an account with none gets none, and nothing a request adds names another account.
func TestADeviceReadsOnlyItsOwnAccountsName(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	ada := signInWithClaims(t, provider, base, "ada", "ada", map[string]any{"name": "Ada"})
	bob := signInWithClaims(t, provider, base, "bob", "bob", map[string]any{"name": "Bob"})
	nobody := signInWithClaims(t, provider, base, "nobody", "nobody", nil)

	for label, row := range map[string]struct {
		credential, want string
	}{"Ada's device": {ada, "Ada"}, "Bob's device": {bob, "Bob"}} {
		if got, given := accountNameAt(t, base, row.credential); got != row.want || !given {
			t.Errorf("%s: the account's name is %q (given: %t), want %s", label, got, given, row.want)
		}
	}
	if got, given := accountNameAt(t, base, nobody); given {
		t.Errorf("an account with no name: the account's name is %q, want none", got)
	}
	bobsID := deploy.accountOf("bob")["id"]
	probe := send(t, appClient, http.MethodGet, base+"/api/v1/me?accountId="+bobsID+"&account="+bobsID+"&subject=bob",
		map[string]string{"Authorization": "Bearer " + ada, "X-Account-Id": bobsID}, nil)
	if got, given := accountNameIn(t, probe); got != "Ada" || !given {
		t.Errorf("a request that names Bob's account: the account's name is %q (given: %t), want Ada's", got, given)
	}
}

// A browser reads its account's name as an app does, and either answer is kept
// out of every cache.
func TestABrowserAndAnAppReadTheirAccountsNameUncached(t *testing.T) {
	web := newWebServer(t)
	const name = "Sentinel Name"
	browser := web.signInWithName(web.browser(), "sentinel-web", name).me()
	if got, given := accountNameIn(t, browser.reply); got != name || !given {
		t.Errorf("a browser: the account's name is %q (given: %t), want %q", got, given, name)
	}
	wantUncached(t, "a browser's name", browser)

	phone := signInWithClaims(t, web.issuer.fakeProvider, web.base, "sentinel-phone", "sentinel-phone", map[string]any{"name": name})
	app := webSend(t, appClient, http.MethodGet, web.base+"/api/v1/me", http.Header{"Authorization": {"Bearer " + phone}}, nil)
	if got, given := accountNameIn(t, app.reply); got != name || !given {
		t.Errorf("an app: the account's name is %q (given: %t), want %q", got, given, name)
	}
	wantUncached(t, "an app's name", app)
}

// A request that is not signed in gets no name: not with no credential, with a
// wrong one, with a sign-in the device has ended, or with a browser's cookie that
// has no page key.
func TestARequestThatIsNotSignedInGetsNoAccountName(t *testing.T) {
	web := newWebServer(t)
	const name = "Sentinel Name"
	visitor := web.browser()
	web.signInWithName(visitor, "sentinel-web", name)
	phone := signInWithClaims(t, web.issuer.fakeProvider, web.base, "sentinel-phone", "sentinel-phone", map[string]any{"name": name})
	if out := deleteDevice(t, web.base, phone, stringField(t, ownDevice(t, web.base, phone), "id")); out.status != http.StatusNoContent {
		t.Fatalf("signing the device out: status %d, want 204: %s", out.status, out.body)
	}
	cookieOnly := visitor.sameOrigin(http.MethodGet, "")
	cookieOnly.Set("Cookie", loopbackSessionCookie+"="+visitor.holds(loopbackSessionCookie))
	refused := map[string]reply{
		"no credential":           send(t, appClient, http.MethodGet, web.base+"/api/v1/me", nil, nil),
		"a credential no one has": me(t, web.base, randomToken(t, 32)),
		"an ended sign-in":        me(t, web.base, phone),
		"a cookie with no key":    webSend(t, appClient, http.MethodGet, web.base+"/api/v1/me", cookieOnly, nil).reply,
	}
	for label, answer := range refused {
		wantRefusal(t, label, answer, http.StatusUnauthorized, "not-signed-in", "sign-in")
		if strings.Contains(string(answer.body), name) {
			t.Errorf("%s: the refusal %s holds the account's name", label, answer.body)
		}
	}
}

// What is kept is already clean, and what an edit by hand left is cleaned again as
// it is read, so a name that would change how a line reads or run past its limit
// never reaches an app.
func TestTheAccountNameIsCleanedWhereItIsKeptAndWhereItIsRead(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInWithClaims(t, provider, base, "cleaned", "cleaned", map[string]any{"name": "  Al\u202eice\u2028Evil\tand\u2029more\u0085\u200b "})
	if got := deploy.row("select name from accounts where subject = 'cleaned'"); got != "Alice Evil and more" {
		t.Errorf("the kept name is %q, want Alice Evil and more", got)
	}

	servertest.RunSQL(t, deploy.db.Name, "update accounts set name = $1 where subject = 'cleaned'", "A\u202eB\u2028C\u200bD "+strings.Repeat("က", 200))
	if got, given := accountNameAt(t, base, credential); got != "AB CD "+strings.Repeat("က", 122) || !given {
		t.Errorf("a kept name that needs cleaning is read as %q (given: %t), want it cleaned and cut at 128 characters", got, given)
	}
	// A cut that lands after a space leaves it at the end, which is trimmed again.
	servertest.RunSQL(t, deploy.db.Name, "update accounts set name = $1 where subject = 'cleaned'", strings.Repeat("a", 127)+" "+strings.Repeat("b", 50))
	if got, given := accountNameAt(t, base, credential); got != strings.Repeat("a", 127) || !given {
		t.Errorf("a kept name that is cut after a space is read as %q (given: %t), want no space at its end", got, given)
	}
	servertest.RunSQL(t, deploy.db.Name, "update accounts set name = $1 where subject = 'cleaned'", "\u200d \u202e")
	if got, given := accountNameAt(t, base, credential); given {
		t.Errorf("a kept name with nothing that shows is read as %q, want none", got)
	}
	// The sign-in write path itself trims trailing spaces left by the length cut.
	signInWithClaims(t, provider, base, "cut-stored", "cut-stored", map[string]any{"name": strings.Repeat("a", 127) + " bbb"})
	if got := deploy.row("select name from accounts where subject = 'cut-stored'"); got != strings.Repeat("a", 127) {
		t.Errorf("the stored name after a length cut is %q, want no space at its end", got)
	}
}

//go:build integration

package people_test

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

const endedPage = "This sign-in has ended. Go back to Octave and start again."

// rawGet is one request whose whole answer, headers included, the check reads.
func rawGet(t *testing.T, target, cookie, host string) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != "" {
		request.Header.Set("Cookie", cookie)
	}
	if host != "" {
		request.Host = host
	}
	response, err := appClient.Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(body)
}

// An answer that can't be matched to the browser's pending sign-in ends nothing:
// no redirect, no cookie touched, nothing sent to the provider, the plain words,
// and the operator told why. The real answer then still completes the sign-in.
func TestAnAnswerThatMatchesNoSignInEndsNothingAndSaysSo(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, process := deploy.serve()
	begun := beginAt(t, base)
	state := url.QueryEscape(begun.state)
	rows := []struct {
		name   string
		cookie string
		query  string
	}{
		{"no cookie", "", "code=real&state=" + state},
		{"a cookie that does not open", "jellyscale_sign_in=not-a-sealed-value", "code=real&state=" + state},
		{"another state", begun.cookie, "code=real&state=another-state"},
		{"another state with an error", begun.cookie, "error=access_denied&state=another-state"},
		{"no state", begun.cookie, "code=real"},
		{"state twice", begun.cookie, "code=real&state=" + state + "&state=" + state},
		{"state twice in another case", begun.cookie, "code=real&state=" + state + "&STATE=" + state},
		{"code twice", begun.cookie, "code=real&code=real&state=" + state},
		{"code twice in another case", begun.cookie, "code=real&Code=real&state=" + state},
		{"error twice", begun.cookie, "error=access_denied&error=access_denied&state=" + state},
		{"error twice in another case", begun.cookie, "error=access_denied&ERROR=access_denied&state=" + state},
	}
	for _, row := range rows {
		response, body := rawGet(t, base+"/api/v1/sign-in/return?"+row.query, row.cookie, "")
		if response.StatusCode != http.StatusBadRequest || strings.TrimSpace(body) != endedPage ||
			response.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Fatalf("%s: status %d, type %q, body %q; want 400 plain text saying %q",
				row.name, response.StatusCode, response.Header.Get("Content-Type"), body, endedPage)
		}
		if location, cookies := response.Header.Get("Location"), response.Header.Values("Set-Cookie"); location != "" || len(cookies) != 0 {
			t.Fatalf("%s: redirected to %q and set %q, want neither", row.name, location, cookies)
		}
	}
	if sent := issuer.exchanges(); sent != 0 {
		t.Fatalf("answers that match no sign-in sent the provider %d codes, want none", sent)
	}
	issuer.on("real", issuer.grants("real", issuer.claimsFor("matched-subject", begun.nonce, nil)))
	if credential := begun.createdBy(t, begun.returnWith(t, base, "real")); credential == "" {
		t.Fatal("the real answer made no credential")
	}
	awaitCounted(t, process,
		countedFailure("no pending sign-in matched the answer", "signInReturn"),
		countedFailure("the provider answer repeated a sign-in parameter", "signInReturn"),
		countedFailure("the provider answer's state did not match the pending sign-in", "signInReturn"))
	waitFor(t, "the refusals to be logged", func() bool {
		return strings.Contains(process.Out().String(), "with reason sign-in-ended in the last minute.")
	})
	wantUnlogged(t, process, begun.state, "another-state", "not-a-sealed-value")
}

// An answer that matches the pending sign-in ends it, whatever it says, and the
// cookie is cleared with the attributes it was set with.
func TestAMatchedAnswerClearsThePendingCookieAsItWasSet(t *testing.T) {
	issuer := newScriptedIssuer(t)
	for _, public := range []string{"https://films.example.test", ""} {
		deploy := newFakeDeployment(t, issuer.fakeProvider)
		if public != "" {
			deploy.publicAddress = public
			deploy.lines = servertest.WithSetting(t, deploy.lines, "publicAddress", public)
			deploy.config = servertest.ConfigFile(t, deploy.lines)
		}
		base, _ := deploy.serve()
		address, err := url.Parse(deploy.publicAddress)
		if err != nil {
			t.Fatal(err)
		}
		for _, answer := range []string{"success", "refusal", "expired"} {
			ph := newPhone(t, base)
			start, _ := rawGet(t, base+"/api/v1/sign-in?app=android-mobile&challenge="+ph.challenge()+"&state="+ph.appState, "", address.Host)
			authorize, err := url.Parse(start.Header.Get("Location"))
			if err != nil || len(start.Cookies()) != 1 {
				t.Fatalf("starting a sign-in: status %d, cookies %v, error %v", start.StatusCode, start.Cookies(), err)
			}
			pending := start.Cookies()[0]
			cookie := pending.Name + "=" + pending.Value
			query := url.Values{"state": {authorize.Query().Get("state")}}
			switch answer {
			case "success":
				code := "clear-" + address.Scheme
				issuer.on(code, issuer.grants(code, issuer.claimsFor("cookie-subject", authorize.Query().Get("nonce"), nil)))
				query.Set("code", code)
			case "refusal":
				query.Set("error", "access_denied")
			case "expired":
				query.Set("code", "too-late")
				sealed, found := strings.CutPrefix(cookie, pending.Name+"=")
				if !found {
					t.Fatal("no pending cookie")
				}
				cookie = pending.Name + "=" + deploy.expired(sealed)
			}
			back, body := rawGet(t, base+"/api/v1/sign-in/return?"+query.Encode(), cookie, "")
			if back.StatusCode != http.StatusFound || !strings.HasPrefix(back.Header.Get("Location"), returnAddress+"?") {
				t.Fatalf("%s: a matched answer: status %d: %s", answer, back.StatusCode, body)
			}
			cleared := back.Cookies()
			if len(cleared) != 1 {
				t.Fatalf("%s: a matched answer set %d cookies, want the pending one cleared", answer, len(cleared))
			}
			got := cleared[0]
			if got.Name != "jellyscale_sign_in" || got.Value != "" || got.MaxAge >= 0 || got.Path != "/api/v1/sign-in" ||
				!got.HttpOnly || got.SameSite != http.SameSiteLaxMode || got.Secure != (address.Scheme == "https") {
				t.Fatalf("%s at %s: the clearing cookie is %q", answer, deploy.publicAddress, back.Header.Get("Set-Cookie"))
			}
		}
	}
}

// signIn takes each of its parameters once, in any capitals: otherwise it is
// refused where it is, with no redirect and no cookie.
func TestSignInTakesEachParameterExactlyOnce(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	ph := newPhone(t, base)
	app, challenge, state := "app=android-mobile", "challenge="+ph.challenge(), "state="+ph.appState
	good := app + "&" + challenge + "&" + state
	rows := map[string]string{
		"no app":                      challenge + "&" + state,
		"no challenge":                app + "&" + state,
		"app twice":                   good + "&" + app,
		"app twice, capitals":         good + "&APP=android-mobile",
		"challenge twice":             good + "&" + challenge,
		"challenge twice, capitals":   good + "&Challenge=" + ph.challenge(),
		"state twice, capitals":       good + "&State=" + ph.appState,
		"redirected twice":            good + "&redirected=1&redirected=1",
		"redirected twice, capitals":  good + "&redirected=1&REDIRECTED=1",
		"app twice, a bad one second": good + "&app=bogus",
	}
	for name, query := range rows {
		response, body := rawGet(t, base+"/api/v1/sign-in?"+query, "", "")
		if response.StatusCode != http.StatusBadRequest || !strings.Contains(body, `"reason":"invalid-request"`) ||
			!strings.Contains(body, `"action":"update-app"`) {
			t.Errorf("%s: status %d, want 400 invalid-request: %s", name, response.StatusCode, body)
		}
		if response.Header.Get("Location") != "" || len(response.Cookies()) != 0 {
			t.Errorf("%s: redirected to %q with %d cookies, want neither", name, response.Header.Get("Location"), len(response.Cookies()))
		}
	}
	for _, query := range []string{good, good + "&redirected=1"} {
		if response, body := rawGet(t, base+"/api/v1/sign-in?"+query, "", ""); response.StatusCode != http.StatusFound {
			t.Errorf("one of each: status %d, want a redirect to the provider: %s", response.StatusCode, body)
		}
	}
}

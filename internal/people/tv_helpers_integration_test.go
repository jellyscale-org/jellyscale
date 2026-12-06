//go:build integration

package people_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	tvSignInsRoute  = "/api/v1/tv-sign-ins"
	tvApprovalRoute = "/api/v1/tv-approvals/"
	tvApp           = "android-tv"
)

// tvCodeShape is a code as a TV shows it: eight letters with no vowel, no I and
// no O, in two groups of four.
var tvCodeShape = regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`)

// tvClient is a TV app signing in: a verifier only it holds, and the code the
// server gave it.
type tvClient struct {
	t        *testing.T
	base     string
	verifier string
	code     string
}

func newTV(t *testing.T, base string) *tvClient {
	t.Helper()
	return &tvClient{t: t, base: base, verifier: randomToken(t, 32)}
}

func (tv *tvClient) challenge() string {
	sum := sha256.Sum256([]byte(tv.verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// jsonBody is a request body as an app sends it.
func jsonBody(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// appHeader is what a native app sends: its credential, if it has one, and JSON.
func appHeader(credential string) http.Header {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	if credential != "" {
		header.Set("Authorization", "Bearer "+credential)
	}
	return header
}

// startWith asks for a code with the header given, as the TV does.
func (tv *tvClient) startWith(header http.Header, name string) webReply {
	tv.t.Helper()
	body := map[string]any{"app": tvApp, "challenge": tv.challenge()}
	if name != "" {
		body["name"] = name
	}
	answer := webSend(tv.t, appClient, http.MethodPost, tv.base+tvSignInsRoute, header, jsonBody(tv.t, body))
	if answer.status == http.StatusCreated {
		tv.code, _ = answer.object(tv.t)["code"].(string)
	}
	return answer
}

// start asks for a code, which the server must give.
func (tv *tvClient) start(name string) webReply {
	tv.t.Helper()
	answer := tv.startWith(appHeader(""), name)
	if answer.status != http.StatusCreated || !tvCodeShape.MatchString(tv.code) {
		tv.t.Fatalf("a TV asking for a code: status %d, want 201 with a code: %s", answer.status, answer.body)
	}
	return answer
}

// finishWith asks whether the code is approved, with the verifier given.
func (tv *tvClient) finishWith(verifier string) webReply {
	tv.t.Helper()
	body := jsonBody(tv.t, map[string]any{"code": tv.code, "verifier": verifier})
	return webSend(tv.t, appClient, http.MethodPost, tv.base+tvSignInsRoute+"/finish", appHeader(""), body)
}

func (tv *tvClient) finish() webReply { return tv.finishWith(tv.verifier) }

// wantWaiting fails unless the TV is told to keep waiting.
func (tv *tvClient) wantWaiting(label string) {
	tv.t.Helper()
	answer := tv.finish()
	if answer.status != http.StatusAccepted {
		tv.t.Fatalf("%s: the TV's finish: status %d, want 202, still waiting: %s", label, answer.status, answer.body)
	}
}

// signedIn finishes an approved code and returns the TV's credential.
func (tv *tvClient) signedIn(label string) string {
	tv.t.Helper()
	answer := tv.finish()
	if answer.status != http.StatusCreated {
		tv.t.Fatalf("%s: the TV's finish after approval: status %d, want 201: %s", label, answer.status, answer.body)
	}
	return stringField(tv.t, answer.object(tv.t), "credential")
}

// findTV is a native app looking up a code before approving it.
func findTV(t *testing.T, base, credential, code string) webReply {
	t.Helper()
	return webSend(t, appClient, http.MethodGet, base+tvApprovalRoute+url.PathEscape(code), appHeader(credential), nil)
}

// approveTV is a native app approving a code. A phone sends no proof.
func approveTV(t *testing.T, base, credential, code string) webReply {
	t.Helper()
	return webSend(t, appClient, http.MethodPost, base+tvApprovalRoute+url.PathEscape(code), appHeader(credential), []byte(`{}`))
}

// approved has a phone of subject approve the TV's code, which must go through.
func (web *webServer) approvedByPhone(tv *tvClient, phone string) string {
	web.t.Helper()
	if found := findTV(web.t, web.base, phone, tv.code); found.status != http.StatusOK {
		web.t.Fatalf("a phone finding a waiting code: status %d, want 200: %s", found.status, found.body)
	}
	if done := approveTV(web.t, web.base, phone, tv.code); done.status != http.StatusNoContent {
		web.t.Fatalf("a phone approving a waiting code: status %d, want 204: %s", done.status, done.body)
	}
	return tv.signedIn("a TV a phone approved")
}

// findTV is Octave Web's page looking up a code.
func (tab *webTab) findTV(code string) webReply {
	tab.t.Helper()
	return tab.request(http.MethodGet, tvApprovalRoute+url.PathEscape(code))
}

// approveTV is Octave Web's page approving a code with a proof; an empty proof is left out.
func (tab *webTab) approveTV(code, proof string) webReply {
	tab.t.Helper()
	return tab.approveTVWith(tab.browser.client, tab.browser.sameOrigin(http.MethodPost, tab.key), code, proof)
}

func (tab *webTab) approveTVWith(client *http.Client, header http.Header, code, proof string) webReply {
	tab.t.Helper()
	body := map[string]any{}
	if proof != "" {
		body["proof"] = proof
	}
	header.Set("Content-Type", "application/json")
	return webSend(tab.t, client, http.MethodPost, tab.browser.base+tvApprovalRoute+url.PathEscape(code), header, jsonBody(tab.t, body))
}

// tvReturn is where the page asks to come back to after proving who the person is.
func tvReturn(code string) string { return "/tv?code=" + url.QueryEscape(code) }

// startProof starts the trip to the provider that proves who the person is for
// approving code, as the page does: a navigation to webSignIn with approve, the
// challenge of key, and a new state. It returns the state the page made and what
// the server asked the provider for.
func (tab *webTab) startProof(code, key string) (string, webReply) {
	tab.t.Helper()
	sum := sha256.Sum256([]byte(key))
	state := randomToken(tab.t, 32)
	query := url.Values{
		"approve":   {code},
		"challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"state":     {state},
		"return":    {tvReturn(code)},
	}.Encode()
	return state, tab.startWith(query, tab.navigation())
}

// proofReturn runs a proof's trip from its start to the browser back at the
// server, with the provider saying subject proved who they are at authTime.
func (web *webServer) proofReturn(tab *webTab, code, key, subject string, authTime time.Time) (string, webReply) {
	web.t.Helper()
	state, back, _ := web.proofTrip(tab, code, key, subject, authTime)
	return state, back
}

// proofTrip is proofReturn that also gives the pending sign-in the start left
// in the browser.
func (web *webServer) proofTrip(tab *webTab, code, key, subject string, authTime time.Time) (string, webReply, string) {
	web.t.Helper()
	state, start := tab.startProof(code, key)
	if start.status != http.StatusFound {
		web.t.Fatalf("starting a proof: status %d to %q, want a redirect to the provider: %s", start.status, start.location, start.body)
	}
	asked := parseAuthorize(web.t, start.location)
	if queryParam(web.t, asked.address, "prompt") != "login" || queryParam(web.t, asked.address, "max_age") != "0" {
		web.t.Fatalf("a proof's trip to the provider %s, want prompt=login and max_age=0: an open session alone must not be enough", asked.address)
	}
	tag := web.newTag()
	web.promise(asked, subject, tag, authTime)
	pending := tab.browser.holds(loopbackPendingCookie)
	return state, tab.providerReturn(asked, tag), pending
}

// prove runs a proof for code bound to the tab's own key, which must come back
// with one, and returns it.
func (web *webServer) prove(tab *webTab, code, subject string) string {
	web.t.Helper()
	return web.proveWithKey(tab, code, tab.key, subject)
}

func (web *webServer) proveWithKey(tab *webTab, code, key, subject string) string {
	web.t.Helper()
	state, back, pending := web.proofTrip(tab, code, key, subject, time.Now())
	wantRedirectTo(web.t, "a proof's return", back, web.base+tvReturn(code)+"#")
	wantProofPendingCookie(web.t, "a proof's return", back, pending)
	values := fragmentOf(web.t, back.location)
	if len(values) != 2 || values.Get("state") != state || !tokenText.MatchString(values.Get("proof")) {
		web.t.Fatalf("a proof's return %s, want only the page's state and a proof in the fragment", back.location)
	}
	return values.Get("proof")
}

// wantRetryAfter fails unless the answer says, in whole seconds, when to try again.
func wantRetryAfter(t *testing.T, label string, answer webReply) int {
	t.Helper()
	seconds, err := strconv.Atoi(answer.header.Get("Retry-After"))
	if err != nil || seconds <= 0 {
		t.Fatalf("%s: Retry-After %q, want a number of seconds", label, answer.header.Get("Retry-After"))
	}
	return seconds
}

// madeUpCode is a well-formed code no TV was given.
func madeUpCode(index int) string {
	const letters = "BCDFGHJKLMNPQRSTVWXZ"
	text := fmt.Sprintf("%08d", index)
	var code strings.Builder
	for position, digit := range text {
		if position == 4 {
			code.WriteByte('-')
		}
		code.WriteByte(letters[digit-'0'])
	}
	return code.String()
}

// tvDevices is how many sign-ins of the TV app the credential's person has.
func tvDevices(t *testing.T, base, credential string) int {
	t.Helper()
	count := 0
	for _, device := range deviceList(t, base, credential) {
		if device["app"] == tvApp {
			count++
		}
	}
	return count
}

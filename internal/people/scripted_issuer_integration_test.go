//go:build integration

package people_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// scriptedIssuer is the fake provider with each answer in the check's hands: it
// can hold a request until the check lets it go, answer by the code or refresh
// token presented, change the discovery document and serve userinfo. Only what
// PocketID can't be made to do is checked with it.
type scriptedIssuer struct {
	*fakeProvider
	server *httptest.Server

	scriptMu      sync.Mutex
	discoveries   int
	editDiscovery func(map[string]any)
	discoveryHold <-chan struct{}
	discoveryDown bool
	userinfo      http.HandlerFunc
	interceptors  map[string]http.HandlerFunc // By path, in place of the fake's own answer.
	scripts       map[string]tokenScript      // By the code or refresh token presented.
	presentedBy   []url.Values                // Every token request, in order.
	inFlight      int
	mostInFlight  int
}

// tokenScript answers one token request. It may block until the check lets it go.
type tokenScript func(writer http.ResponseWriter, request *http.Request)

func newScriptedIssuer(t *testing.T) *scriptedIssuer {
	t.Helper()
	issuer := newUnstartedIssuer(t)
	issuer.server.Start()
	issuer.fakeProvider.URL = issuer.server.URL
	return issuer
}

func newUnstartedIssuer(t *testing.T) *scriptedIssuer {
	t.Helper()
	issuer := &scriptedIssuer{
		fakeProvider: newFakeProvider(t),
		interceptors: map[string]http.HandlerFunc{},
		scripts:      map[string]tokenScript{},
	}
	issuer.server = httptest.NewUnstartedServer(issuer)
	t.Cleanup(issuer.server.Close)
	return issuer
}

// script runs change while no request is reading the script.
func (issuer *scriptedIssuer) script(change func()) {
	issuer.scriptMu.Lock()
	defer issuer.scriptMu.Unlock()
	change()
}

func (issuer *scriptedIssuer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	issuer.scriptMu.Lock()
	intercept, userinfo := issuer.interceptors[request.URL.Path], issuer.userinfo
	issuer.scriptMu.Unlock()
	if intercept != nil {
		intercept(writer, request)
		return
	}
	switch {
	case request.URL.Path == "/.well-known/openid-configuration":
		issuer.answerDiscovery(writer, request)
	case request.URL.Path == "/userinfo" && userinfo != nil:
		userinfo(writer, request)
	case request.URL.Path == "/token":
		issuer.answerScripted(writer, request)
	default:
		issuer.fakeProvider.ServeHTTP(writer, request)
	}
}

func (issuer *scriptedIssuer) answerDiscovery(writer http.ResponseWriter, request *http.Request) {
	issuer.scriptMu.Lock()
	issuer.discoveries++
	hold, down, edit := issuer.discoveryHold, issuer.discoveryDown, issuer.editDiscovery
	hasUserinfo := issuer.userinfo != nil
	issuer.scriptMu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-request.Context().Done():
			return
		}
	}
	if down {
		http.Error(writer, "the provider is not well", http.StatusInternalServerError)
		return
	}
	document := issuer.discovery()
	if hasUserinfo {
		document["userinfo_endpoint"] = issuer.URL + "/userinfo"
	}
	if edit != nil {
		edit(document)
	}
	writeJSON(writer, document)
}

func (issuer *scriptedIssuer) answerScripted(writer http.ResponseWriter, request *http.Request) {
	body, _ := io.ReadAll(request.Body)
	form, _ := url.ParseQuery(string(body))
	request.Body = io.NopCloser(bytes.NewReader(body))
	issuer.scriptMu.Lock()
	issuer.presentedBy = append(issuer.presentedBy, form)
	scripted := issuer.scripts[form.Get("code")+form.Get("refresh_token")]
	issuer.inFlight++
	issuer.mostInFlight = max(issuer.mostInFlight, issuer.inFlight)
	issuer.scriptMu.Unlock()
	defer issuer.script(func() { issuer.inFlight-- })
	if scripted == nil {
		issuer.fakeProvider.ServeHTTP(writer, request)
		return
	}
	scripted(writer, request)
}

// on has the token request that presents key, a code or a refresh token, answered by scripted.
func (issuer *scriptedIssuer) on(key string, scripted tokenScript) {
	issuer.script(func() { issuer.scripts[key] = scripted })
}

// tokenRequests is how many token requests presented a value with the prefix, in field.
func (issuer *scriptedIssuer) tokenRequests(field, prefix string) int {
	count := 0
	issuer.script(func() {
		for _, form := range issuer.presentedBy {
			if form.Has(field) && strings.HasPrefix(form.Get(field), prefix) {
				count++
			}
		}
	})
	return count
}

// exchanges is how many codes the server has asked the provider to redeem.
func (issuer *scriptedIssuer) exchanges() int { return issuer.tokenRequests("code", "") }

func (issuer *scriptedIssuer) discoveryRequests() (count int) {
	issuer.script(func() { count = issuer.discoveries })
	return count
}

// tokenBody is a right token answer named name, as queue builds it. A nil claims
// leaves the ID token out.
func (issuer *scriptedIssuer) tokenBody(name string, idToken string) []byte {
	answer := map[string]any{
		"access_token":  "access-" + name,
		"token_type":    "Bearer",
		"expires_in":    300,
		"refresh_token": "refresh-" + name,
		"scope":         "openid profile email offline_access groups",
	}
	if idToken != "" {
		answer["id_token"] = idToken
	}
	data, err := json.Marshal(answer)
	if err != nil {
		issuer.t.Error(err)
	}
	return data
}

// answerWith is a script that gives this status and body.
func answerWith(status int, body []byte) tokenScript {
	return func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		_, _ = writer.Write(body)
	}
}

// grants is a script that gives a right token answer named name, with these claims.
func (issuer *scriptedIssuer) grants(name string, claims map[string]any) tokenScript {
	return answerWith(http.StatusOK, issuer.tokenBody(name, signedToken(issuer.t, issuer.key, claims)))
}

// held is a token request the provider keeps until the check answers it.
type held struct {
	arrived <-chan struct{}
	answer  func(tokenScript)
}

// hold keeps the first token request that presents key until the check answers
// it. The server gives up on a provider request after ten seconds, so the check
// answers well before that.
func (issuer *scriptedIssuer) hold(key string) held {
	arrived, answer := make(chan struct{}), make(chan tokenScript, 1)
	var once sync.Once
	issuer.on(key, func(writer http.ResponseWriter, request *http.Request) {
		once.Do(func() { close(arrived) })
		select {
		case scripted := <-answer:
			scripted(writer, request)
		case <-request.Context().Done():
		}
	})
	return held{arrived: arrived, answer: func(scripted tokenScript) { answer <- scripted }}
}

// claimsFor are a subject's claims; a nil groups names none, as idClaims does.
func (issuer *scriptedIssuer) claimsFor(subject, nonce string, groups []string) map[string]any {
	claims := idClaims(issuer.URL, subject, nonce, time.Now().Add(5*time.Minute))
	if groups != nil {
		claims["groups"] = groups
	}
	return claims
}

// attempt is one sign-in begun and not yet returned.
type attempt struct {
	ph     *phone
	state  string
	nonce  string
	cookie string // The pending sign-in cookie, as a browser sends it.
}

// begin starts a sign-in at base. Unlike newPhone and open, it never stops the
// check, so that many may run at once.
func begin(ph *phone) (attempt, error) {
	target := ph.base + "/api/v1/sign-in?app=android-mobile&challenge=" + ph.challenge() + "&state=" + ph.appState
	response, err := ph.browser.Get(target)
	if err != nil {
		return attempt{}, err
	}
	defer response.Body.Close()
	authorize, err := url.Parse(response.Header.Get("Location"))
	if err != nil {
		return attempt{}, err
	}
	begun := attempt{ph: ph, state: authorize.Query().Get("state"), nonce: authorize.Query().Get("nonce")}
	for _, cookie := range response.Cookies() {
		begun.cookie = cookie.Name + "=" + cookie.Value
	}
	return begun, nil
}

func beginAt(t *testing.T, base string) attempt {
	t.Helper()
	begun, err := begin(newPhone(t, base))
	if err != nil || begun.state == "" || begun.nonce == "" || begun.cookie == "" {
		t.Fatalf("starting a sign-in: error %v, state %q, nonce %q, cookie %q", err, begun.state, begun.nonce, begun.cookie)
	}
	return begun
}

// returnQuery is the query of the provider's answer that carries code.
func (begun attempt) returnQuery(code string) string {
	return url.Values{"code": {code}, "state": {begun.state}}.Encode()
}

// returnWith sends the provider's answer with code to base, from the browser that
// holds the pending sign-in, whatever its cookie jar has since dropped.
func (begun attempt) returnWith(t *testing.T, base, code string) reply {
	t.Helper()
	return send(t, appClient, http.MethodGet, base+"/api/v1/sign-in/return?"+begun.returnQuery(code),
		map[string]string{"Cookie": begun.cookie}, nil)
}

// returning is returnWith in a goroutine.
func (begun attempt) returning(base, code string) <-chan inFlight {
	return startAnswer(http.MethodGet, base+"/api/v1/sign-in/return?"+begun.returnQuery(code),
		map[string]string{"Cookie": begun.cookie})
}

func awaitAnswer(t *testing.T, what string, answers <-chan inFlight) reply {
	t.Helper()
	select {
	case got := <-answers:
		if got.err != nil {
			t.Fatalf("%s: no answer: %v", what, got.err)
		}
		return got.answer
	case <-time.After(5 * time.Minute):
		t.Fatalf("%s: no answer within 5 minutes", what)
		return reply{}
	}
}

// codeOf is the one-time code a successful return carries.
func codeOf(t *testing.T, back reply) string {
	t.Helper()
	return queryParam(t, back.location, "code")
}

// createdBy exchanges a successful return's code for the device's credential.
func (begun attempt) createdBy(t *testing.T, back reply) string {
	t.Helper()
	created := begun.ph.exchange(codeOf(t, back))
	if created.status != http.StatusCreated {
		t.Fatalf("the device request: status %d, want 201: %s", created.status, created.body)
	}
	return stringField(t, created.object(t), "credential")
}

// signInAsSubject runs one whole sign-in of subject, whose ID token holds
// groups. The sign-in's refresh token is "refresh-" and tag.
func (issuer *scriptedIssuer) signInAsSubject(t *testing.T, base, subject, tag string, groups []string) string {
	t.Helper()
	begun := beginAt(t, base)
	issuer.on(tag, issuer.grants(tag, issuer.claimsFor(subject, begun.nonce, groups)))
	return begun.createdBy(t, begun.returnWith(t, base, tag))
}

func isOperatorAt(t *testing.T, base, credential string) bool {
	t.Helper()
	got := me(t, base, credential)
	if got.status != http.StatusOK {
		t.Fatalf("me: status %d, want 200: %s", got.status, got.body)
	}
	operator, ok := got.object(t)["isOperator"].(bool)
	if !ok {
		t.Fatalf("me holds no isOperator: %s", got.body)
	}
	return operator
}

// wantSentBack fails unless the browser was sent back to the app with the reason
// and action, and no code.
func wantSentBack(t *testing.T, label string, back reply, reason, action string) {
	t.Helper()
	if back.status != http.StatusFound || !strings.HasPrefix(back.location, returnAddress+"?") {
		t.Fatalf("%s: status %d to %q, want a redirect to the app with %s: %s", label, back.status, back.location, reason, back.body)
	}
	parsed, err := url.Parse(back.location)
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	query := parsed.Query()
	if query.Get("reason") != reason || query.Get("action") != action || query.Has("code") {
		t.Fatalf("%s: %s, want reason %s, action %s and no code", label, back.location, reason, action)
	}
}

// countedFailure matches the counted failure line of cause in operation, whatever its count.
func countedFailure(cause, operation string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta("Failed "+cause+" in "+operation+": ") + `[0-9]+ in the last minute\.`)
}

// awaitCounted waits for each counted line, which the server writes when the
// minute its first event opened has ended.
func awaitCounted(t *testing.T, process *servertest.Process, lines ...*regexp.Regexp) {
	t.Helper()
	for _, line := range lines {
		waitFor(t, "the log to hold "+line.String(), func() bool {
			return line.MatchString(process.Out().String())
		})
	}
}

// wantUnlogged fails if the server's log holds any of the values.
func wantUnlogged(t *testing.T, process *servertest.Process, values ...string) {
	t.Helper()
	out := process.Out().String()
	for _, value := range values {
		if strings.Contains(out, value) {
			t.Fatalf("the log holds %q, which it must never hold:\n%s", value, out)
		}
	}
}

// passRunning is whether any replica holds the right to check sign-ins now.
func (deploy *deployment) passRunning() bool {
	return deploy.count(`select count(*)::text from pg_locks where locktype = 'advisory' and granted
		and database = (select oid from pg_database where datname = current_database())`) > 0
}

// awaitPassOver waits for the end of a periodic check the check knows is
// running: what it learned is then applied and scheduled.
func (deploy *deployment) awaitPassOver() {
	deploy.t.Helper()
	waitFor(deploy.t, "the periodic check to end", func() bool { return !deploy.passRunning() })
}

// restartDue ends the replica, makes every grant due, and starts a replica whose
// first periodic check, at its start, renews them.
func (deploy *deployment) restartDue(old *servertest.Process, serve func() (string, *servertest.Process)) (string, *servertest.Process) {
	deploy.t.Helper()
	old.Kill()
	deploy.makeChecksDue()
	return serve()
}

// holdAccountApply keeps the replica's next statement that locks or changes an
// account row from reaching Postgres until release. It names no statement's
// whole text: any way of applying what the provider said takes the account's row.
func holdAccountApply(t *testing.T, proxy *testenv.DBProxy) (<-chan struct{}, func()) {
	t.Helper()
	arrived, until := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(until) })
	t.Cleanup(release)
	proxy.OnStatement(func(sent []byte) bool {
		lower := bytes.ToLower(sent)
		if !bytes.Contains(lower, []byte("accounts")) {
			return false
		}
		for _, words := range []string{"for update", "for no key update", "update accounts set", "insert into accounts"} {
			if bytes.Contains(lower, []byte(words)) {
				return true
			}
		}
		return false
	}, func() {
		close(arrived)
		<-until
	}, nil)
	return arrived, release
}

// published is the operation's declaration in the contract the server publishes.
func published(t *testing.T, base, path, method string) (map[string]any, map[string]any) {
	t.Helper()
	response, err := appClient.Get(base + "/api/v1/contract")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var document struct {
		Reasons map[string]any                       `json:"x-reasons"`
		Paths   map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.NewDecoder(response.Body).Decode(&document); err != nil {
		t.Fatalf("the published contract: %v", err)
	}
	return maps.Clone(document.Reasons), document.Paths[path][method]
}

// wantPublished fails unless the contract gives the reason this status and
// action, and lists it among the operation's refusals.
func wantPublished(t *testing.T, base, path, method, name string, status int, action string) {
	t.Helper()
	reasons, operation := published(t, base, path, method)
	reason, _ := reasons[name].(map[string]any)
	if reason["status"] != float64(status) || reason["action"] != action {
		t.Fatalf("the contract publishes %s as %v, want status %d and action %s", name, reason, status, action)
	}
	refusals, _ := operation["x-refusals"].([]any)
	for _, refusal := range refusals {
		if refusal == name {
			return
		}
	}
	t.Fatalf("the contract's %s %s refusals %v don't name %s", method, path, refusals, name)
}

// sleepBeforeMove gives a wrong build the time to do what it must not. No check
// passes or fails on it: a right build does nothing more however long it is.
func sleepBeforeMove() { time.Sleep(2 * time.Second) }

// eventually runs ok until it holds or ctx ends.
func eventually(ctx context.Context, ok func() bool) bool {
	for !ok() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
	return true
}

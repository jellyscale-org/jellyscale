//go:build integration

package people_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/pocketid"
	"jellyscale/internal/testenv/servertest"
)

// allScopes are the scopes the server asks for when an operator group is set.
var allScopes = []string{"openid", "profile", "email", "offline_access", "groups"}

// noGroups are the scopes a person keeps when they untick Groups on consent.
var noGroups = []string{"openid", "profile", "email", "offline_access"}

// deployment is one jellyscale installation for one check: its own database,
// its own PocketID, and the configuration an operator would write for them.
type deployment struct {
	t         *testing.T
	db        servertest.Database
	provider  *pocketid.Provider
	client    string // the client id at the provider
	secret    string
	env       []string
	lines     []string // the configuration, line by line; line 1 is listen
	config    string   // the configuration file
	viewers   string   // group id: who may sign in at the provider
	operators string   // group id: who is an operator
	members   map[string][]string
}

func newDeployment(t *testing.T) *deployment {
	t.Helper()
	db := servertest.NewDatabase(t)
	provider := pocketid.Start(t)
	deploy := &deployment{t: t, db: db, provider: provider, members: map[string][]string{}}
	deploy.viewers = provider.CreateGroup("viewers")
	deploy.operators = provider.CreateGroup("operators")
	listen := fmt.Sprintf("127.0.0.1:%d", servertest.ClosedPort(t))
	publicAddress := "http://" + listen
	clientID, secret := provider.CreateClient(publicAddress+"/api/v1/sign-in/return", deploy.viewers)
	deploy.client, deploy.secret = clientID, secret
	deploy.env = servertest.Env(db.Password,
		"JELLYSCALE_IDENTITY_CLIENT_SECRET="+secret,
		"JELLYSCALE_IDENTITY_SEAL_KEY="+randomToken(t, 32))
	deploy.lines = append(servertest.Settings(t, db, listen),
		"publicAddress = "+publicAddress,
		"identity.issuer = "+provider.Issuer,
		"identity.clientId = "+clientID,
		"identity.operatorGroup = operators")
	deploy.config = servertest.ConfigFile(t, deploy.lines)
	return deploy
}

// clientID is the server's client id at the provider.
func (deploy *deployment) clientID() string {
	return deploy.client
}

// join makes a person a member of a group at the provider.
func (deploy *deployment) join(group, person string) {
	deploy.members[group] = append(deploy.members[group], person)
	deploy.provider.SetGroupMembers(group, deploy.members[group]...)
}

// viewer makes a person the provider lets into jellyscale, and returns their id there.
func (deploy *deployment) viewer(name string) string {
	id := deploy.provider.CreateUser(name, name+"@example.test")
	deploy.join(deploy.viewers, id)
	return id
}

// operator makes a viewer who is also in the operators group.
func (deploy *deployment) operator(name string) string {
	id := deploy.viewer(name)
	deploy.join(deploy.operators, id)
	return id
}

// outsider makes a person the provider does not let into jellyscale.
func (deploy *deployment) outsider(name string) string {
	return deploy.provider.CreateUser(name, name+"@example.test")
}

// serve starts a replica of the server on the deployment's database, and returns its address.
func (deploy *deployment) serve() (string, *servertest.Process) {
	process, base := servertest.Serve(deploy.t, deploy.env, deploy.config)
	return base, process
}

// replica starts one more replica of the server on the same database, on its own port, and returns its address.
func (deploy *deployment) replica() (string, *servertest.Process) {
	listen := fmt.Sprintf("listen = 127.0.0.1:%d", servertest.ClosedPort(deploy.t))
	process, base := servertest.Serve(deploy.t, deploy.env, servertest.ConfigFile(deploy.t, servertest.WithLine(deploy.lines, 0, listen)))
	return base, process
}

// operate runs an operator's command against the deployment's configuration.
func (deploy *deployment) operate(args ...string) (string, int) {
	return servertest.Run(deploy.t, deploy.env, append(args, "--config", deploy.config)...)
}

// accountID is the id of the account the operator's list shows for a person's subject.
func (deploy *deployment) accountID(subject string) string {
	deploy.t.Helper()
	out, code := deploy.operate("account", "list")
	if code != 0 {
		deploy.t.Fatalf("account list exited %d:\n%s", code, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, subject) {
			return strings.Fields(line)[0]
		}
	}
	deploy.t.Fatalf("the operator's list has no account for the subject %s:\n%s", subject, out)
	return ""
}

// listedAccounts is the operator's list, as written.
func (deploy *deployment) listedAccounts() string {
	deploy.t.Helper()
	out, code := deploy.operate("account", "list")
	if code != 0 {
		deploy.t.Fatalf("account list exited %d:\n%s", code, out)
	}
	return out
}

// row reads one value from the deployment's database.
func (deploy *deployment) row(query string) string {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	var value string
	if err := conn.QueryRow(context.Background(), query).Scan(&value); err != nil {
		deploy.t.Fatalf("read %q: %v", query, err)
	}
	return value
}

// reply is what a server sent back.
type reply struct {
	status   int
	location string
	body     []byte
}

// object decodes a reply that must be a JSON object.
func (answer reply) object(t *testing.T) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(answer.body, &object); err != nil || object == nil {
		t.Fatalf("status %d: the answer is not a JSON object: %q", answer.status, answer.body)
	}
	return object
}

// noRedirect stops a client from following a redirect: the check reads each one.
func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// appClient is an app's connection to the server.
var appClient = &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirect}

// send makes one request. A server that does not answer within an app's wait fails the check.
func send(t *testing.T, client *http.Client, method, target string, header map[string]string, body any) reply {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: no answer: %v", method, target, err)
	}
	defer response.Body.Close()
	out, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the answer: %v", method, target, err)
	}
	return reply{status: response.StatusCode, location: response.Header.Get("Location"), body: out}
}

// browser is a person's browser at the server: it keeps the cookies a sign-in sets.
func browser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, CheckRedirect: noRedirect, Timeout: 30 * time.Second}
}

// phone is one phone's sign-in: the app's verifier, and the browser it opens.
type phone struct {
	t        *testing.T
	base     string
	verifier string
	browser  *http.Client
}

func newPhone(t *testing.T, base string) *phone {
	t.Helper()
	return &phone{t: t, base: base, verifier: randomToken(t, 32), browser: browser(t)}
}

// challenge is the PKCE challenge of the app's verifier.
func (ph *phone) challenge() string {
	sum := sha256.Sum256([]byte(ph.verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// open starts a sign-in in the browser, as the app does.
func (ph *phone) open() reply {
	target := ph.base + "/api/v1/sign-in?app=android-phone&challenge=" + ph.challenge()
	return send(ph.t, ph.browser, http.MethodGet, target, nil, nil)
}

// exchange posts a code with the app's verifier, as the app does after the return.
func (ph *phone) exchange(code string) reply {
	return send(ph.t, appClient, http.MethodPost, ph.base+"/api/v1/devices", nil,
		map[string]string{"code": code, "verifier": ph.verifier})
}

// signIn runs one phone's sign-in from the app to its credential: the person
// signs in at the provider and presses Allow, the browser returns to the
// server, and the app posts the code. It returns the credential, and where the
// provider sent the browser last.
func signIn(t *testing.T, base string, person *pocketid.Person) (string, pocketid.Landing) {
	t.Helper()
	ph := newPhone(t, base)
	start := ph.open()
	if start.status != http.StatusFound {
		t.Fatalf("starting the sign-in: status %d, want a redirect to the provider: %s", start.status, start.body)
	}
	landing := person.Authorize(t, start.location, allScopes)
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	code := queryParam(t, back.location, "code")
	created := ph.exchange(code)
	if created.status != http.StatusCreated {
		t.Fatalf("the app's device request: status %d, want 201: %s", created.status, created.body)
	}
	return stringField(t, created.object(t), "credential"), landing
}

// me asks the server who a credential belongs to.
func me(t *testing.T, base, credential string) reply {
	t.Helper()
	return send(t, appClient, http.MethodGet, base+"/api/v1/me", bearer(credential), nil)
}

func bearer(credential string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + credential}
}

func stringField(t *testing.T, object map[string]any, key string) string {
	t.Helper()
	value, ok := object[key].(string)
	if !ok {
		t.Fatalf("no string %q in the answer %v", key, object)
	}
	return value
}

// queryParam reads one parameter from an address the server or the provider sent the browser to.
func queryParam(t *testing.T, address, key string) string {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatalf("parse %q: %v", address, err)
	}
	value := parsed.Query().Get(key)
	if value == "" {
		t.Fatalf("no %q in the address %s", key, address)
	}
	return value
}

// randomToken is a random value of size bytes, base64url without padding.
func randomToken(t *testing.T, size int) string {
	t.Helper()
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

// runServer runs an operator's start, `api --config`, on a file of lines, with
// the database password and extra environment variables, and returns its output and exit status.
func runServer(t *testing.T, lines []string, extra ...string) (string, int) {
	t.Helper()
	env := servertest.Env("integration-database-password", extra...)
	return servertest.Run(t, env, "api", "--config", servertest.ConfigFile(t, lines))
}

// waitFor polls until ok holds. Only a hang ends it: a right build gets there in
// about a minute, a periodic check that runs once a minute, so ten minutes is the bound.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Minute)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 10 minutes", what)
		}
		time.Sleep(2 * time.Second)
	}
}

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
	"slices"
	"strconv"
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
	t             *testing.T
	db            servertest.Database
	provider      *pocketid.Provider
	client        string // the server's client id at the provider
	publicAddress string // where the browser reaches the server
	public        *servertest.Address
	secret        string // the server's client secret at the provider
	env           []string
	lines         []string // the configuration, line by line; line 1 is listen, on a port of the server's choosing
	config        string   // the configuration file
	viewers       string   // group id: who may sign in at the provider
	operators     string   // group id: who is an operator
	members       map[string][]string
}

// fastCheckEnv configures short periodic-check and retry timings so tests
// exercise the real renewal and backoff paths without sleeping wall-clock minutes.
func fastCheckEnv(base []string) []string {
	env := slices.Clone(base)
	return append(env,
		"JELLYSCALE_TEST_CHECK_EVERY=100ms",
		"JELLYSCALE_TEST_RETRY_PAUSE=50ms",
		"JELLYSCALE_TEST_RETRY_LIMIT=3",
		"JELLYSCALE_TEST_STORE_PAUSE=50ms",
		"JELLYSCALE_TEST_COUNT_WINDOW=200ms",
	)
}

func newDeployment(t *testing.T) *deployment {
	t.Helper()
	db := servertest.NewDatabase(t)
	provider := pocketid.Start(t)
	deploy := &deployment{t: t, db: db, provider: provider, members: map[string][]string{}}
	deploy.viewers = provider.CreateGroup("viewers")
	deploy.operators = provider.CreateGroup("operators")
	deploy.public = servertest.HoldPublicAddress(t)
	deploy.publicAddress = deploy.public.URL
	deploy.client, deploy.secret = provider.CreateClient(deploy.publicAddress+"/api/v1/sign-in/return", deploy.viewers)
	deploy.env = fastCheckEnv(servertest.WithEnv(t, servertest.Env(db.Password), "JELLYSCALE_IDENTITY_CLIENT_SECRET", deploy.secret))
	deploy.lines = servertest.Settings(t, db, "127.0.0.1:0")
	deploy.lines = servertest.WithSetting(t, deploy.lines, "publicAddress", deploy.publicAddress)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "identity.issuer", provider.Issuer)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "identity.clientId", deploy.client)
	deploy.config = servertest.ConfigFile(t, deploy.lines)
	return deploy
}

// join makes a person a member of a group at the provider.
func (deploy *deployment) join(group, person string) {
	deploy.members[group] = append(deploy.members[group], person)
	deploy.provider.SetGroupMembers(group, deploy.members[group]...)
}

// leave takes a person out of a group at the provider.
func (deploy *deployment) leave(group, person string) {
	kept := []string{}
	for _, member := range deploy.members[group] {
		if member != person {
			kept = append(kept, member)
		}
	}
	deploy.members[group] = kept
	deploy.provider.SetGroupMembers(group, kept...)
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

// serve starts a replica of the server on the deployment's database, at the
// address the provider returns to, and returns that address.
func (deploy *deployment) serve() (string, *servertest.Process) {
	process, base := deploy.public.Serve(deploy.t, deploy.env, deploy.config)
	return base, process
}

// replica starts one more replica of the server on the same database, on its own port.
func (deploy *deployment) replica() (string, *servertest.Process) {
	process, base := servertest.Serve(deploy.t, deploy.env, deploy.config)
	return base, process
}

// operate runs an operator's command against the deployment's configuration.
func (deploy *deployment) operate(args ...string) (string, int) {
	return servertest.Run(deploy.t, deploy.env, append(args, "--config", deploy.config)...)
}

// accountColumns are the columns `account list` prints, in the order the design gives them.
var accountColumns = []string{"id", "issuer", "subject", "name", "email", "state", "isOperator", "devices", "check"}

// parseAccountList reads the operator's list as the design words it: a header line
// with exactly the column names, then one line per account, with the columns
// separated by a single tab and an empty value left empty.
func parseAccountList(t *testing.T, out string) []map[string]string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	header := strings.Split(lines[0], "\t")
	if !slices.Equal(header, accountColumns) {
		t.Fatalf("the list's header is %q, want the design's columns %q:\n%s", header, accountColumns, out)
	}
	accounts := []map[string]string{}
	for _, line := range lines[1:] {
		fields := strings.Split(line, "\t")
		if len(fields) != len(header) {
			t.Fatalf("an account line has %d columns, its header has %d: %q", len(fields), len(header), line)
		}
		account := map[string]string{}
		for index, name := range header {
			account[name] = fields[index]
		}
		accounts = append(accounts, account)
	}
	return accounts
}

// accounts reads the operator's list through parseAccountList.
func (deploy *deployment) accounts() []map[string]string {
	deploy.t.Helper()
	out, code := deploy.operate("account", "list")
	if code != 0 {
		deploy.t.Fatalf("account list exited %d:\n%s", code, out)
	}
	return parseAccountList(deploy.t, out)
}

// accountOf is the operator's row for a person's provider subject.
func (deploy *deployment) accountOf(subject string) map[string]string {
	deploy.t.Helper()
	for _, account := range deploy.accounts() {
		if account["subject"] == subject {
			return account
		}
	}
	deploy.t.Fatalf("the operator's list has no account for the subject %s:\n%s", subject, deploy.listedAccounts())
	return nil
}

// hasAccount is whether the operator's list has an account for a provider subject.
func (deploy *deployment) hasAccount(subject string) bool {
	for _, account := range deploy.accounts() {
		if account["subject"] == subject {
			return true
		}
	}
	return false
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

// texts reads one text value from each row of a query on the deployment's database.
func (deploy *deployment) texts(query string) []string {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(), query)
	if err != nil {
		deploy.t.Fatalf("read %q: %v", query, err)
	}
	defer rows.Close()
	var texts []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			deploy.t.Fatalf("read %q: %v", query, err)
		}
		texts = append(texts, text)
	}
	if err := rows.Err(); err != nil {
		deploy.t.Fatalf("read %q: %v", query, err)
	}
	return texts
}

// storedValues is each value a table's rows hold, as the bytes the database keeps:
// a text value as written, and a bytea value as its raw bytes.
func (deploy *deployment) storedValues(table string) [][]byte {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(), "select * from "+servertest.Quote(table))
	if err != nil {
		deploy.t.Fatalf("read table %s: %v", table, err)
	}
	defer rows.Close()
	var values [][]byte
	for rows.Next() {
		row, err := rows.Values()
		if err != nil {
			deploy.t.Fatalf("read a row of %s: %v", table, err)
		}
		for _, value := range row {
			switch typed := value.(type) {
			case nil:
			case []byte:
				values = append(values, typed)
			default:
				values = append(values, []byte(fmt.Sprint(typed)))
			}
		}
	}
	if err := rows.Err(); err != nil {
		deploy.t.Fatalf("read table %s: %v", table, err)
	}
	return values
}

// count reads a count from the deployment's database.
func (deploy *deployment) count(query string) int {
	deploy.t.Helper()
	value, err := strconv.Atoi(deploy.row(query))
	if err != nil {
		deploy.t.Fatalf("count %q: %v", query, err)
	}
	return value
}

// makeChecksDue marks every provider grant as due now, so the periodic check runs
// each one at its next pass. The check does not wait for the hourly interval, so
// no check here runs at production timing.
func (deploy *deployment) makeChecksDue() {
	deploy.t.Helper()
	servertest.RunSQL(deploy.t, deploy.db.Name, "update provider_grants set check_at = now()")
}

// checksSettled is whether the periodic check has passed the newest grant of every
// account. The check reads only an account's newest grant, so an older grant stays
// due, and waiting for it would wait forever.
func (deploy *deployment) checksSettled() bool {
	return deploy.count(`select count(*)::text from (select distinct on (account_id) check_at from provider_grants order by account_id, created_at desc, id desc) as newest where check_at <= now()`) == 0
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
	appState string // The app's own state for this sign-in.
	browser  *http.Client
}

func newPhone(t *testing.T, base string) *phone {
	t.Helper()
	return &phone{t: t, base: base, verifier: randomToken(t, 32), appState: randomToken(t, 32), browser: browser(t)}
}

// challenge is the PKCE challenge of the app's verifier.
func (ph *phone) challenge() string {
	sum := sha256.Sum256([]byte(ph.verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// open starts a sign-in in the browser, as the app does, for an app value.
func (ph *phone) open() reply {
	return ph.openAs("android-mobile")
}

// openAs starts a sign-in in the browser for the app value named.
func (ph *phone) openAs(app string) reply {
	target := ph.base + "/api/v1/sign-in?app=" + url.QueryEscape(app) + "&challenge=" + ph.challenge() + "&state=" + url.QueryEscape(ph.appState)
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

// runServer runs an operator's start, `api --config`, on lines with env, and
// returns its output and exit status.
func runServer(t *testing.T, env []string, lines []string) (string, int) {
	t.Helper()
	return servertest.Run(t, env, "api", "--config", servertest.ConfigFile(t, lines))
}

// waitFor polls until ok holds. Only a hang ends it: a periodic check runs once a
// minute, so a right build gets there well inside ten minutes.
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

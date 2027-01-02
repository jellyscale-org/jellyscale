//go:build integration

// Package finding_test checks the Films and Shows lists a signed-in device reads,
// over a collection the real worker scanned.
package finding_test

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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/pocketid"
	"jellyscale/internal/testenv/servertest"
)

// appClient only ends a request that never answers.
var appClient = &http.Client{
	Timeout:       time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// deployment is one installation: a database, a folder of films, an identity
// provider and the configuration its roles read.
type deployment struct {
	t          *testing.T
	db         servertest.Database
	lines      []string
	env        []string
	films      string // The folder the films are kept in.
	made       string // The folder made files, cached stills included, are kept in.
	provider   *pocketid.Provider
	person     string
	public     *servertest.Address
	base       string
	api        *servertest.Process
	worker     *servertest.Process
	credential string
}

func newDeployment(t *testing.T) *deployment {
	t.Helper()
	db := servertest.NewDatabase(t)
	provider := pocketid.Start(t)
	group := provider.CreateGroup("viewers")
	person := provider.CreateUser("viewer", "viewer@example.test")
	provider.SetGroupMembers(group, person)

	public := servertest.HoldPublicAddress(t)
	client, secret := provider.CreateClient(public.URL+"/api/v1/sign-in/return", group)

	deploy := &deployment{t: t, db: db, provider: provider, person: person, public: public, base: public.URL,
		films: t.TempDir(), made: t.TempDir()}
	deploy.env = servertest.WithEnv(t, servertest.Env(db.Password), "JELLYSCALE_IDENTITY_CLIENT_SECRET", secret)
	deploy.lines = servertest.Settings(t, db, "127.0.0.1:0")
	deploy.lines = servertest.WithSetting(t, deploy.lines, "publicAddress", public.URL)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "identity.issuer", provider.Issuer)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "identity.clientId", client)
	deploy.lines = append(deploy.lines,
		"location.films.kind = disk", "location.films.path = "+deploy.films,
		"location.made.kind = disk", "location.made.path = "+deploy.made,
		"made.location = made")
	return deploy
}

// serve starts the api role at the deployment's address.
func (deploy *deployment) serve() {
	deploy.t.Helper()
	deploy.api, deploy.base = deploy.public.Serve(deploy.t, deploy.env, servertest.ConfigFile(deploy.t, deploy.lines))
}

// signIn signs a phone in through the provider, as an app does, and keeps its credential.
func (deploy *deployment) signIn() {
	deploy.t.Helper()
	t := deploy.t
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Timeout: time.Minute, Jar: jar, CheckRedirect: appClient.CheckRedirect}
	verifier := randomToken(t)
	challenge := sha256.Sum256([]byte(verifier))
	start := follow(t, browser, deploy.base+"/api/v1/sign-in?app=android-mobile&challenge="+
		base64.RawURLEncoding.EncodeToString(challenge[:])+"&state="+randomToken(t))
	landing := deploy.provider.Person(deploy.person).Authorize(t, start, []string{"openid", "profile", "email", "offline_access", "groups"})
	back, err := url.Parse(follow(t, browser, landing.Address))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]string{"code": back.Query().Get("code"), "verifier": verifier})
	if err != nil {
		t.Fatal(err)
	}
	response, err := appClient.Post(deploy.base+"/api/v1/devices", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var created struct {
		Credential string `json:"credential"`
	}
	if err := json.NewDecoder(response.Body).Decode(&created); err != nil || created.Credential == "" {
		t.Fatalf("the sign-in made no credential: status %d, %v", response.StatusCode, err)
	}
	deploy.credential = created.Credential
}

// follow opens an address in the browser and returns where it redirects.
func follow(t *testing.T, browser *http.Client, address string) string {
	t.Helper()
	response, err := browser.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	location := response.Header.Get("Location")
	if location == "" {
		t.Fatalf("the sign-in did not redirect: status %d", response.StatusCode)
	}
	return location
}

func randomToken(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// started is a deployment with its api serving and a phone signed in.
func started(t *testing.T) *deployment {
	t.Helper()
	deploy := newDeployment(t)
	deploy.serve()
	deploy.signIn()
	return deploy
}

// put writes a file whose bytes depend on its key alone, so that no two keys are
// copies of one film.
func (deploy *deployment) put(keys ...string) {
	deploy.t.Helper()
	for _, key := range keys {
		var content []byte
		for counter := 0; len(content) < 4096; counter++ {
			sum := sha256.Sum256([]byte(key + "/" + strconv.Itoa(counter)))
			content = append(content, sum[:]...)
		}
		path := filepath.Join(deploy.films, key)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			deploy.t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			deploy.t.Fatal(err)
		}
	}
}

func (deploy *deployment) remove(key string) {
	deploy.t.Helper()
	if err := os.Remove(filepath.Join(deploy.films, key)); err != nil {
		deploy.t.Fatal(err)
	}
}

func (deploy *deployment) rename(key, newKey string) {
	deploy.t.Helper()
	if err := os.Rename(filepath.Join(deploy.films, key), filepath.Join(deploy.films, newKey)); err != nil {
		deploy.t.Fatal(err)
	}
}

func (deploy *deployment) count(query string, args ...any) int {
	deploy.t.Helper()
	return servertest.CountRows(deploy.t, deploy.db.Name, query, args...)
}

const busyScans = "SELECT count(*) FROM scans WHERE state IN ('waiting', 'running')"

// busyReading counts the copies and readings the workers have still to look at.
const busyReading = `SELECT (SELECT count(*) FROM media_sources WHERE state = 'present' AND unchecked AND retry_at IS NULL OR worker IS NOT NULL)
	+ (SELECT count(*) FROM readings WHERE state = 'waiting' AND retry_at IS NULL OR worker IS NOT NULL)
	+ (SELECT count(*) FROM side_files WHERE checked_token IS NULL AND retry_at IS NULL OR worker IS NOT NULL)`

// scan has the worker, started on the first call, scan the films as they are now,
// and waits until no scan is left. Lists need nothing the readers add.
func (deploy *deployment) scan() {
	deploy.t.Helper()
	if deploy.worker == nil {
		servertest.NoPictureJobs(deploy.t, deploy.db.Name)
		deploy.worker = servertest.Start(deploy.t, deploy.env, "worker", "--config", servertest.ConfigFile(deploy.t, deploy.lines))
		deploy.worker.Await(deploy.t, "the ready line", servertest.Text("Ready: jellyscale worker."))
		deploy.worker.Await(deploy.t, "the first scan", servertest.Text(" finished: "))
	} else {
		deploy.requestScan()
	}
	servertest.WaitUntil(deploy.t, "the end of the scan", func() bool { return deploy.count(busyScans) == 0 })
}

// awaitReading waits until the workers have nothing left to read.
func (deploy *deployment) awaitReading() {
	deploy.t.Helper()
	servertest.WaitUntil(deploy.t, "the end of the reading", func() bool { return deploy.count(busyReading) == 0 })
}

// listedTitles counts the titles of a kind a list should hold, as the scan stored them.
func (deploy *deployment) listedTitles(kind string) int {
	deploy.t.Helper()
	return deploy.count("SELECT count(*) FROM items WHERE kind = $1 AND hidden_since IS NULL AND merged_into IS NULL", kind)
}

func runSQL(deploy *deployment, statement string, args ...any) {
	deploy.t.Helper()
	servertest.RunSQL(deploy.t, deploy.db.Name, statement, args...)
}

// requestScan asks the running worker for a scan, and does not wait for it.
func (deploy *deployment) requestScan() {
	deploy.t.Helper()
	config := servertest.ConfigFile(deploy.t, deploy.lines)
	if out, code := servertest.Run(deploy.t, deploy.env, "scan", "request", "--config", config); code != 0 {
		deploy.t.Fatalf("scan request exited %d:\n%s", code, out)
	}
}

func (deploy *deployment) awaitStoppedScan() {
	deploy.t.Helper()
	servertest.WaitUntil(deploy.t, "a stopped scan", func() bool {
		return deploy.count("SELECT count(*) FROM scans WHERE state = 'stopped'") > 0
	})
}

type answer struct {
	status int
	header http.Header
	body   []byte
}

// getAt asks base for a path with the credential given; an empty one sends none.
func getAt(t *testing.T, base, credential, path string) answer {
	t.Helper()
	return getWith(t, appClient, base, credential, path)
}

// getWith is getAt through the client given.
func getWith(t *testing.T, client *http.Client, base, credential, path string) answer {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if credential != "" {
		request.Header.Set("Authorization", "Bearer "+credential)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return answer{status: response.StatusCode, header: response.Header, body: body}
}

func (deploy *deployment) get(path string) answer {
	deploy.t.Helper()
	return getAt(deploy.t, deploy.base, deploy.credential, path)
}

// decode reads a 200 answer into into.
func (deploy *deployment) decode(path string, into any) {
	deploy.t.Helper()
	got := deploy.get(path)
	if got.status != http.StatusOK {
		deploy.t.Fatalf("GET %s: status %d, want 200: %s", path, got.status, got.body)
	}
	if err := json.Unmarshal(got.body, into); err != nil {
		deploy.t.Fatalf("GET %s: %v: %s", path, err, got.body)
	}
}

type page struct {
	entries []map[string]any
	next    string // Empty at the end of the list.
}

// page reads one page of "films" or "shows".
func (deploy *deployment) page(kind string, query url.Values) page {
	deploy.t.Helper()
	path := "/api/v1/" + kind + "?" + query.Encode()
	var body map[string]json.RawMessage
	deploy.decode(path, &body)
	var found page
	if err := json.Unmarshal(body[kind], &found.entries); err != nil || found.entries == nil {
		deploy.t.Fatalf("GET %s: no %s list: %v", path, kind, body)
	}
	next, present := body["next"]
	if !present {
		deploy.t.Fatalf("GET %s: no next; it is null at the end of a list", path)
	}
	var cursor *string
	if err := json.Unmarshal(next, &cursor); err != nil {
		deploy.t.Fatalf("GET %s: next: %v", path, err)
	}
	if cursor != nil {
		found.next = *cursor
	}
	return found
}

// all reads a list to its end by following next. A limit of 0 sends none.
func (deploy *deployment) all(kind, sort, order string, limit int) []map[string]any {
	deploy.t.Helper()
	query := url.Values{"sort": {sort}, "order": {order}}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	var entries []map[string]any
	for pages := 0; pages < 5000; pages++ {
		found := deploy.page(kind, query)
		entries = append(entries, found.entries...)
		if found.next == "" {
			return entries
		}
		query.Set("from", found.next)
	}
	deploy.t.Fatalf("the %s list by %s %s never ended", kind, sort, order)
	return nil
}

// names is the name of each entry, in order.
func names(entries []map[string]any) []string {
	var out []string
	for _, entry := range entries {
		out = append(out, fmt.Sprint(entry["name"]))
	}
	return out
}

// described is each entry as "name|label|year", with "-" for what is null.
func described(entries []map[string]any) []string {
	var out []string
	for _, entry := range entries {
		parts := []string{fmt.Sprint(entry["name"])}
		for _, key := range []string{"label", "year"} {
			if entry[key] == nil {
				parts = append(parts, "-")
				continue
			}
			parts = append(parts, fmt.Sprint(entry[key]))
		}
		out = append(out, strings.Join(parts, "|"))
	}
	return out
}

type letter struct {
	Letter string `json:"letter"`
	From   string `json:"from"`
}

func (deploy *deployment) letters(kind, order string) []letter {
	deploy.t.Helper()
	var body struct {
		Letters []letter `json:"letters"`
	}
	deploy.decode("/api/v1/"+kind+"/letters?order="+order, &body)
	return body.Letters
}

// holdRow runs statement in a transaction left open, so that whoever writes the
// row waits. It returns the holder's backend and the commit that lets them on.
func (deploy *deployment) holdRow(statement string, args ...any) (int, func()) {
	deploy.t.Helper()
	ctx := context.Background()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	deploy.t.Cleanup(func() { _ = conn.Close(ctx) })
	tx, err := conn.Begin(ctx)
	if err != nil {
		deploy.t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, statement, args...); err != nil {
		deploy.t.Fatalf("%s: %v", statement, err)
	}
	return int(conn.PgConn().PID()), func() {
		if err := tx.Commit(ctx); err != nil {
			deploy.t.Fatal(err)
		}
	}
}

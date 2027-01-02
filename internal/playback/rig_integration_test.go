//go:build integration

// Package playback_test checks Play as an app and a player see it: the real api,
// stream and worker roles, a real identity provider and real films.
package playback_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/pocketid"
	"jellyscale/internal/testenv/servertest"
)

// hangBound only ends a wait that never comes. A right build gets there in
// seconds; no check judges a duration by it.
const hangBound = 2 * time.Minute

// appClient only ends a request that never answers, and never follows a redirect:
// a redirect is the server's answer.
var appClient = &http.Client{
	Timeout:       hangBound,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// rig is one installation: a database, a place films are kept, an identity
// provider, the api, worker and stream roles, and the front an app reaches them
// at, which sends /api/stream/ to stream and the rest to api, as the operator's
// proxy does.
type rig struct {
	t             *testing.T
	db            servertest.Database
	provider      *pocketid.Provider
	person        string
	group         string // The group whose members may use the server.
	lines         []string
	env           []string
	films         string      // The films' folder, when they are kept on disk.
	objects       store.Store // The films' store, when they are kept in object storage.
	front         *front
	base          string // The front's address: the server's own address to an app.
	worker        workerHandle
	streams       []string             // Each stream replica's own address, in the order they started.
	outputs       []*servertest.Output // What every subprocess role wrote.
	inProcessLogs []*syncLogBuffer     // What every in-process role logged.
	apiService    *playbacks.Service   // The in-process api's Playback service, for tests that need its own context.
	opts          rigOptions
	pacedRate     string
	build         servertest.Build // What the subprocess roles run; empty, the sources as they are.
	// credential is the first phone's, signed in when the rig starts.
	credential string
}

// rigOption changes a rig before its roles start.
type rigOption func(*rig)

// inObjectStorage keeps the films in the object store the integration tier
// started under name, in place of a folder on disk.
func inObjectStorage(name string) rigOption {
	return func(deploy *rig) {
		deploy.t.Helper()
		var target objectStore
		for _, entry := range testenv.S3(deploy.t) {
			started, uri, _ := strings.Cut(entry, "=")
			if started == name {
				target = parseObjectStore(deploy.t, uri)
			}
		}
		if target.bucket == "" {
			deploy.t.Fatalf("the integration tier started no object store called %s", name)
		}
		prefix := "films-" + servertest.RandomHex(deploy.t, 6)
		remote, err := store.NewS3(store.S3Location{
			Name: "films", Endpoint: target.endpoint, Bucket: target.bucket, Region: target.region,
			Prefix: prefix, AccessKeyID: target.key, SecretAccessKey: target.secret,
		})
		if err != nil {
			deploy.t.Fatal(err)
		}
		deploy.t.Cleanup(func() { emptyStore(deploy.t, remote) })
		deploy.objects = remote
		deploy.films = ""
		deploy.lines = withoutPrefix(deploy.lines, "location.films.")
		deploy.lines = append(deploy.lines,
			"location.films.kind = s3",
			"location.films.endpoint = "+target.endpoint,
			"location.films.bucket = "+target.bucket,
			"location.films.region = "+target.region,
			"location.films.prefix = "+prefix)
		deploy.env = append(deploy.env,
			"JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID="+target.key,
			"JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY="+target.secret)
	}
}

type objectStore struct{ endpoint, bucket, region, key, secret string }

func parseObjectStore(t *testing.T, uri string) objectStore {
	t.Helper()
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	return objectStore{endpoint: query.Get("endpoint"), bucket: parsed.Host,
		region: cmp.Or(query.Get("region"), "seaweed"), key: query.Get("key"), secret: query.Get("secret")}
}

func emptyStore(t *testing.T, remote store.Store) {
	t.Helper()
	ctx := context.Background()
	objects, _, err := remote.List(ctx, "")
	if err != nil {
		t.Errorf("list what the check left: %v", err)
		return
	}
	for _, object := range objects {
		if err := remote.Delete(ctx, object.Key); err != nil {
			t.Errorf("delete a fixture: %v", err)
		}
	}
}

func withoutPrefix(lines []string, prefix string) []string {
	var kept []string
	for _, line := range lines {
		if !strings.HasPrefix(line, prefix) {
			kept = append(kept, line)
		}
	}
	return kept
}

// newRig declares the installation; start starts it.
func newRig(t *testing.T, options ...rigOption) *rig {
	t.Helper()
	db := servertest.NewDatabase(t)
	provider := pocketid.Start(t)
	group := provider.CreateGroup("viewers")
	person := provider.CreateUser("viewer", "viewer@example.test")
	provider.SetGroupMembers(group, person)

	entry := newFront(t)
	client, secret := provider.CreateClient(entry.address+"/api/v1/sign-in/return", group)
	deploy := &rig{t: t, db: db, provider: provider, person: person, group: group, front: entry, base: entry.address, films: t.TempDir()}
	deploy.env = servertest.WithEnv(t, servertest.Env(db.Password), "JELLYSCALE_IDENTITY_CLIENT_SECRET", secret)
	deploy.lines = servertest.Settings(t, db, "127.0.0.1:0")
	deploy.lines = servertest.WithSetting(t, deploy.lines, "publicAddress", entry.address)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "identity.issuer", provider.Issuer)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "identity.clientId", client)
	deploy.lines = append(deploy.lines,
		"location.films.kind = disk", "location.films.path = "+deploy.films,
		"location.made.kind = disk", "location.made.path = "+t.TempDir(),
		"made.location = made",
		// Worker budgets of their own, so that what a check admits is the same on any host, with a memory limit or none.
		// Its cores too: 2, the start these checks were written for (half a 4-CPU runner), and not what the runner's CPU
		// probes at, which on a slow runner falls under a 1080p re-encode's 1.4.
		"worker.memory = 65536", "worker.scratch = 1048576", "worker.cores = 2")
	for _, option := range options {
		option(deploy)
	}
	// What the roles said explains a failure.
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(deploy.logs())
		}
	})
	return deploy
}

// start runs api and one stream replica behind the front, and signs a phone in.
func (deploy *rig) start() *rig {
	deploy.t.Helper()
	var apiAddress string
	if deploy.opts.hasAPI() {
		apiAddress = deploy.startAPIInProcess()
	} else {
		var api *servertest.Process
		api, apiAddress = deploy.build.Serve(deploy.t, deploy.env, servertest.ConfigFile(deploy.t, deploy.lines))
		deploy.outputs = append(deploy.outputs, api.Out())
	}
	deploy.front.route(deploy.t, apiAddress, deploy.stream(deploy.lines))
	deploy.credential = deploy.signIn()
	return deploy
}

// started is a rig with its films put, scanned and read, then started.
func started(t *testing.T, films map[string][]byte, options ...rigOption) *rig {
	t.Helper()
	deploy := newRig(t, options...).start()
	for key, content := range films {
		deploy.put(key, content)
	}
	deploy.scan()
	deploy.awaitReading()
	return deploy
}

// stream starts one stream replica with the configuration lines, and returns its
// own address, which a check uses to reach that replica alone.
func (deploy *rig) stream(lines []string) string {
	deploy.t.Helper()
	if deploy.opts.hasStream() {
		return deploy.startStreamInProcess()
	}
	process := deploy.build.Start(deploy.t, deploy.env, "stream", "--config", servertest.ConfigFile(deploy.t, lines))
	address := "http://" + process.Await(deploy.t, "the stream listening line", servertest.ListenedLine)[1]
	process.Await(deploy.t, "the stream ready line", servertest.Text("Ready: jellyscale stream"))
	deploy.outputs = append(deploy.outputs, process.Out())
	deploy.streams = append(deploy.streams, address)
	return address
}

// streamThrough starts a stream replica whose database is reached through proxy.
func (deploy *rig) streamThrough(proxy *testenv.DBProxy) string {
	deploy.t.Helper()
	host, port, err := net.SplitHostPort(proxy.Addr())
	if err != nil {
		deploy.t.Fatal(err)
	}
	lines := servertest.WithSetting(deploy.t, deploy.lines, "database.host", host)
	return deploy.stream(servertest.WithSetting(deploy.t, lines, "database.port", port))
}

// put writes a film where the films are kept.
func (deploy *rig) put(key string, content []byte) {
	deploy.t.Helper()
	if deploy.objects != nil {
		if err := deploy.objects.Put(context.Background(), key, bytes.NewReader(content)); err != nil {
			deploy.t.Fatal(err)
		}
		return
	}
	path := filepath.Join(deploy.films, key)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		deploy.t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		deploy.t.Fatal(err)
	}
}

const busyScans = "SELECT count(*) FROM scans WHERE state IN ('waiting', 'running')"

const busyReading = `SELECT (SELECT count(*) FROM media_sources WHERE state = 'present' AND unchecked AND retry_at IS NULL OR worker IS NOT NULL)
	+ (SELECT count(*) FROM readings WHERE state = 'waiting' AND retry_at IS NULL OR worker IS NOT NULL)
	+ (SELECT count(*) FROM side_files WHERE checked_token IS NULL AND retry_at IS NULL OR worker IS NOT NULL)`

// scan has the worker, started on the first call, scan the films as they are now.
func (deploy *rig) scan() {
	deploy.t.Helper()
	if deploy.worker == nil {
		if deploy.opts.hasWorker() {
			deploy.worker = deploy.startWorkerInProcess(workerOptions{
				cores:      deploy.opts.workerCores,
				memory:     deploy.opts.workerMemory,
				maxProcs:   deploy.opts.maxProcs,
				ffmpegRate: deploy.opts.ffmpegRate,
				sweepEvery: deploy.opts.sweepEvery,
				pictures:   deploy.opts.pictures,
				kernel:     deploy.opts.kernel,
			}, true)
		} else {
			proc := deploy.build.Start(deploy.t, deploy.env, "worker", "--config", servertest.ConfigFile(deploy.t, deploy.lines))
			deploy.worker = proc
			deploy.outputs = append(deploy.outputs, proc.Out())
			proc.Await(deploy.t, "the worker's ready line", servertest.Text("Ready: jellyscale worker."))
			proc.Await(deploy.t, "the first scan", servertest.Text(" finished: "))
		}
	} else {
		config := servertest.ConfigFile(deploy.t, deploy.lines)
		if out, code := servertest.Run(deploy.t, deploy.env, "scan", "request", "--config", config); code != 0 {
			deploy.t.Fatalf("scan request exited %d:\n%s", code, out)
		}
	}
	servertest.WaitUntil(deploy.t, "the end of the scan", func() bool { return deploy.count(busyScans) == 0 })
}

func (deploy *rig) awaitReading() {
	deploy.t.Helper()
	servertest.WaitUntil(deploy.t, "the end of the reading", func() bool { return deploy.count(busyReading) == 0 })
}

func (deploy *rig) count(query string, args ...any) int {
	deploy.t.Helper()
	return servertest.CountRows(deploy.t, deploy.db.Name, query, args...)
}

// signIn signs a phone in through the provider, as an app does, and returns its credential.
func (deploy *rig) signIn() string {
	deploy.t.Helper()
	t := deploy.t
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Timeout: hangBound, Jar: jar, CheckRedirect: appClient.CheckRedirect}
	verifier := randomToken(t)
	challenge := sha256.Sum256([]byte(verifier))
	start := follow(t, browser, deploy.base+"/api/v1/sign-in?app=android-mobile&challenge="+
		base64.RawURLEncoding.EncodeToString(challenge[:])+"&state="+randomToken(t))
	landing := deploy.provider.Person(deploy.person).Authorize(t, start, []string{"openid", "profile", "email", "offline_access", "groups"})
	back, err := url.Parse(follow(t, browser, landing.Address))
	if err != nil {
		t.Fatal(err)
	}
	created := deploy.send(http.MethodPost, "/api/v1/devices", "", map[string]string{"code": back.Query().Get("code"), "verifier": verifier})
	var device struct {
		Credential string `json:"credential"`
	}
	if err := json.Unmarshal(created.body, &device); err != nil || device.Credential == "" {
		t.Fatalf("the sign-in made no credential: %d %s", created.status, created.body)
	}
	return device.Credential
}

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

// deviceID is the id the device list gives the device of credential.
func (deploy *rig) deviceID(credential string) string {
	deploy.t.Helper()
	var list struct {
		Devices []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
		} `json:"devices"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/devices", credential, nil), http.StatusOK, &list)
	for _, device := range list.Devices {
		if device.Current {
			return device.ID
		}
	}
	deploy.t.Fatal("the device list names no current device")
	return ""
}

// signOut signs the device of credential out, from that device.
func (deploy *rig) signOut(credential string) {
	deploy.t.Helper()
	got := deploy.send(http.MethodDelete, "/api/v1/devices/"+deploy.deviceID(credential), credential, nil)
	if got.status != http.StatusNoContent && got.status != http.StatusOK {
		deploy.t.Fatalf("signing the device out: %d %s", got.status, got.body)
	}
}

// answer is what the server sent back.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// send makes one request at the front with the credential given ("" for none)
// and a JSON body (nil for none).
func (deploy *rig) send(method, path, credential string, body any) answer {
	deploy.t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			deploy.t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, deploy.base+path, reader)
	if err != nil {
		deploy.t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if credential != "" {
		request.Header.Set("Authorization", "Bearer "+credential)
	}
	return do(deploy.t, request)
}

func do(t *testing.T, request *http.Request) answer {
	t.Helper()
	response, err := appClient.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", request.Method, request.URL.Path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", request.Method, request.URL.Path, err)
	}
	return answer{status: response.StatusCode, header: response.Header, body: body}
}

func (deploy *rig) decode(got answer, status int, into any) {
	deploy.t.Helper()
	if got.status != status {
		deploy.t.Fatalf("status %d, want %d: %s", got.status, status, got.body)
	}
	if err := json.Unmarshal(got.body, into); err != nil {
		deploy.t.Fatalf("%v: %s", err, got.body)
	}
}

// filmID is the id of the one film the Films list names name.
func (deploy *rig) filmID(name string) string {
	deploy.t.Helper()
	var list struct {
		Films []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"films"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/films?sort=name&limit=200", deploy.credential, nil), http.StatusOK, &list)
	var found []string
	for _, film := range list.Films {
		if film.Name == name {
			found = append(found, film.ID)
		}
	}
	if len(found) != 1 {
		deploy.t.Fatalf("the Films list names %q %d times, want once", name, len(found))
	}
	return found[0]
}

// version is a version as the title's details give it.
type version struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	LengthMs int64  `json:"lengthMs"`
	Picture  *struct {
		Height int `json:"height"`
	} `json:"picture"`
	Tracks []struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		Language string `json:"language"`
		Default  bool   `json:"default"`
		Beside   bool   `json:"beside"`
	} `json:"tracks"`
}

// versions are the versions the title's details give.
func (deploy *rig) versions(titleID string) []version {
	deploy.t.Helper()
	var details struct {
		Versions []version `json:"versions"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+titleID, deploy.credential, nil), http.StatusOK, &details)
	return details.Versions
}

// versionOfHeight is the id of the title's one version whose picture is that tall.
func (deploy *rig) versionOfHeight(titleID string, height int) string {
	deploy.t.Helper()
	for _, each := range deploy.versions(titleID) {
		if each.Picture != nil && each.Picture.Height == height {
			return each.ID
		}
	}
	deploy.t.Fatalf("the title has no version %d tall", height)
	return ""
}

// onlyVersion is the title's one version.
func (deploy *rig) onlyVersion(titleID string) version {
	deploy.t.Helper()
	found := deploy.versions(titleID)
	if len(found) != 1 {
		deploy.t.Fatalf("the title has %d versions, want 1", len(found))
	}
	return found[0]
}

// play asks to play with the credential and the request body.
func (deploy *rig) play(credential string, request map[string]any) answer {
	deploy.t.Helper()
	return deploy.send(http.MethodPost, "/api/v1/playbacks", credential, request)
}

// playAs asks to play as a player that names itself userAgent.
func (deploy *rig) playAs(userAgent string, request map[string]any) answer {
	deploy.t.Helper()
	body := strings.NewReader(asJSON(deploy.t, request))
	asked, err := http.NewRequest(http.MethodPost, deploy.base+"/api/v1/playbacks", body)
	if err != nil {
		deploy.t.Fatal(err)
	}
	asked.Header.Set("Content-Type", "application/json")
	asked.Header.Set("Authorization", "Bearer "+deploy.credential)
	asked.Header.Set("User-Agent", userAgent)
	return do(deploy.t, asked)
}

// playback is what an app keeps of a Play answer.
type playback struct {
	ID        string `json:"id"`
	VersionID string `json:"versionId"`
	Link      string `json:"link"`
	StartMs   int64  `json:"startMs"`
}

// played asks to play and fails the check unless it plays.
func (deploy *rig) played(credential string, request map[string]any) playback {
	deploy.t.Helper()
	var started playback
	deploy.decode(deploy.play(credential, request), http.StatusCreated, &started)
	if !strings.HasPrefix(started.Link, "/api/stream/v1/playbacks/") {
		deploy.t.Fatalf("the link %q is not a path under /api/stream/v1/playbacks/", started.Link)
	}
	return started
}

func (deploy *rig) report(credential, playbackID string, positionMs int64) answer {
	deploy.t.Helper()
	return deploy.send(http.MethodPost, "/api/v1/playbacks/"+playbackID+"/reports", credential,
		map[string]any{"positionMs": positionMs, "paused": false})
}

func (deploy *rig) end(credential, playbackID string) answer {
	deploy.t.Helper()
	return deploy.send(http.MethodDelete, "/api/v1/playbacks/"+playbackID, credential, nil)
}

// fetch asks base (the front, or one replica's own address) for the link, with headers.
func fetch(t *testing.T, base, link string, headers map[string]string) answer {
	t.Helper()
	return fetchWith(t, http.MethodGet, base, link, headers)
}

func fetchWith(t *testing.T, method, base, link string, headers map[string]string) answer {
	t.Helper()
	request, err := http.NewRequest(method, base+link, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	return do(t, request)
}

// refusal is a refusal's body, compared whole.
func refusal(reason, action string) string {
	return `{"service":"jellyscale","reason":"` + reason + `","action":"` + action + `"}`
}

// wantRefused fails unless got is exactly the refusal, with its status.
func wantRefused(t *testing.T, what string, got answer, status int, reason, action string) {
	t.Helper()
	var body, want any
	_ = json.Unmarshal([]byte(refusal(reason, action)), &want)
	if err := json.Unmarshal(got.body, &body); err != nil || got.status != status || asJSON(t, body) != asJSON(t, want) {
		t.Errorf("%s: %d %s, want %d %s", what, got.status, got.body, status, refusal(reason, action))
	}
}

func asJSON(t *testing.T, value any) string {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// same compares a JSON value with the JSON wanted: every key and value, and no other.
func same(t *testing.T, what string, got any, want string) {
	t.Helper()
	var parsed any
	if err := json.Unmarshal([]byte(want), &parsed); err != nil {
		t.Fatalf("%s: the wanted JSON %s: %v", what, want, err)
	}
	if gotJSON, wantJSON := asJSON(t, got), asJSON(t, parsed); gotJSON != wantJSON {
		t.Errorf("%s:\n got %s\nwant %s", what, gotJSON, wantJSON)
	}
}

func digest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// front is the address an app reaches the server at: /api/stream/ to stream and
// the rest to api, passing the host on. The browser check goes through a proxy
// that rewrites it.
type front struct {
	address string
	mu      sync.Mutex
	api     *httputil.ReverseProxy
	stream  *httputil.ReverseProxy
}

func newFront(t *testing.T) *front {
	t.Helper()
	entry := &front{}
	server := httptest.NewServer(entry)
	t.Cleanup(server.Close)
	entry.address = server.URL
	return entry
}

func (entry *front) route(t *testing.T, apiAddress, streamAddress string) {
	t.Helper()
	entry.mu.Lock()
	defer entry.mu.Unlock()
	entry.api = forwardTo(t, apiAddress)
	entry.stream = forwardTo(t, streamAddress)
}

func forwardTo(t *testing.T, address string) *httputil.ReverseProxy {
	t.Helper()
	target, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	return httputil.NewSingleHostReverseProxy(target)
}

func (entry *front) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	entry.mu.Lock()
	upstream := entry.api
	if strings.HasPrefix(request.URL.Path, "/api/stream/") {
		upstream = entry.stream
	}
	entry.mu.Unlock()
	if upstream == nil {
		http.Error(writer, "no server behind the front yet", http.StatusBadGateway)
		return
	}
	upstream.ServeHTTP(writer, request)
}

// made is what ffmpeg writes with args, into a file with the extension.
func made(t *testing.T, extension string, args ...string) []byte {
	t.Helper()
	return testenv.FFmpegFixture(t, extension, args...)
}

// clip is a 2 s H.264 film with one AAC sound track, marked the default, height
// pixels tall, in a container of the extension. Two colours are two films.
func clip(t *testing.T, extension, color string, height int) []byte {
	t.Helper()
	return made(t, extension, "-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=%dx%d:rate=24:duration=2", color, height*16/9&^1, height),
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-disposition:a:0", "default")
}

// bigFilmBytes is the size a large film must reach: well over what the kernel
// buffers between a server and a client that stops reading, so a send of it is
// still in progress while a check acts.
const bigFilmBytes = 48 << 20

// bigFilm is an H.264 and AAC MKV of noise, lossless at a constant quantiser, so
// its size is the same on every machine. Made once per run.
var bigFilm = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "jellyscale-playback-")
	if err != nil {
		return nil, err
	}
	out := filepath.Join(dir, "big.mkv")
	output, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "nullsrc=size=1280x720:rate=24:duration=2,geq=lum='random(1)*255':cb=128:cr=128",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-c:v", "libx264", "-preset", "ultrafast", "-qp", "0", "-c:a", "aac", out).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg: %v: %s", err, output)
	}
	return os.ReadFile(out)
})

func theBigFilm(t *testing.T) []byte {
	t.Helper()
	content, err := bigFilm()
	if err != nil {
		t.Fatal(err)
	}
	if len(content) < bigFilmBytes {
		t.Fatalf("the large film is %d bytes; the checks need over %d", len(content), bigFilmBytes)
	}
	return content
}

// phone is a statement of a player that plays H.264, AV1, AAC and Opus in MKV
// (WebM included) and MP4 (MOV included), chooses its audio and shows SubRip.
// Its H.264 includes the lossless profile the large film is made in.
func phone() map[string]any {
	return map[string]any{
		"delivery": []string{"file"},
		"file": map[string]any{
			"containers":           []string{"mkv", "mp4"},
			"choosesAudio":         true,
			"subtitlesByContainer": map[string][]string{"mkv": {"subrip"}, "mp4": {"subrip"}},
		},
		"subtitles": map[string]any{"externalText": []string{"webvtt"}},
		"video": []map[string]any{
			{"codec": "h264", "profiles": []string{"constrained-baseline", "baseline", "main", "high", "high-4:4:4-predictive"}, "maxLevel": 52,
				"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{}},
			{"codec": "av1", "profiles": []string{"main"}, "maxLevel": 31,
				"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{}},
		},
		"audio": []map[string]any{{"codec": "aac", "maxChannels": 8}, {"codec": "opus", "maxChannels": 8}},
	}
}

// with is a statement with one field replaced.
func with(statement map[string]any, field string, value any) map[string]any {
	out := map[string]any{}
	for key, each := range statement {
		out[key] = each
	}
	out[field] = value
	return out
}

// slowClient reads one request's answer at a pace the check sets, through a
// socket whose receive buffer is small, so that what it has not read stays on
// the server's side of the connection.
type slowClient struct {
	header http.Header
	status int
	body   io.ReadCloser
	length int64
}

// openSlow sends a GET of link to base, with headers, and returns once the
// answer's headers are in, without reading its body.
func openSlow(t *testing.T, base, link string, headers map[string]string) *slowClient {
	t.Helper()
	dialer := &net.Dialer{Control: func(_, _ string, raw syscall.RawConn) error {
		var setErr error
		err := raw.Control(func(fd uintptr) { setErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) })
		return cmp.Or(err, setErr)
	}}
	transport := &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true, DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	request, err := http.NewRequest(http.MethodGet, base+link, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", link, err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return &slowClient{header: response.Header, status: response.StatusCode, body: response.Body, length: response.ContentLength}
}

// readAll reads the rest of the answer as fast as it comes, and returns what it
// read and whether the answer was whole.
func (client *slowClient) readAll() ([]byte, bool) {
	content, err := io.ReadAll(client.body)
	return content, err == nil && int64(len(content)) == client.length
}

// paced is how a read at pace ended: whether the answer was whole, and the
// SHA-256 of what was read.
type paced struct {
	whole bool
	sum   string
}

// readAtPace reads chunk bytes, waits pause, and repeats until the answer ends
// or is cut, and then says how it ended on the channel.
func (client *slowClient) readAtPace(chunk int, pause time.Duration) <-chan paced {
	done := make(chan paced, 1)
	go func() {
		var read int64
		hash := sha256.New()
		buffer := make([]byte, chunk)
		for {
			count, err := io.ReadFull(client.body, buffer)
			read += int64(count)
			hash.Write(buffer[:count])
			if err != nil {
				done <- paced{whole: read == client.length, sum: hex.EncodeToString(hash.Sum(nil))}
				return
			}
			time.Sleep(pause)
		}
	}()
	return done
}

// awaitEnd waits for a read at pace to end, and returns whether it was whole.
func awaitEnd(t *testing.T, what string, done <-chan paced) paced {
	t.Helper()
	select {
	case ended := <-done:
		return ended
	case <-time.After(hangBound):
		t.Fatalf("%s: the answer neither ended nor was cut within %v", what, hangBound)
		return paced{}
	}
}

// secretOf is the link secret in a link.
func secretOf(t *testing.T, link string) string {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(link, "/api/stream/v1/playbacks/"), "/")
	if len(parts) != 2 || len(parts[0]) != 43 {
		t.Fatalf("the link %q holds no 43-character secret in its own folder", link)
	}
	return parts[0]
}

// unknownLink is a link no playback was given.
func unknownLink(t *testing.T) string {
	t.Helper()
	return "/api/stream/v1/playbacks/" + randomToken(t) + "/film.mkv"
}

// logs is everything every role wrote.
func (deploy *rig) logs() string {
	var text strings.Builder
	for _, output := range deploy.outputs {
		text.WriteString(output.String())
	}
	for _, buf := range deploy.inProcessLogs {
		text.WriteString(buf.String())
	}
	return text.String()
}

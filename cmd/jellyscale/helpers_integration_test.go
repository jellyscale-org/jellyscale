//go:build integration

// The checks of JS-301 run the real server the way an operator starts it, against
// the Postgres test/integration.sh started, and read what an app or an operator
// sees. Until cmd/jellyscale is built, every check fails at the first step that
// needs the server.
package main_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// hangBound only ends a wait that never comes. A right build gets there well inside
// a second, so no check judges a duration by it.
const hangBound = 60 * time.Second

// appWait is how long an app waits for an answer (docs/design/JS-301.md, Time).
const appWait = 15 * time.Second

// Lines the server writes, as docs/design/JS-301.md words them.
const (
	readyLine   = "Ready: jellyscale api"
	waitingLine = "Waiting for another replica to finish migrating the database."
	refusedLine = "Not started:"
)

// listenedLine matches the line the server writes once it listens, with the address
// it bound. A configured port of 0 is a free port, and this is how a check learns it.
var listenedLine = regexp.MustCompile(`Listening on ([^\s"]+?)\.(?:"|\s|$)`)

// serverBinary builds the server once per run, under the run's temporary directory.
var serverBinary = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "jellyscale-server-")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "jellyscale")
	out, err := exec.Command("go", "build", "-o", bin, "jellyscale/cmd/jellyscale").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("go build jellyscale/cmd/jellyscale: %w\n%s", err, out)
	}
	return bin, nil
})

// output is everything the server wrote, stdout and stderr together.
type output struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// process is one run of the server binary.
type process struct {
	cmd  *exec.Cmd
	out  *output
	done chan struct{} // Closed once the process has ended and its output is complete.
}

// start runs the server with args and env, and ends it when the check does.
func start(t *testing.T, env []string, args ...string) *process {
	t.Helper()
	bin, err := serverBinary()
	if err != nil {
		t.Fatalf("the server does not build yet (JS-301 adds cmd/jellyscale): %v", err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	out := &output{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the server: %v", err)
	}
	p := &process{cmd: cmd, out: out, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(p.kill)
	return p
}

func (p *process) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// kill ends a server the check left running.
func (p *process) kill() {
	if !p.ended() {
		_ = p.cmd.Process.Kill()
	}
	<-p.done
}

// terminate asks the server to stop, as an operator's rollout does.
func (p *process) terminate() {
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
}

// exitCode waits for the server to end and returns its exit status.
func (p *process) exitCode(t *testing.T) int {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(hangBound):
		t.Fatalf("the server did not end within %v; its output:\n%s", hangBound, p.out.String())
	}
	return p.cmd.ProcessState.ExitCode()
}

// await waits until the server's output matches pattern, and returns the match. A
// server that ends first fails the check with its output.
func (p *process) await(t *testing.T, what string, pattern *regexp.Regexp) []string {
	t.Helper()
	deadline := time.Now().Add(hangBound)
	for {
		if found := pattern.FindStringSubmatch(p.out.String()); found != nil {
			return found
		}
		if p.ended() {
			t.Fatalf("the server ended before %s; its output:\n%s", what, p.out.String())
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s within %v; its output:\n%s", what, hangBound, p.out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// text is a pattern for a line of the server's output, matched as written.
func text(line string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(line))
}

// serverEnv is the environment a check starts the server with: the test's own
// variables, less any that name Postgres or the server's settings, and the one
// secret the check gives it.
func serverEnv(password string, extra ...string) []string {
	var env []string
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "PG") || strings.HasPrefix(entry, "JELLYSCALE_") {
			continue
		}
		env = append(env, entry)
	}
	if password != "" {
		env = append(env, "JELLYSCALE_DATABASE_PASSWORD="+password)
	}
	return append(env, extra...)
}

// serve starts the server with env and the configuration at cfg, and returns its
// address once it is ready to answer.
func serve(t *testing.T, env []string, cfg string) (*process, string) {
	t.Helper()
	p := start(t, env, "api", "--config", cfg)
	base := "http://" + p.await(t, "the listening line", listenedLine)[1]
	p.await(t, "the ready line", text(readyLine))
	return p, base
}

// startServing starts a server on db, configured the way an operator would, and
// returns it with its address.
func startServing(t *testing.T, db testDatabase) (*process, string) {
	t.Helper()
	return serve(t, serverEnv(db.password), configFile(t, settings(t, db, "127.0.0.1:0")))
}

// settings are the lines of a configuration that starts: line 1 is listen, lines 2
// to 6 the database. TLS is off because the test Postgres has none.
func settings(t *testing.T, db testDatabase, listen string) []string {
	t.Helper()
	host, port := postgresAddress(t)
	return []string{
		"listen = " + listen,
		"database.host = " + host,
		fmt.Sprintf("database.port = %d", port),
		"database.name = " + db.name,
		"database.user = " + db.user,
		"database.tls = disable",
	}
}

// configFile writes a configuration of lines, and returns its path.
func configFile(t *testing.T, lines []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jellyscale.conf")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func withLine(lines []string, index int, line string) []string {
	out := slices.Clone(lines)
	out[index] = line
	return out
}

func withoutLine(lines []string, index int) []string {
	return slices.Delete(slices.Clone(lines), index, index+1)
}

func withAppended(lines []string, line string) []string {
	return append(slices.Clone(lines), line)
}

// holdAddress keeps a port taken until the check ends, so a server asked for it
// can't listen there.
func holdAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

// closedPort is a port nothing listens on: one that was free a moment ago.
func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// waitUntil waits for a state the server or the database reaches on its own. Only a
// hang ends it: the check fails once hangBound passes.
func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(hangBound)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within %v", what, hangBound)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func randomHex(t *testing.T, size int) string {
	t.Helper()
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buf)
}

// answer is what the server sent back to one request.
type answer struct {
	status int
	body   []byte
}

// send makes one request with no credentials. A server that does not answer within
// an app's wait fails the check.
func send(t *testing.T, method, target string, headers map[string]string) answer {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	client := &http.Client{Timeout: appWait}
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: no answer within %v: %v", method, target, appWait, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the answer: %v", method, target, err)
	}
	return answer{status: res.StatusCode, body: body}
}

func get(t *testing.T, base, path string) answer {
	t.Helper()
	return send(t, http.MethodGet, base+path, nil)
}

// document decodes an answer that must be a JSON object, as every answer of
// jellyscale's own is.
func (a answer) document(t *testing.T) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(a.body, &doc); err != nil || doc == nil {
		t.Fatalf("the answer (status %d) is not a JSON object: %q", a.status, a.body)
	}
	return doc
}

// sameAnswer checks that two answers have the same status and the same JSON.
func sameAnswer(t *testing.T, label string, got, want answer) {
	t.Helper()
	if got.status != want.status {
		t.Errorf("%s: status %d, want %d", label, got.status, want.status)
	}
	gotDoc, wantDoc := got.document(t), want.document(t)
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Errorf("%s: answer %v, want %v", label, gotDoc, wantDoc)
	}
}

// expand replaces the {file} placeholder in each argument with path.
func expand(args []string, path string) []string {
	out := make([]string, len(args))
	for index, arg := range args {
		out[index] = strings.ReplaceAll(arg, "{file}", path)
	}
	return out
}

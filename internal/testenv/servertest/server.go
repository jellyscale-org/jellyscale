// Package servertest starts the real server the way an operator does and reads
// what an app or an operator sees. A domain's server tests share these helpers.
package servertest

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

// hangBound only ends a wait that never comes. A right build gets there well
// inside a second, so no check judges a duration by it.
const hangBound = 60 * time.Second

// appWait is how long an app waits for an answer.
const appWait = 15 * time.Second

// Lines the server writes, in their exact words.
const (
	ReadyLine   = "Ready: jellyscale api"
	WaitingLine = "Waiting for another replica to finish migrating the database."
	RefusedLine = "Not started:"
)

// ListenedLine matches the line the server writes once it listens, with the
// address it bound. A configured port of 0 is a free port, and this is how a
// check learns it.
var ListenedLine = regexp.MustCompile(`Listening on ([^\s"]+?)\.(?:"|\s|$)`)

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

// Output is everything the server wrote, stdout and stderr together.
type Output struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *Output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *Output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// Process is one run of the server binary.
type Process struct {
	cmd  *exec.Cmd
	out  *Output
	done chan struct{} // Closed once the process has ended and its output is complete.
}

// Out is everything the process wrote.
func (p *Process) Out() *Output { return p.out }

// Start runs the server with args and env, and ends it when the check does.
func Start(t *testing.T, env []string, args ...string) *Process {
	t.Helper()
	return StartUnder(t, env, nil, args...)
}

// StartUnder is Start with the server run by the command in wrapper, such as
// prlimit with its options, which ends with the server's own arguments.
func StartUnder(t *testing.T, env []string, wrapper []string, args ...string) *Process {
	t.Helper()
	return Build("").start(t, env, wrapper, args...)
}

// Build is one build of the server: the binary Rebuilt made, or, empty, the one of the sources as they are.
type Build string

// Rebuilt builds the server with one line of one source file changed, as the release that changed it would be built.
// The test ends unless the file holds that line exactly once, so that it never builds the same server twice unnoticed.
func Rebuilt(t *testing.T, pkg, file, line, changed string) Build {
	t.Helper()
	found, err := exec.Command("go", "list", "-f", "{{.Dir}}", pkg).Output()
	if err != nil {
		t.Fatalf("find the package %s: %v", pkg, err)
	}
	source := filepath.Join(strings.TrimSpace(string(found)), file)
	content, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(content, []byte("\n"+line+"\n")); n != 1 {
		t.Fatalf("%s holds the line %q %d times, want once", source, line, n)
	}
	dir := t.TempDir()
	replaced, overlay, bin := filepath.Join(dir, file), filepath.Join(dir, "overlay.json"), filepath.Join(dir, "jellyscale")
	written, err := json.Marshal(map[string]any{"Replace": map[string]string{source: replaced}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replaced, bytes.Replace(content, []byte("\n"+line+"\n"), []byte("\n"+changed+"\n"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlay, written, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-overlay", overlay, "-o", bin, "jellyscale/cmd/jellyscale").CombinedOutput(); err != nil {
		t.Fatalf("go build jellyscale/cmd/jellyscale with %s changed: %v\n%s", file, err, out)
	}
	return Build(bin)
}

// Start runs this build with args and env, and ends it when the check does.
func (b Build) Start(t *testing.T, env []string, args ...string) *Process {
	t.Helper()
	return b.start(t, env, nil, args...)
}

// Serve is Serve for this build.
func (b Build) Serve(t *testing.T, env []string, cfg string) (*Process, string) {
	t.Helper()
	process := b.Start(t, env, "api", "--config", cfg)
	base := "http://" + process.Await(t, "the listening line", ListenedLine)[1]
	process.Await(t, "the ready line", Text(ReadyLine))
	return process, base
}

func (b Build) start(t *testing.T, env []string, wrapper []string, args ...string) *Process {
	t.Helper()
	bin := string(b)
	if bin == "" {
		var err error
		if bin, err = serverBinary(); err != nil {
			t.Fatalf("the server does not build (cmd/jellyscale): %v", err)
		}
	}
	command := append(append(slices.Clone(wrapper), bin), args...)
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = env
	out := &Output{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the server: %v", err)
	}
	process := &Process{cmd: cmd, out: out, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(process.done)
	}()
	t.Cleanup(process.Kill)
	return process
}

func (p *Process) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Kill ends a server the check left running.
func (p *Process) Kill() {
	if !p.ended() {
		_ = p.cmd.Process.Kill()
	}
	<-p.done
}

// PID is the server's process id, for a check that looks at what it runs.
func (p *Process) PID() int { return p.cmd.Process.Pid }

// Terminate asks the server to stop, as an operator's rollout does.
func (p *Process) Terminate() {
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
}

// Signal sends the process a signal: SIGSTOP holds it where it is, and SIGCONT lets it go on.
func (p *Process) Signal(signal syscall.Signal) error {
	return p.cmd.Process.Signal(signal)
}

// ExitCode waits for the server to end and returns its exit status.
func (p *Process) ExitCode(t *testing.T) int {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(hangBound):
		t.Fatalf("the server did not end within %v; its output:\n%s", hangBound, p.out.String())
	}
	return p.cmd.ProcessState.ExitCode()
}

// Await waits until the server's output matches pattern, and returns the match.
// A server that ends first fails the check with its output.
func (p *Process) Await(t *testing.T, what string, pattern *regexp.Regexp) []string {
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

// Text is a pattern for a line of the server's output, matched as written.
func Text(line string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(line))
}

// Env is the environment a check starts the server with: the test's own
// variables, less any that name Postgres or the server's settings, and the one
// secret the check gives it.
func Env(password string, extra ...string) []string {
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
	env = append(env, "JELLYSCALE_IDENTITY_CLIENT_SECRET="+defaultClientSecret, "JELLYSCALE_IDENTITY_SEAL_KEY="+defaultSealKey)
	return append(env, extra...)
}

// Serve starts the server with env and the configuration at cfg, and returns
// its address once it is ready to answer.
func Serve(t *testing.T, env []string, cfg string) (*Process, string) {
	t.Helper()
	return Build("").Serve(t, env, cfg)
}

// StartServing starts a server on db, configured the way an operator would, and
// returns it with its address.
func StartServing(t *testing.T, db Database) (*Process, string) {
	t.Helper()
	return Serve(t, Env(db.Password), ConfigFile(t, Settings(t, db, "127.0.0.1:0")))
}

// Defaults for the sign-in settings and secrets a configuration needs to start
// (the design's configuration table). They are shape-valid and never
// contacted at start, so a check that signs nobody in starts with them. A check
// that signs someone in replaces them with WithSetting and WithEnv.
const (
	defaultPublicAddress = "http://127.0.0.1:9"
	defaultIssuer        = "http://127.0.0.1:9"
	defaultClientID      = "jellyscale"
	defaultOperatorGroup = "operators"
	defaultClientSecret  = "integration-only-client-secret"
	defaultSealKey       = "wcgUR6TpKCFPYNZd2rsWh5QJp-zbmux-Xp6O1Ox2gVU"
)

// Settings are the lines of a configuration that starts: line 1 is listen,
// lines 2 to 6 the database, and lines 7 to 10 the sign-in provider. TLS is off
// because the test Postgres has none.
func Settings(t *testing.T, db Database, listen string) []string {
	t.Helper()
	host, port := PostgresAddress(t)
	return []string{
		"listen = " + listen,
		"database.host = " + host,
		fmt.Sprintf("database.port = %d", port),
		"database.name = " + db.Name,
		"database.user = " + db.User,
		"database.tls = disable",
		"publicAddress = " + defaultPublicAddress,
		"identity.issuer = " + defaultIssuer,
		"identity.clientId = " + defaultClientID,
		"identity.operatorGroup = " + defaultOperatorGroup,
	}
}

// WithSetting replaces the line that sets key, and fails the check when no line
// sets it, so that a check sets each key once and never repeats one.
func WithSetting(t *testing.T, lines []string, key, value string) []string {
	t.Helper()
	out := slices.Clone(lines)
	for index, line := range out {
		if settingKey(line) == key {
			out[index] = key + " = " + value
			return out
		}
	}
	t.Fatalf("no configuration line sets %s to replace", key)
	return nil
}

// settingKey is the key a configuration line sets, or "" for a line with no "=".
func settingKey(line string) string {
	key, _, _ := strings.Cut(line, "=")
	return strings.TrimSpace(key)
}

// WithEnv replaces the variable name in env, and fails the check when env has none.
func WithEnv(t *testing.T, env []string, name, value string) []string {
	t.Helper()
	out := slices.Clone(env)
	for index, entry := range out {
		if strings.HasPrefix(entry, name+"=") {
			out[index] = name + "=" + value
			return out
		}
	}
	t.Fatalf("no environment variable %s to replace", name)
	return nil
}

// WithoutEnv is env without the variables named.
func WithoutEnv(env []string, names ...string) []string {
	var out []string
	for _, entry := range env {
		if !slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(entry, name+"=") }) {
			out = append(out, entry)
		}
	}
	return out
}

// ConfigFile writes a configuration of lines, and returns its path.
func ConfigFile(t *testing.T, lines []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jellyscale.conf")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func WithLine(lines []string, index int, line string) []string {
	out := slices.Clone(lines)
	out[index] = line
	return out
}

func WithoutLine(lines []string, index int) []string {
	return slices.Delete(slices.Clone(lines), index, index+1)
}

func WithAppended(lines []string, line string) []string {
	return append(slices.Clone(lines), line)
}

// HoldAddress keeps a port taken until the check ends, so a server asked for it
// can't listen there.
func HoldAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().String()
}

// ClosedPort is a port nothing listens on: one that was free a moment ago. It is
// never for a server to listen on, which may find it taken: a server listens on
// port 0, behind an Address where something must name it beforehand.
func ClosedPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

// WaitUntil waits for a state the server or the database reaches on its own.
// Only a hang ends it: the check fails once hangBound passes.
func WaitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(hangBound)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within %v", what, hangBound)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func RandomHex(t *testing.T, size int) string {
	t.Helper()
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buf)
}

// Answer is what the server sent back to one request.
type Answer struct {
	Status int
	Body   []byte
}

// Send makes one request with no credentials. A server that does not answer
// within an app's wait fails the check.
func Send(t *testing.T, method, target string, headers map[string]string) Answer {
	t.Helper()
	request, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	// A redirect is the server's answer; where it points is not this server.
	client := &http.Client{Timeout: appWait, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: no answer within %v: %v", method, target, appWait, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the answer: %v", method, target, err)
	}
	return Answer{Status: response.StatusCode, Body: body}
}

func Get(t *testing.T, base, path string) Answer {
	t.Helper()
	return Send(t, http.MethodGet, base+path, nil)
}

// Document decodes an answer that must be a JSON object, as every answer of
// jellyscale's own is.
func (a Answer) Document(t *testing.T) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(a.Body, &document); err != nil || document == nil {
		t.Fatalf("the answer (status %d) is not a JSON object: %q", a.Status, a.Body)
	}
	return document
}

// SameAnswer checks that two answers have the same status and the same JSON.
func SameAnswer(t *testing.T, label string, got, want Answer) {
	t.Helper()
	if got.Status != want.Status {
		t.Errorf("%s: status %d, want %d", label, got.Status, want.Status)
	}
	gotDocument, wantDocument := got.Document(t), want.Document(t)
	if !reflect.DeepEqual(gotDocument, wantDocument) {
		t.Errorf("%s: answer %v, want %v", label, gotDocument, wantDocument)
	}
}

// Expand replaces the {file} placeholder in each argument with path.
func Expand(args []string, path string) []string {
	out := make([]string, len(args))
	for index, arg := range args {
		out[index] = strings.ReplaceAll(arg, "{file}", path)
	}
	return out
}

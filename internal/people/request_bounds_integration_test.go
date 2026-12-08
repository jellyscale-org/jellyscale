//go:build integration

package people_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// These checks run the server at its stated limits. A wait here only ends a hang,
// at ten times or more what a right build takes.

// stalledBody is a device request whose body never arrives.
const stalledBody = "POST /api/v1/devices HTTP/1.1\r\nHost: server\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n"

// connection is one TCP connection to the server, written byte for byte.
type connection struct {
	net.Conn
	reader *bufio.Reader
}

func dial(t *testing.T, base, send string) connection {
	t.Helper()
	address, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", address.Host, time.Minute)
	if err != nil {
		t.Fatalf("connect to the server: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	opened := connection{Conn: conn, reader: bufio.NewReader(conn)}
	opened.write(t, send)
	return opened
}

func (conn connection) write(t *testing.T, text string) {
	t.Helper()
	if _, err := io.WriteString(conn, text); err != nil {
		t.Fatalf("write to the server: %v", err)
	}
}

// answer reads one HTTP answer from the connection.
func (conn connection) answer(t *testing.T, bound time.Duration) (*http.Response, string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(bound)); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(conn.reader, nil)
	if err != nil {
		t.Fatalf("no answer within %v: %v", bound, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading the answer: %v", err)
	}
	return response, string(body)
}

// wantClosedUnanswered fails unless the server closes the connection having sent
// nothing on it, which is how a connection is dropped to make room.
func (conn connection) wantClosedUnanswered(t *testing.T, label string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	sent, err := io.ReadAll(conn.reader)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("%s: the server did not close the connection to make room", label)
	}
	if len(sent) != 0 {
		t.Fatalf("%s: closed with an answer, so not to make room: %q", label, sent)
	}
}

// wantOpen fails if the server has closed the connection or sent anything on it.
// A connection that is open stays silent however short the wait.
func (conn connection) wantOpen(t *testing.T, label string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.reader.Peek(1); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("%s: the connection is not open and waiting: %v", label, err)
	}
}

// wantServed sends one plain request on the connection and wants it answered.
func (conn connection) wantServed(t *testing.T, label string) {
	t.Helper()
	conn.write(t, "GET /api HTTP/1.1\r\nHost: server\r\n\r\n")
	if response, body := conn.answer(t, time.Minute); response.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d: %s", label, response.StatusCode, body)
	}
}

// connectionBound is the most connections a replica holds at once.
const connectionBound = 1024

// stall opens count connections that each leave a request unfinished, oldest first.
func stall(t *testing.T, base string, count int) []connection {
	t.Helper()
	held := make([]connection, count)
	for index := range held {
		held[index] = dial(t, base, stalledBody)
	}
	return held
}

// A full replica makes room for each newcomer by dropping the oldest unfinished
// request, so two honest connections that arrive back to back both get in.
func TestAFullReplicaDropsTheOldestUnfinishedRequestAndNeverTheNewcomer(t *testing.T) {
	t.Parallel()
	_, process, base := plainServer(t)
	stalled := stall(t, base, connectionBound)
	stalled[0].wantOpen(t, "the oldest of exactly the bound")
	first := dial(t, base, "")
	second := dial(t, base, "")
	stalled[0].wantClosedUnanswered(t, "the oldest unfinished request")
	stalled[1].wantClosedUnanswered(t, "the next oldest")
	for _, index := range []int{2, 3, connectionBound - 1} {
		stalled[index].wantOpen(t, fmt.Sprintf("unfinished request %d", index))
	}
	second.wantServed(t, "the second honest connection")
	first.wantServed(t, "the first honest connection")
	awaitCounted(t, process, countedFailure("the connection bound was reached", "api"))
}

// A connection doing nothing between requests goes first, even when an
// unfinished request is older.
func TestAFullReplicaDropsAnIdleConnectionBeforeAnOlderRequest(t *testing.T) {
	_, _, base := plainServer(t)
	older := dial(t, base, stalledBody)
	idle := dial(t, base, "")
	idle.wantServed(t, "the connection that then idles")
	others := stall(t, base, connectionBound-2)
	newcomer := dial(t, base, "")
	idle.wantClosedUnanswered(t, "the idle connection")
	older.wantOpen(t, "the older unfinished request")
	others[0].wantOpen(t, "a younger unfinished request")
	newcomer.wantServed(t, "the newcomer")
}

// A connection's age counts from the request it is on, not from when it was
// opened.
func TestAReusedConnectionIsAsYoungAsItsNewRequest(t *testing.T) {
	_, _, base := plainServer(t)
	reused := dial(t, base, "")
	reused.wantServed(t, "the first request")
	others := stall(t, base, connectionBound-1)
	reused.beginStalled(t)
	newcomer := dial(t, base, "")
	others[0].wantClosedUnanswered(t, "the oldest request")
	reused.wantOpen(t, "the reused connection's new request")
	newcomer.wantServed(t, "the newcomer")
}

// plainServer is an in-process replica with no sign-in provider to reach.
func plainServer(t *testing.T) (servertest.Database, apiServer, string) {
	t.Helper()
	db := servertest.NewDatabase(t)
	lines := servertest.Settings(t, db, "127.0.0.1:0")
	deploy := &deployment{t: t, db: db, env: servertest.Env(db.Password), lines: lines, config: servertest.ConfigFile(t, lines)}
	base, rep := deploy.serveInProcess(deploy.config, false)
	return db, rep, base
}

// lockIn begins a transaction of the check's own on the deployment's database,
// runs statement in it, and returns how many other sessions it blocks and its
// end.
func lockIn(t *testing.T, deploy *deployment, statement string) (blocked func() int, release func()) {
	t.Helper()
	pid, release := holdLock(t, deploy, statement)
	blocked = func() int {
		return deploy.count(fmt.Sprintf("select count(*)::text from pg_stat_activity where %d = any(pg_blocking_pids(pid))", pid))
	}
	return blocked, release
}

// queueIn is lockIn counting every session waiting on its lock, those queued
// behind another waiter included: pg_blocking_pids names direct blockers only.
func queueIn(t *testing.T, deploy *deployment, statement string) (queued func() int, release func()) {
	t.Helper()
	pid, release := holdLock(t, deploy, statement)
	queued = func() int {
		return deploy.count(fmt.Sprintf(`with recursive queued(pid) as (
			select pid from pg_stat_activity where %d = any(pg_blocking_pids(pid))
			union
			select waiting.pid from pg_stat_activity waiting join queued on queued.pid = any(pg_blocking_pids(waiting.pid))
		) select count(*)::text from queued`, pid))
	}
	return queued, release
}

// holdLock runs statement in a transaction left open until release, and returns
// the holding session's pid.
func holdLock(t *testing.T, deploy *deployment, statement string) (pid uint32, release func()) {
	t.Helper()
	holder := servertest.Connect(t, deploy.db.Name)
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	transaction, err := holder.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(context.Background(), statement); err != nil {
		t.Fatal(err)
	}
	return holder.PgConn().PID(), func() {
		if err := transaction.Rollback(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// A signed-in request already verified is not dropped to make room, however old.
func TestAFullReplicaNeverDropsAVerifiedRequest(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	deploy.serve()
	credential := issuer.signInAsSubject(t, deploy.publicAddress, "verified-viewer", "first", nil)
	// A replica of its own, so that it holds only the connections opened here.
	base, _ := deploy.replica()
	deploy.holdPeriodicChecks()
	// The sign-out is verified, then waits for the account the check holds.
	blocked, release := lockIn(t, deploy, "select 1 from accounts for update")
	verified := dial(t, base, "POST /api/v1/sign-out HTTP/1.1\r\nHost: server\r\nAuthorization: Bearer "+credential+"\r\nContent-Length: 0\r\n\r\n")
	servertest.WaitUntil(t, "the verified request to wait for the account", func() bool { return blocked() == 1 })
	stalled := stall(t, base, connectionBound-1)
	first, second := dial(t, base, ""), dial(t, base, "")
	stalled[0].wantClosedUnanswered(t, "the oldest unfinished request")
	stalled[1].wantClosedUnanswered(t, "the next oldest")
	verified.wantOpen(t, "the older verified request")
	first.wantServed(t, "the first newcomer")
	second.wantServed(t, "the second newcomer")
	release()
	if response, body := verified.answer(t, time.Minute); response.StatusCode != http.StatusNoContent {
		t.Fatalf("the verified request: status %d, want 204: %s", response.StatusCode, body)
	}
}

// A request whose body does not arrive in time is told so, to try again, and the
// operator hears of it.
func TestARequestThatArrivesTooSlowlyIsAnsweredAndLogged(t *testing.T) {
	t.Parallel()
	_, process, base := plainServer(t)
	slow := dial(t, base, stalledBody+`{"code":`)
	response, body := slow.answer(t, 150*time.Second)
	if response.StatusCode != http.StatusRequestTimeout || !strings.Contains(body, `"reason":"request-timed-out"`) ||
		!strings.Contains(body, `"action":"retry"`) || !strings.Contains(body, `"service":"jellyscale"`) {
		t.Fatalf("a body that never arrives: status %d, want 408 request-timed-out to retry: %s", response.StatusCode, body)
	}
	if _, err := slow.reader.ReadByte(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection stayed open after the timeout: %v", err)
	}
	wantPublished(t, base, "/api/{version}/devices", "post", "request-timed-out", http.StatusRequestTimeout, "retry")
	awaitCounted(t, process, countedFailure("a request timed out", "createDevice"))
}

// A request whose headers never finish is closed, and the operator hears of it.
func TestHeadersThatNeverFinishAreClosedAndLogged(t *testing.T) {
	t.Parallel()
	_, process, base := plainServer(t)
	slow := dial(t, base, "GET /api HTTP/1.1\r\nHost: server\r\nX-Slow: ")
	if err := slow.SetReadDeadline(time.Now().Add(100 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(slow.reader); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("headers that never finish were not closed")
	}
	awaitCounted(t, process, countedFailure("a request header timed out", "api"))
}

// A caller that takes no answer is not written to for ever: the write times out,
// the connection is closed and the operator hears of it.
func TestAnAnswerNobodyReadsTimesOutAndIsLogged(t *testing.T) {
	t.Parallel()
	_, process, base := plainServer(t)
	deaf := dial(t, base, "")
	tcp, ok := deaf.Conn.(*net.TCPConn)
	if !ok {
		t.Fatal("not a TCP connection")
	}
	if err := tcp.SetReadBuffer(4 << 10); err != nil {
		t.Fatal(err)
	}
	// Far more answers than any socket buffer holds, none of them read.
	requests := strings.Repeat("GET /api/v1/contract HTTP/1.1\r\nHost: server\r\n\r\n", 2000)
	go func() { _, _ = io.WriteString(deaf, requests) }()
	awaitCounted(t, process, countedFailure("a response write timed out", "api"))
	if err := deaf.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, deaf.reader); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection whose write timed out is still open")
	}
}

// headers is a request whose request line and headers take about size bytes.
func headers(size int) string {
	return "GET /api HTTP/1.1\r\nHost: server\r\nX-Padding: " + strings.Repeat("a", size-48) + "\r\n\r\n"
}

// Headers past the stated ceiling are refused, on a new connection and on one
// used again; headers under the limit are served on both.
func TestOversizedHeadersAreRefused(t *testing.T) {
	_, _, base := plainServer(t)
	rows := []struct {
		name   string
		reused bool
		size   int
		want   int
	}{
		{"under the limit", false, 26 << 10, http.StatusOK},
		{"under the limit, reused", true, 26 << 10, http.StatusOK},
		{"over the ceiling", false, 33 << 10, http.StatusRequestHeaderFieldsTooLarge},
		{"over the ceiling, reused", true, 37 << 10, http.StatusRequestHeaderFieldsTooLarge},
	}
	for _, row := range rows {
		conn := dial(t, base, "")
		if row.reused {
			conn.wantServed(t, row.name)
		}
		conn.write(t, headers(row.size))
		if response, _ := conn.answer(t, time.Minute); response.StatusCode != row.want {
			t.Fatalf("%s (%d bytes): status %d, want %d", row.name, row.size, response.StatusCode, row.want)
		}
	}
}

// A device request's body is at most 4 KiB, whatever it begins with.
func TestADeviceRequestOverItsBodyLimitIsRefused(t *testing.T) {
	_, _, base := plainServer(t)
	body := fmt.Sprintf(`{"code":%q,"verifier":%q}`, randomToken(t, 32), randomToken(t, 32)) + strings.Repeat(" ", 4096)
	conn := dial(t, base, fmt.Sprintf("POST /api/v1/devices HTTP/1.1\r\nHost: server\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body))
	response, answer := conn.answer(t, time.Minute)
	if response.StatusCode != http.StatusBadRequest || !strings.Contains(answer, `"reason":"invalid-request"`) {
		t.Fatalf("a body of %d bytes: status %d, want 400 invalid-request: %s", len(body), response.StatusCode, answer)
	}
}

// Device requests take only a few database places at once, none while their body
// is still arriving: with those places taken another is told to try again and
// the operator is told, while signed-in viewers are served.
func TestDeviceRequestsTakeFewDatabasePlacesAndLeaveViewersServed(t *testing.T) {
	t.Parallel()
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, process := deploy.serve()
	viewer := issuer.signInAsSubject(t, base, "steady-viewer", "first", nil)
	stall(t, base, 8)
	// A device is made while eight bodies are still arriving.
	issuer.signInAsSubject(t, base, "second-viewer", "second", nil)

	deploy.holdPeriodicChecks()
	// Every device request's transaction reads the codes, which the check holds.
	blocked, release := lockIn(t, deploy, "lock table sign_in_codes in access exclusive mode")
	request := func() <-chan inFlight {
		answers := make(chan inFlight, 1)
		code, verifier := randomToken(t, 32), randomToken(t, 32)
		go func() {
			status, body, err := postDevice(base, code, verifier)
			reason, _ := body["reason"].(string)
			action, _ := body["action"].(string)
			answers <- inFlight{answer: reply{status: status, body: []byte(reason + " " + action)}, err: err}
		}()
		return answers
	}
	holding := []<-chan inFlight{request(), request(), request(), request()}
	servertest.WaitUntil(t, "four device requests to hold database places", func() bool { return blocked() == 4 })
	over := awaitAnswer(t, "a fifth device request", request())
	if over.status != http.StatusTooManyRequests || string(over.body) != "too-busy retry" {
		t.Fatalf("a fifth device request: status %d %q, want 429 too-busy retry", over.status, over.body)
	}
	if got := me(t, base, viewer); got.status != http.StatusOK {
		t.Fatalf("a signed-in viewer while the device places are taken: status %d: %s", got.status, got.body)
	}
	release()
	for _, answers := range holding {
		if got := awaitAnswer(t, "a held device request", answers); got.status != http.StatusUnauthorized {
			t.Fatalf("a held device request with a made-up code: status %d %q, want 401", got.status, got.body)
		}
	}
	wantPublished(t, base, "/api/{version}/devices", "post", "too-busy", http.StatusTooManyRequests, "retry")
	awaitCounted(t, process, countedFailure("the sign-in request bound was reached", "createDevice"))
}

// A value that can't be a credential is refused without asking the database:
// refused as not signed in while the database is away, when a value shaped like
// a credential can't be judged.
func TestAValueThatCantBeACredentialNeedsNoDatabase(t *testing.T) {
	deploy := newFakeDeployment(t, newFakeProvider(t))
	base, proxy := deploy.servePublicThroughProxy()
	proxy.Away()
	t.Cleanup(proxy.Back)
	wantRefusal(t, "a credential's shape with the database away", me(t, base, randomToken(t, 32)), http.StatusServiceUnavailable, "unavailable", "retry")
	right := randomToken(t, 32)
	for name, value := range map[string]string{
		"short": "short", "one character short": right[1:], "one character long": right + "a",
		"a character outside": right[1:] + "+", "padded": right[1:] + "=", "very long": strings.Repeat("a", 4000),
	} {
		wantRefusal(t, name, me(t, base, value), http.StatusUnauthorized, "not-signed-in", "sign-in")
	}
}

// A phone on a weak connection still signs in, its requests arriving in pieces
// with pauses well inside the limits, while others hold requests open. The
// pauses run at the production limits: four of the ten seconds for a request's
// headers, and six of the fifteen for a whole request.
func TestAPhoneOnAWeakConnectionSignsIn(t *testing.T) {
	t.Parallel()
	const pause = 2 * time.Second
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	stall(t, base, 200)

	ph := newPhone(t, base)
	line := "GET /api/v1/sign-in?app=android-mobile&challenge=" + ph.challenge() + "&state=" + ph.appState + " HTTP/1.1\r\n"
	opening := dial(t, base, line[:20])
	time.Sleep(pause)
	opening.write(t, line[20:])
	time.Sleep(pause)
	opening.write(t, "Host: "+strings.TrimPrefix(base, "http://")+"\r\n\r\n")
	start, _ := opening.answer(t, time.Minute)
	authorize, err := url.Parse(start.Header.Get("Location"))
	if err != nil || len(start.Cookies()) != 1 {
		t.Fatalf("a slow sign-in start: status %d, error %v", start.StatusCode, err)
	}
	begun := attempt{ph: ph, state: authorize.Query().Get("state"), nonce: authorize.Query().Get("nonce"),
		cookie: start.Cookies()[0].Name + "=" + start.Cookies()[0].Value}
	issuer.on("weak", issuer.grants("weak", issuer.claimsFor("weak-phone", begun.nonce, nil)))
	code := codeOf(t, begun.returnWith(t, base, "weak"))

	body := fmt.Sprintf(`{"code":%q,"verifier":%q}`, code, ph.verifier)
	head := fmt.Sprintf("POST /api/v1/devices HTTP/1.1\r\nHost: server\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", len(body))
	posting := dial(t, base, head[:30])
	time.Sleep(pause)
	posting.write(t, head[30:]+body[:20])
	time.Sleep(2 * pause)
	posting.write(t, body[20:])
	if response, answer := posting.answer(t, time.Minute); response.StatusCode != http.StatusCreated {
		t.Fatalf("a slow device request: status %d, want 201: %s", response.StatusCode, answer)
	}
}

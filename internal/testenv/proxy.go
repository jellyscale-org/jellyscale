package testenv

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DBProxy stands between a process and the test Postgres, so a test can make
// the database go away the way a Kubernetes switchover or a restart does: every
// connection ended on both sides, and new ones either accepted at once (a
// switchover seen through a Service) or refused for as long as the test says
// (a restart). Postgres itself keeps running and the test reads it directly,
// so what the outage did to the rows can be looked at while it lasts.
//
// A refused connection is accepted and closed at once, which pgx reports as the
// server closing the connection during startup; a socket that is not listening
// at all would be reported differently by the kernel and the same by the code.
type DBProxy struct {
	ln     net.Listener
	target string
	dsn    string
	name   string // The application_name of every session that came through the proxy.

	mu       sync.Mutex
	refuse   bool
	refused  int
	conns    map[net.Conn]struct{}
	accepts  int
	delay    time.Duration // A round trip through the proxy takes this much longer, half in each direction.
	received int64         // Bytes Postgres sent to its clients.
	held     bool          // Hold: nothing is passed on in either direction.
	release  chan struct{} // Closed by Release, which is when a held pipe goes on.
	trip     []byte        // When a statement holds this, the connections end instead of passing it on.
	tripped  chan struct{} // Closed when they did.

	stmt *statementHook // Armed by OnStatement.

	gate       func(sent []byte) bool // Armed by HoldStatement / HoldStatements: statements kept from Postgres.
	gateUntil  chan struct{}
	gateKeep   bool
	gateOnHold func()

	servers map[net.Conn]struct{} // Our side of each connection to Postgres.
	quiet   bool                  // CutServers was called: a closed server side no longer closes the client's.

	statements []string     // The SQL of every Query and Parse a client sent, in the order the proxy saw them.
	binds      []bindRecord // Extended-protocol Bind payloads paired with the preceding statement.
}

// statementHook is a pair of steps around one statement, see OnStatement.
type statementHook struct {
	match         func(sent []byte) bool
	before, after func()
	server        net.Conn // The server side of the connection the statement came on, once it has.
	done          chan struct{}
}

// NewDBProxy listens on a port of its own and forwards to the database of dsn.
func NewDBProxy(t *testing.T, dsn string) *DBProxy {
	t.Helper()
	NoWorkersLeft(t, dsn) // Before the proxy's own cleanup, which keeps sessions open until it runs.
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &DBProxy{ln: ln, target: u.Host, conns: map[net.Conn]struct{}{}, servers: map[net.Conn]struct{}{}}
	u.Host = ln.Addr().String()
	// Postgres sees the proxy's own address or a NAT'd port as the client, so the
	// sessions are told apart by the name they give themselves.
	p.name = "dbproxy-" + u.Port()
	q := u.Query()
	q.Set("application_name", p.name)
	u.RawQuery = q.Encode()
	p.dsn = u.String()
	go p.accept()
	t.Cleanup(func() {
		ln.Close()
		p.Sever()
	})
	return p
}

// DSN is the database URL that goes through the proxy.
func (p *DBProxy) DSN() string { return p.dsn }

// Name is the application_name of every session that came through the proxy,
// by which a test finds them in pg_stat_activity.
func (p *DBProxy) Name() string { return p.name }

// Addr is the host:port the proxy listens on.
func (p *DBProxy) Addr() string { return p.ln.Addr().String() }

// Away ends every connection and refuses new ones until Back.
func (p *DBProxy) Away() {
	p.mu.Lock()
	p.refuse = true
	p.mu.Unlock()
	p.Sever()
}

// Back accepts connections again.
func (p *DBProxy) Back() {
	p.mu.Lock()
	p.refuse = false
	p.mu.Unlock()
}

// Delay makes every round trip through the proxy take d longer from now on, on
// the connections that stand and the ones made later: what a congested network
// or an overloaded database does, where nothing is refused and nothing ends. d
// is split between the two directions, and zero ends the delay. Postgres is not
// slowed: the test reads it directly, so what the delay did to the rows can be
// looked at while it lasts.
func (p *DBProxy) Delay(d time.Duration) {
	p.mu.Lock()
	p.delay = d
	p.mu.Unlock()
}

// Hold keeps every connection open and passes nothing on in either direction,
// on the connections that stand and the ones made later, until Release: what a
// database or a network that has stopped answering does, where nothing is
// refused and nothing ends. What was sent meanwhile is passed on, in order,
// when Release comes. Postgres runs on and the test reads it directly, so what
// the process did while it was cut off can be looked at while it lasts. Hold
// may be called from the step of OnStatement that runs before a statement, which
// then does not reach Postgres.
func (p *DBProxy) Hold() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.held {
		p.held, p.release = true, make(chan struct{})
	}
}

// Release lets what Hold kept go on.
func (p *DBProxy) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held {
		p.held = false
		close(p.release)
	}
}

// waitHeld returns once the proxy is not held.
func (p *DBProxy) waitHeld() {
	p.mu.Lock()
	release := p.release
	if !p.held {
		release = nil
	}
	p.mu.Unlock()
	if release != nil {
		<-release
	}
}

// CutServers ends Postgres's side of every connection and tells the clients
// nothing: their sockets stay open and answer nothing, as with a pooler that
// recycled the server connection or a backend Postgres dropped on its
// keepalives. A session advisory lock goes with the backend while the client
// still holds the connection. Connections made later are cut the same way when
// their server side ends.
func (p *DBProxy) CutServers() {
	p.mu.Lock()
	p.quiet = true
	servers := p.servers
	p.servers = map[net.Conn]struct{}{}
	p.mu.Unlock()
	for c := range servers {
		c.Close()
	}
}

// Refuse sets whether new connections are accepted and closed at once, with
// the ones that stand left alone (Away also ends those).
func (p *DBProxy) Refuse(on bool) {
	p.mu.Lock()
	p.refuse = on
	p.mu.Unlock()
}

// Sever ends every connection, on both sides, and leaves the proxy accepting
// whatever it accepted before: a switchover, where the old primary's
// connections all end and the Service points at the new one at once.
func (p *DBProxy) Sever() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		c.Close()
	}
	p.conns = map[net.Conn]struct{}{}
}

// Terminate has Postgres itself end every backend that came through the proxy,
// by pg_terminate_backend run on pool (which must not go through the proxy). Sessions are
// found by the application_name the DSN gives them, which a DSN derived from it
// (a worker's liveness connection) keeps. The
// client is told what a switchover or a fast shutdown tells it: a FATAL message,
// SQLSTATE 57P01 (admin_shutdown), to the statement that runs or the next one,
// where Sever only closes the socket and the client sees EOF. Code that
// recognises "Postgres is away" by connection errors alone fails on this one.
// It returns how many backends it ended.
func (p *DBProxy) Terminate(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	rows, err := pool.Query(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = $1 AND pid <> pg_backend_pid()", p.name)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

// SeverOn arms the proxy once: the first statement a client sends that contains
// text is not passed on, and every connection ends instead, so the statement
// fails as one does when the server goes away while it runs. The channel is
// closed when that has happened.
func (p *DBProxy) SeverOn(text string) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.trip, p.tripped = []byte(text), make(chan struct{})
	return p.tripped
}

// OnStatement runs before once, just before the first statement a client sends
// for which match is true goes on to Postgres, and after once Postgres has
// answered it, just before the answer goes on to the client. Postgres runs the
// statement between the two, so what before changed is what the statement
// saw, and what after waits for (a pause, a SIGSTOP of the client, an
// Away or a Sever) is what the client lives through between asking and
// being answered. Both run on the proxy's own goroutines and block the
// connection while they do. The channel is closed when after has returned.
// Needs a client that sends each statement's text (a statement cache sends it once).
func (p *DBProxy) OnStatement(match func(sent []byte) bool, before, after func()) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stmt = &statementHook{match: match, before: before, after: after, done: make(chan struct{})}
	return p.stmt.done
}

// HoldStatement keeps the first statement for which match is true from reaching Postgres, on its connection only,
// until the returned release is called (once or more). It is armed beside OnStatement's hook, which it does not
// replace, so a test holds one statement of a client while the answer to another is what it waits for. A client
// that sent the statement before the call is not held.
func (p *DBProxy) HoldStatement(match func(sent []byte) bool) (release func()) {
	until := make(chan struct{})
	p.mu.Lock()
	p.gate, p.gateUntil, p.gateKeep, p.gateOnHold = match, until, false, nil
	p.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(until) }) }
}

// HoldStatements keeps every statement for which match is true from reaching Postgres,
// on its connection only, until release is called. onHold, when non-nil, is called each
// time a statement enters the hold.
func (p *DBProxy) HoldStatements(match func(sent []byte) bool, onHold func()) (release func()) {
	until := make(chan struct{})
	p.mu.Lock()
	p.gate, p.gateUntil, p.gateKeep, p.gateOnHold = match, until, true, onHold
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if p.gateUntil == until {
				p.gate, p.gateKeep, p.gateOnHold = nil, false, nil
			}
			p.mu.Unlock()
			close(until)
		})
	}
}

// holdGate waits where HoldStatement or HoldStatements says, if sent is matched.
func (p *DBProxy) holdGate(sent []byte) {
	p.mu.Lock()
	match, until, keep, onHold := p.gate, p.gateUntil, p.gateKeep, p.gateOnHold
	if match == nil || !match(sent) {
		p.mu.Unlock()
		return
	}
	if !keep {
		p.gate = nil
	}
	p.mu.Unlock()
	if onHold != nil {
		onHold()
	}
	<-until
}

// Accepted counts the connections the proxy let through, for a test that must
// know whether a process tried again.
func (p *DBProxy) Accepted() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accepts
}

// Received counts the bytes Postgres has sent through the proxy to its clients,
// for a test of what a process reads.
func (p *DBProxy) Received() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.received
}

// Refused counts how many client connections the proxy rejected while Away or
// Refuse was active.
func (p *DBProxy) Refused() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refused
}

// CountBinds counts extended-protocol Bind messages whose preceding statement
// contains sqlSubstr and whose raw Bind payload contains paramSubstr. Clients
// should connect with default_query_exec_mode=exec so each execution sends Parse
// before Bind.
func (p *DBProxy) CountBinds(sqlSubstr string, paramSubstr []byte) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, b := range p.binds {
		if bytes.Contains([]byte(b.sql), []byte(sqlSubstr)) && bytes.Contains(b.payload, paramSubstr) {
			n++
		}
	}
	return n
}

func (p *DBProxy) accept() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		refused := p.refuse
		if refused {
			p.refused++
		}
		p.mu.Unlock()
		if refused {
			client.Close()
			continue
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			client.Close()
			continue
		}
		p.mu.Lock()
		p.accepts++
		p.conns[client], p.conns[server] = struct{}{}, struct{}{}
		p.servers[server] = struct{}{}
		p.mu.Unlock()
		go p.pipe(server, client, true)
		go p.pipe(client, server, false)
	}
}

// pipe copies until either side ends, then ends both.
func (p *DBProxy) pipe(dst, src net.Conn, fromClient bool) {
	buf := make([]byte, 32<<10)
	var seen frontend
	for {
		n, err := src.Read(buf)
		if n > 0 && fromClient {
			sqls, binds := seen.feed(buf[:n])
			if len(sqls) > 0 || len(binds) > 0 {
				p.mu.Lock()
				p.statements = append(p.statements, sqls...)
				p.binds = append(p.binds, binds...)
				p.mu.Unlock()
			}
		}
		if n > 0 && fromClient && p.tripOn(buf[:n]) {
			break
		}
		if n > 0 && fromClient {
			p.beforeStatement(dst, buf[:n])
			p.holdGate(buf[:n])
		}
		if n > 0 && !fromClient {
			p.afterStatement(src)
		}
		if n > 0 && !fromClient {
			p.mu.Lock()
			p.received += int64(n)
			p.mu.Unlock()
		}
		if n > 0 {
			p.mu.Lock()
			wait := p.delay / 2
			p.mu.Unlock()
			time.Sleep(wait)
		}
		if n > 0 {
			p.waitHeld()
			if _, werr := dst.Write(buf[:n]); werr != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	p.mu.Lock()
	quiet := p.quiet && !fromClient // The server's side ended and the client's is to stay open.
	p.mu.Unlock()
	if !quiet {
		dst.Close()
	}
	src.Close()
}

// tripOn ends every connection if the armed text is in what a client sent.
func (p *DBProxy) tripOn(sent []byte) bool {
	p.mu.Lock()
	if p.trip == nil || !bytes.Contains(sent, p.trip) {
		p.mu.Unlock()
		return false
	}
	tripped := p.tripped
	p.trip, p.tripped = nil, nil
	p.mu.Unlock()
	p.Sever()
	close(tripped)
	return true
}

// beforeStatement runs the armed hook's before step if sent is the statement it waits for.
func (p *DBProxy) beforeStatement(server net.Conn, sent []byte) {
	p.mu.Lock()
	h := p.stmt
	if h == nil || h.server != nil || !h.match(sent) {
		p.mu.Unlock()
		return
	}
	h.server = server
	p.mu.Unlock()
	if h.before != nil {
		h.before()
	}
}

// afterStatement runs the armed hook's after step when the first answer comes from the connection the statement went on.
func (p *DBProxy) afterStatement(server net.Conn) {
	p.mu.Lock()
	h := p.stmt
	if h == nil || h.server != server {
		p.mu.Unlock()
		return
	}
	p.stmt = nil
	p.mu.Unlock()
	if h.after != nil {
		h.after()
	}
	close(h.done)
}

// Statements is the SQL text of every statement (a simple Query, or the Parse
// of an extended one) that clients have sent through the proxy, in the order it
// saw them: what a test reads to say which statements a process sent on which
// connection. A client that prepares a statement once and then only binds it
// sends its text once, so the check connects with default_query_exec_mode=exec,
// which sends it every time.
func (p *DBProxy) Statements() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.statements...)
}

// bindRecord pairs a Bind message payload with the last SQL statement parsed on
// the same connection.
type bindRecord struct {
	sql     string
	payload []byte
}

// frontend reads the messages a Postgres client sends and returns the SQL of
// the ones that carry any, along with Bind payloads paired to the preceding Parse.
// A message is cut wherever the network cut it, so what is not yet whole waits
// for the next read.
type frontend struct {
	buf     []byte
	started bool   // The startup message has gone by; every later message has a type byte.
	lastSQL string // Most recent Parse query text on this connection.
}

func (f *frontend) feed(data []byte) (sql []string, binds []bindRecord) {
	f.buf = append(f.buf, data...)
	for {
		head := 0 // The type byte, absent before the startup message.
		if f.started {
			head = 1
		}
		if len(f.buf) < head+4 {
			return sql, binds
		}
		size := int(binary.BigEndian.Uint32(f.buf[head:]))
		if size < 4 || len(f.buf) < head+size {
			if size < 4 {
				f.buf = nil // Not a protocol this reads (a TLS stream): give up on the connection.
			}
			return sql, binds
		}
		body := f.buf[head+4 : head+size]
		switch {
		case !f.started:
			// The SSL request is a message of its own, and the startup message follows it.
			if len(body) >= 4 && binary.BigEndian.Uint32(body) != 80877103 {
				f.started = true
			}
		case f.buf[0] == 'Q':
			q := string(bytes.TrimRight(body, "\x00"))
			f.lastSQL = q
			sql = append(sql, q)
		case f.buf[0] == 'P':
			// A name and then the query, each ended by a zero byte.
			if i := bytes.IndexByte(body, 0); i >= 0 {
				if j := bytes.IndexByte(body[i+1:], 0); j >= 0 {
					q := string(body[i+1 : i+1+j])
					f.lastSQL = q
					sql = append(sql, q)
				}
			}
		case f.buf[0] == 'B':
			binds = append(binds, bindRecord{sql: f.lastSQL, payload: append([]byte(nil), body...)})
		}
		f.buf = f.buf[head+size:]
	}
}

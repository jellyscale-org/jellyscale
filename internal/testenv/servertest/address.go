package servertest

import (
	"io"
	"net"
	"strings"
	"sync"
	"testing"
)

// Address is a loopback address a check holds from its start to its end, for a
// configuration that names where the server is reached before one runs, as
// publicAddress does. It passes each connection on to the server it last
// started, which listens on a port of its own choosing: a port picked, closed
// and given to a server later can be taken by something else meanwhile.
// Connections may reach the server in another order than they were opened in, so
// a check of which connection the server drops uses the server's own address.
type Address struct {
	URL string // For example http://127.0.0.1:41234.

	mu     sync.Mutex
	server *Process
	alive  func() bool
	listen string // Where that server listens.
}

// HoldPublicAddress listens at a free address until the check ends.
func HoldPublicAddress(t *testing.T) *Address {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	address := &Address{URL: "http://" + listener.Addr().String()}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go address.forward(client)
		}
	}()
	return address
}

// Serve is Serve, with the server reached at this address from then on. It
// returns the address in place of the server's own. cfg listens on port 0.
func (address *Address) Serve(t *testing.T, env []string, cfg string) (*Process, string) {
	t.Helper()
	process, base := Serve(t, env, cfg)
	address.mu.Lock()
	defer address.mu.Unlock()
	address.server, address.alive, address.listen = process, nil, strings.TrimPrefix(base, "http://")
	return process, address.URL
}

// Point directs incoming connections to an in-process listener while alive reports true.
func (address *Address) Point(listen string, alive func() bool) {
	address.mu.Lock()
	defer address.mu.Unlock()
	address.server, address.alive, address.listen = nil, alive, listen
}

// forward joins client to the server. With none running, the connection ends at
// once: an ended server's port may by now be another's.
func (address *Address) forward(client net.Conn) {
	defer client.Close()
	address.mu.Lock()
	process, alive, listen := address.server, address.alive, address.listen
	address.mu.Unlock()
	if (process == nil || process.ended()) && (alive == nil || !alive()) {
		return
	}
	server, err := net.Dial("tcp", listen)
	if err != nil {
		return
	}
	defer server.Close()
	sent := make(chan struct{})
	go func() {
		passOn(server, client)
		close(sent)
	}()
	passOn(client, server)
	<-sent
}

// passOn copies until from ends, then ends what is sent to to, which leaves the
// other direction open as the two ends would have it.
func passOn(to, from net.Conn) {
	_, _ = io.Copy(to, from)
	if half, ok := to.(*net.TCPConn); ok {
		_ = half.CloseWrite()
	}
}

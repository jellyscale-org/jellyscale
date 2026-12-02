package browsertest

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Front is the address a browser reaches the server at, as an operator's proxy
// would make it: HTTPS with a certificate made for the run, and plain HTTP on
// another port, both on localhost, which a WebAuthn relying party can be and an
// IP address cannot. It forwards what it has no page for to the server with the
// Host header rewritten to the server's own address, as a proxy does that does
// not pass the host on.
type Front struct {
	HTTPS string // For example https://localhost:41234.
	HTTP  string // For example http://localhost:41235.

	mu       sync.Mutex
	pages    map[string]string
	upstream *httputil.ReverseProxy
}

// NewFront listens on a free port for HTTPS and another for HTTP, until the check ends.
func NewFront(t *testing.T) *Front {
	t.Helper()
	front := &Front{pages: map[string]string{}}
	secure := listenOnLocalhost(t)
	plain := listenOnLocalhost(t)
	front.HTTPS = "https://localhost:" + portOf(secure)
	front.HTTP = "http://localhost:" + portOf(plain)
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{localhostCertificate(t)}, MinVersion: tls.VersionTLS12}
	serve(t, &http.Server{Handler: front, ReadHeaderTimeout: 10 * time.Second}, tls.NewListener(secure, tlsConfig))
	serve(t, &http.Server{Handler: front, ReadHeaderTimeout: 10 * time.Second}, plain)
	return front
}

// Page makes the front answer a path with html, in place of the server.
func (front *Front) Page(path, html string) {
	front.mu.Lock()
	defer front.mu.Unlock()
	front.pages[path] = html
}

// Forward sends everything that is not a page to the server at address.
func (front *Front) Forward(t *testing.T, address string) {
	t.Helper()
	target, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	reverse := httputil.NewSingleHostReverseProxy(target)
	director := reverse.Director
	reverse.Director = func(request *http.Request) {
		director(request)
		request.Host = target.Host
	}
	front.mu.Lock()
	defer front.mu.Unlock()
	front.upstream = reverse
}

// ServeHTTP implements http.Handler.
func (front *Front) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	front.mu.Lock()
	page, isPage := front.pages[request.URL.Path]
	upstream := front.upstream
	front.mu.Unlock()
	if isPage {
		writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(writer, page)
		return
	}
	if upstream == nil {
		http.Error(writer, "no server behind the proxy", http.StatusBadGateway)
		return
	}
	upstream.ServeHTTP(writer, request)
}

func listenOnLocalhost(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

func portOf(listener net.Listener) string {
	return strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
}

func serve(t *testing.T, server *http.Server, listener net.Listener) {
	t.Helper()
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

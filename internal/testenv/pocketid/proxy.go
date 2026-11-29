package pocketid

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Request is one request the provider received from the server.
type Request struct {
	Method string
	Path   string
}

// Proxy is the address in front of PocketID. It runs on a free port of the
// loopback interface, so its address is known before the container starts.
type Proxy struct {
	URL    string
	server *http.Server
	target atomic.Pointer[httputil.ReverseProxy]
	down   atomic.Bool
	mu     sync.Mutex
	seen   []Request
}

func newProxy(t *testing.T) *Proxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	proxy := &Proxy{URL: "http://localhost:" + strconv.Itoa(port)}
	proxy.server = &http.Server{Handler: proxy, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = proxy.server.Serve(listener) }()
	t.Cleanup(func() { _ = proxy.server.Close() })
	return proxy
}

// SetTarget sends what the proxy receives to the container at target.
func (proxy *Proxy) SetTarget(t *testing.T, target string) {
	t.Helper()
	parsed, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	reverse := httputil.NewSingleHostReverseProxy(parsed)
	// A new connection to the container each time: a reused one that it has closed fails the request.
	reverse.Transport = &http.Transport{DisableKeepAlives: true}
	proxy.target.Store(reverse)
}

// Down makes the provider unreachable: each request is cut before any answer,
// as an outage or a broken network path does.
func (proxy *Proxy) Down(on bool) {
	proxy.down.Store(on)
}

// Requests returns the requests the provider received from the server, in order.
func (proxy *Proxy) Requests() []Request {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return slices.Clone(proxy.seen)
}

// ServeHTTP implements http.Handler.
func (proxy *Proxy) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if agent := request.UserAgent(); agent != toolAgent && agent != personAgent {
		proxy.mu.Lock()
		proxy.seen = append(proxy.seen, Request{Method: request.Method, Path: request.URL.Path})
		proxy.mu.Unlock()
	}
	if proxy.down.Load() {
		cut(writer)
		return
	}
	proxy.target.Load().ServeHTTP(writer, request)
}

// cut closes the connection without an answer.
func cut(writer http.ResponseWriter) {
	hijacker, ok := writer.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

// waitReady waits until the provider answers its discovery document, as a start does.
func (proxy *Proxy) waitReady(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		status, _, _, err := send(http.MethodGet, proxy.URL+"/.well-known/openid-configuration", nil, nil)
		if err == nil && status == http.StatusOK {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	logs, _ := exec.Command("docker", "logs", name).CombinedOutput()
	t.Fatalf("PocketID did not answer its discovery document within 90s; its log:\n%s", logs)
}

package pocketid

import (
	"bytes"
	"encoding/json"
	"io"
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

// tokenPath is PocketID's token endpoint: the one request the proxy reads, and
// the one it can answer in place of the provider.
const tokenPath = "/api/oidc/token"

// Request is one request the provider received from the server.
type Request struct {
	Method       string
	Path         string
	GrantType    string // The grant of a token request, empty for any other.
	RefreshToken string // The refresh token a refresh request presented.
}

// scripted is an answer the proxy gives to the next token request instead of
// forwarding it: a status and body, or a connection cut without an answer.
type scripted struct {
	cut    bool
	status int
	body   string
}

// Proxy is the address in front of PocketID. It runs on a free port of the
// loopback interface, so its address is known before the container starts.
type Proxy struct {
	URL    string
	server *http.Server
	target atomic.Pointer[httputil.ReverseProxy]
	down   atomic.Bool
	every  atomic.Int32 // The status every token request gets, or 0.
	mu     sync.Mutex
	seen   []Request
	script []scripted
	tokens []string // The refresh tokens PocketID issued, in order.

	redirects atomic.Int32 // How many of the server's requests PocketID redirected.
}

// Redirects is how many of the server's requests PocketID answered with a redirect.
func (proxy *Proxy) Redirects() int { return int(proxy.redirects.Load()) }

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
	reverse.ModifyResponse = proxy.keepRefreshToken
	proxy.target.Store(reverse)
}

// Down makes the provider unreachable: each request is cut before any answer,
// as an outage or a broken network path does.
func (proxy *Proxy) Down(on bool) {
	proxy.down.Store(on)
}

// AnswerNextToken makes the next token request get this status and body, instead of the provider's answer.
func (proxy *Proxy) AnswerNextToken(status int, body string) {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	proxy.script = append(proxy.script, scripted{status: status, body: body})
}

// AnswerEveryToken makes each token request get this status, instead of reaching
// the provider, until it is called with 0.
func (proxy *Proxy) AnswerEveryToken(status int) {
	proxy.every.Store(int32(status))
}

// CutNextToken makes the next token request get no answer at all.
func (proxy *Proxy) CutNextToken() {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	proxy.script = append(proxy.script, scripted{cut: true})
}

// Requests returns the requests the provider received from the server, in order.
func (proxy *Proxy) Requests() []Request {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return slices.Clone(proxy.seen)
}

// RefreshCount is how many refresh requests the server has sent the provider.
func (proxy *Proxy) RefreshCount() int {
	count := 0
	for _, request := range proxy.Requests() {
		if request.GrantType == "refresh_token" {
			count++
		}
	}
	return count
}

// PresentedRefreshTokens are the refresh tokens the server's refresh requests presented, in order.
func (proxy *Proxy) PresentedRefreshTokens() []string {
	var presented []string
	for _, request := range proxy.Requests() {
		if request.GrantType == "refresh_token" {
			presented = append(presented, request.RefreshToken)
		}
	}
	return presented
}

// RefreshTokens are the refresh tokens the provider issued, in order.
func (proxy *Proxy) RefreshTokens() []string {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return slices.Clone(proxy.tokens)
}

// ServeHTTP implements http.Handler.
func (proxy *Proxy) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	proxy.note(request)
	if request.URL.Path == tokenPath {
		if answer, ok := proxy.nextScripted(); ok {
			answer.write(writer)
			return
		}
	}
	if status := int(proxy.every.Load()); status != 0 && request.URL.Path == tokenPath {
		scripted{status: status, body: http.StatusText(status)}.write(writer)
		return
	}
	if proxy.down.Load() {
		cut(writer)
		return
	}
	proxy.target.Load().ServeHTTP(writer, request)
}

// note records a request the server sent. The tool's and a person's requests are not the server's.
func (proxy *Proxy) note(request *http.Request) {
	if agent := request.UserAgent(); agent == toolAgent || agent == personAgent {
		return
	}
	entry := Request{Method: request.Method, Path: request.URL.Path}
	if request.URL.Path == tokenPath && request.Method == http.MethodPost {
		body, _ := io.ReadAll(request.Body)
		request.Body = io.NopCloser(bytes.NewReader(body))
		form, _ := url.ParseQuery(string(body))
		entry.GrantType = form.Get("grant_type")
		entry.RefreshToken = form.Get("refresh_token")
	}
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	proxy.seen = append(proxy.seen, entry)
}

// nextScripted pops the next scripted answer, if one is waiting.
func (proxy *Proxy) nextScripted() (scripted, bool) {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	if len(proxy.script) == 0 {
		return scripted{}, false
	}
	answer := proxy.script[0]
	proxy.script = proxy.script[1:]
	return answer, true
}

// keepRefreshToken reads a token answer the provider gave and keeps its refresh token.
func (proxy *Proxy) keepRefreshToken(response *http.Response) error {
	agent := response.Request.UserAgent()
	if response.StatusCode/100 == 3 && agent != toolAgent && agent != personAgent {
		proxy.redirects.Add(1)
	}
	if response.Request.URL.Path != tokenPath || response.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	response.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return err
	}
	var answer struct {
		RefreshToken string `json:"refresh_token"`
	}
	if json.Unmarshal(body, &answer) == nil && answer.RefreshToken != "" {
		proxy.mu.Lock()
		defer proxy.mu.Unlock()
		proxy.tokens = append(proxy.tokens, answer.RefreshToken)
	}
	return nil
}

func (answer scripted) write(writer http.ResponseWriter) {
	if answer.cut {
		cut(writer)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(answer.status)
	_, _ = writer.Write([]byte(answer.body))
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

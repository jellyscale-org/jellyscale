package browsertest

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ObservedResponse is one server answer that passed through Front, kept so a
// browser check can verify answers that CORS hides from page JavaScript.
type ObservedResponse struct {
	Method           string `json:"method"`
	Path             string `json:"path"`
	Origin           string `json:"origin"`
	SecFetchSite     string `json:"secFetchSite"`
	Status           int    `json:"status"`
	Body             string `json:"body"`
	HasAccessControl bool   `json:"hasAccessControl"`
}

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
	observed []ObservedResponse
}

// NewFront listens on a free port for HTTPS and another for HTTP, until the check ends.
func NewFront(t *testing.T) *Front {
	t.Helper()
	front := &Front{pages: map[string]string{}}
	secure := listenOnLocalhost(t)
	plain := listenOnLocalhost(t)
	front.HTTPS = "https://localhost:" + portOf(secure)
	front.HTTP = "http://localhost:" + portOf(plain)
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{LocalhostCertificate(t)}, MinVersion: tls.VersionTLS12}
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
	reverse.ModifyResponse = func(response *http.Response) error {
		var body []byte
		// Only JSON is held back and kept: anything else, media above all, must stream.
		if response.Body != nil && strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
			var err error
			body, err = io.ReadAll(response.Body)
			_ = response.Body.Close()
			response.Body = io.NopCloser(bytes.NewReader(body))
			if err != nil {
				return err
			}
		}
		hasCORS := false
		for name := range response.Header {
			if strings.HasPrefix(strings.ToLower(name), "access-control-") {
				hasCORS = true
				break
			}
		}
		front.mu.Lock()
		front.observed = append(front.observed, ObservedResponse{
			Method:           response.Request.Method,
			Path:             response.Request.URL.Path,
			Origin:           response.Request.Header.Get("Origin"),
			SecFetchSite:     response.Request.Header.Get("Sec-Fetch-Site"),
			Status:           response.StatusCode,
			Body:             string(body),
			HasAccessControl: hasCORS,
		})
		front.mu.Unlock()
		return nil
	}
	front.mu.Lock()
	defer front.mu.Unlock()
	front.upstream = reverse
}

// Observed returns the server responses that have passed through Front so far.
func (front *Front) Observed() []ObservedResponse {
	front.mu.Lock()
	defer front.mu.Unlock()
	out := make([]ObservedResponse, len(front.observed))
	copy(out, front.observed)
	return out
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

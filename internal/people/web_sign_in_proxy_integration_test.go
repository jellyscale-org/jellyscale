//go:build integration

package people_test

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// endingProxy is what an operator puts in front of the server: it ends HTTPS,
// rewrites the Host header to the server's own, passes everything else, and keeps
// the line of every request it saw, as its access log does.
type endingProxy struct {
	server  *httptest.Server
	target  atomic.Pointer[url.URL]
	dropped atomic.Bool // Drops the headers a browser says where a request came from in.
	mu      sync.Mutex
	logged  []string
}

func newEndingProxy(t *testing.T) *endingProxy {
	t.Helper()
	proxy := &endingProxy{}
	forward := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) {
		request.SetURL(proxy.target.Load())
		if proxy.dropped.Load() {
			request.Out.Header.Del("Sec-Fetch-Site")
			request.Out.Header.Del("Origin")
		}
	}}
	proxy.server = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		proxy.mu.Lock()
		proxy.logged = append(proxy.logged, request.Method+" "+request.RequestURI+" "+request.Referer())
		proxy.mu.Unlock()
		forward.ServeHTTP(writer, request)
	}))
	t.Cleanup(proxy.server.Close)
	return proxy
}

func (proxy *endingProxy) accessLog() string {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return strings.Join(proxy.logged, "\n")
}

// Behind a proxy that ends HTTPS and rewrites Host, a web sign-in works and every
// cookie is Secure and carries the __Host- prefix. The proxy's access log holds
// no code. A proxy that drops the headers saying where a request came from gets
// a refusal that tells the browser to update, and one that passes them does not.
func TestAWebSignInBehindAProxyThatEndsHTTPSWorksAndTheProxyLogsNoCode(t *testing.T) {
	issuer := newScriptedIssuer(t)
	proxy := newEndingProxy(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	backend := freeAddress(t)
	deploy.lines = servertest.WithLine(deploy.lines, 0, "listen = "+backend)
	deploy.lines = servertest.WithSetting(t, deploy.lines, "publicAddress", proxy.server.URL)
	deploy.config = servertest.ConfigFile(t, deploy.lines)
	deploy.publicAddress = proxy.server.URL
	_, process := deploy.serve()
	proxy.target.Store(&url.URL{Scheme: "http", Host: backend})
	web := &webServer{t: t, deploy: deploy, issuer: issuer, process: process, base: proxy.server.URL, sign: new(atomic.Int32)}
	client := browser(t)
	client.Transport = proxy.server.Client().Transport
	visitor := &webBrowser{t: t, base: proxy.server.URL, client: client}
	tab := visitor.tab()

	start, asked := tab.start("/titles/3")
	wantRedirectTo(t, "the start through the proxy", start, issuer.URL+"/authorize?")
	wantWebPendingCookie(t, "the start", start.cookie(securePendingCookie), securePendingCookie, true)
	tag := web.newTag()
	web.promise(asked, "proxied-viewer", tag, time.Now())
	back := tab.providerReturn(asked, tag)
	code := wantCodeAt(t, "the return", back, "/titles/3", proxy.server.URL, tab.state)
	done := tab.finish(code, "Chrome")
	if done.status != http.StatusCreated {
		t.Fatalf("finishing behind the proxy: status %d, want 201: %s", done.status, done.body)
	}
	wantWebSessionCookie(t, "the finish", done.cookie(secureSessionCookie), secureSessionCookie, true)
	wantEnded(t, "the finish", done.cookie(securePendingCookie), securePendingCookie, true)
	if got := tab.me(); got.status != http.StatusOK {
		t.Fatalf("a request through the proxy: status %d, want 200: %s", got.status, got.body)
	}
	if out := proxy.accessLog(); strings.Contains(out, code) || strings.Contains(out, tab.key) {
		t.Fatalf("the proxy's access log holds the finish code or the page key:\n%s", out)
	}
	wantUnlogged(t, process, code, tab.key, visitor.holds(secureSessionCookie))

	// The proxy drops the headers a browser says where a request came from.
	// The longest return, with the longer __Host- name: still a cookie the browser keeps.
	longest := visitor.tab()
	longest.state = strings.Repeat("s", 128)
	returnPath := "/" + strings.Repeat("&", 1023)
	longStart := longest.startWith(longest.startQuery(returnPath), longest.navigation())
	wantRedirectTo(t, "the longest return through the proxy", longStart, issuer.URL+"/authorize?")
	wantWebPendingCookie(t, "the longest return", longStart.cookie(securePendingCookie), securePendingCookie, true)
	longAsked := parseAuthorize(t, longStart.location)
	longTag := web.newTag()
	web.promise(longAsked, "proxied-viewer", longTag, time.Now())
	wantCodeAt(t, "the longest return's return", longest.providerReturn(longAsked, longTag), returnPath, proxy.server.URL, longest.state)

	proxy.dropped.Store(true)
	wantRefusal(t, "a request through a proxy that drops the origin headers", tab.me().reply, http.StatusForbidden, "wrong-origin", "update-app")
	dropped := tab.startWith(tab.startQuery("/"), tab.navigation())
	wantToServersAddress(t, "a start through a proxy that drops the origin headers", dropped, proxy.server.URL, "wrong-origin", "update-app")
	proxy.dropped.Store(false)
	if got := tab.me(); got.status != http.StatusOK {
		t.Fatalf("a request once the proxy passes the headers: status %d, want 200: %s", got.status, got.body)
	}
}

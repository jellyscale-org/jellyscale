//go:build integration

package finding_test

// What the checks of posters share: the stream role beside the api, and the
// addresses an app may reach them at.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// posterLink is the shape of every poster link: a path on the address the app
// reached, naming the title and a digest, and nothing else of the collection.
var posterLink = regexp.MustCompile(`^/api/stream/v1/pictures/[0-9a-f-]{36}/poster/[A-Za-z0-9_-]{43}$`)

// streamOptions configures an in-process stream replica when a test needs
// tighter bounds or a read barrier than production defaults.
type streamOptions struct {
	posterSends  int
	posterWait   time.Duration
	sendProgress time.Duration
	writeTimeout time.Duration
	posterGate   int
}

func (o streamOptions) custom() bool {
	return o.posterSends > 0 || o.posterWait > 0 || o.sendProgress > 0 || o.writeTimeout > 0 || o.posterGate > 0
}

// posterReadGate holds every store.Open of a poster until both want requests
// have reached the handler and all 32 read slots (or want, if fewer) are held.
type posterReadGate struct {
	mu      sync.Mutex
	want    int
	slots   int
	arrived int
	opened  int
	open    chan struct{}
	closed  bool
}

func newPosterReadGate(want int) *posterReadGate {
	return &posterReadGate{want: want, slots: min(want, 32), open: make(chan struct{})}
}

func (g *posterReadGate) arrive() {
	g.mu.Lock()
	g.arrived++
	g.maybeOpenLocked()
	g.mu.Unlock()
}

func (g *posterReadGate) holdOpen(ctx context.Context) {
	g.mu.Lock()
	g.opened++
	g.maybeOpenLocked()
	g.mu.Unlock()
	select {
	case <-g.open:
	case <-ctx.Done():
	}
}

func (g *posterReadGate) maybeOpenLocked() {
	if !g.closed && g.arrived >= g.want && g.opened >= g.slots {
		g.closed = true
		close(g.open)
	}
}

func (g *posterReadGate) release() {
	g.mu.Lock()
	if !g.closed {
		g.closed = true
		close(g.open)
	}
	g.mu.Unlock()
}

type gatedStore struct {
	store.Store
	gate *posterReadGate
}

func (s gatedStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	s.gate.holdOpen(ctx)
	return s.Store.Open(ctx, key, from, version)
}

// startStream starts a stream replica with the deployment's configuration. With
// no custom options it runs the compiled jellyscale stream binary; with custom
// options it runs contract.Server in-process with those Go options injected.
func (deploy *deployment) startStream(options ...streamOptions) string {
	deploy.t.Helper()
	var opts streamOptions
	if len(options) > 0 {
		opts = options[0]
	}
	if !opts.custom() {
		process := servertest.Start(deploy.t, deploy.env, "stream", "--config", servertest.ConfigFile(deploy.t, deploy.lines))
		address := "http://" + process.Await(deploy.t, "the stream listening line", servertest.ListenedLine)[1]
		process.Await(deploy.t, "the stream ready line", servertest.Text("Ready: jellyscale stream"))
		deploy.t.Cleanup(func() {
			if deploy.t.Failed() {
				deploy.t.Logf("stream:\n%s", process.Out())
			}
		})
		return address
	}

	t := deploy.t
	settings, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	settings.ConnConfig.Database = deploy.db.Name
	settings.MaxConns = db.DefaultMaxConns
	pool, err := pgxpool.NewWithConfig(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	var files store.Store = store.NewPosix(deploy.films)
	var gate *posterReadGate
	if opts.posterGate > 0 {
		gate = newPosterReadGate(opts.posterGate)
		t.Cleanup(gate.release)
		files = gatedStore{Store: files, gate: gate}
	}
	server, err := contract.New(&contract.Dependencies{
		DB:            pool,
		PublicAddress: deploy.base,
		Role:          "stream",
		Stores:        map[string]store.Store{"films": files, "made": store.NewPosix(deploy.made)},
		SendProgress:  cmp.Or(opts.sendProgress, 30*time.Second),
		Posters:       contract.NewPosterLimits(opts.posterSends, opts.posterWait),
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()

	var handler http.Handler = server
	if gate != nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/stream/v1/pictures/") {
				gate.arrive()
			}
			server.ServeHTTP(w, r)
		})
	}
	httpServer, conns := contract.NewHTTPServer(handler, contract.ServerLimits{
		WriteTimeout: opts.writeTimeout,
		Role:         "stream",
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(conns.Wrap(listener)) }()
	t.Cleanup(func() {
		_ = httpServer.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("in-process stream stopped: %v", err)
		}
	})
	return "http://" + listener.Addr().String()
}

// picture is a small PNG of one colour; two colours are two pictures.
func picture(t *testing.T, shade uint8) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, 20, 30))
	for x := range 20 {
		for y := range 30 {
			canvas.Set(x, y, color.RGBA{R: shade, G: 255 - shade, B: 64, A: 255})
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, canvas); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// noise is size bytes that no other call repeats.
func noise(t *testing.T, size int) []byte {
	t.Helper()
	content := make([]byte, size)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	return content
}

// replace writes a file's new content with a modification time of its own, so
// that the store sees another version even within its clock's resolution.
func (deploy *deployment) replace(key string, content []byte) {
	deploy.t.Helper()
	deploy.putContent(key, content)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(deploy.films, key), later, later); err != nil {
		deploy.t.Fatal(err)
	}
}

// posterOf is the poster link the list of a kind gives a title, "" for null.
func (deploy *deployment) posterOf(kind, id string) string {
	deploy.t.Helper()
	for _, entry := range deploy.all(kind, "name", "asc", 0) {
		if entry["id"] != id {
			continue
		}
		link, _ := entry["poster"].(string)
		if link != "" && !posterLink.MatchString(link) {
			deploy.t.Fatalf("the poster link %q is not a path naming the title and a digest", link)
		}
		return link
	}
	deploy.t.Fatalf("the %s list has no title %s", kind, id)
	return ""
}

func digest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// wantPoster fails unless the answer is the picture, whole, with the poster's
// headers and no other.
func wantPoster(t *testing.T, what string, got answer, content []byte, kind string) {
	t.Helper()
	if got.status != http.StatusOK || digest(got.body) != digest(content) {
		t.Errorf("%s: %d with %d bytes, want 200 with the picture's %d", what, got.status, len(got.body), len(content))
		return
	}
	want := map[string]string{
		"Content-Type":           kind,
		"Content-Length":         fmt.Sprint(len(content)),
		"Cache-Control":          "public, max-age=31536000, immutable",
		"X-Content-Type-Options": "nosniff",
	}
	for name, value := range want {
		if got.header.Get(name) != value {
			t.Errorf("%s: %s is %q, want %q", what, name, got.header.Get(name), value)
		}
	}
	for name := range got.header {
		if _, wanted := want[name]; !wanted && name != "Date" {
			t.Errorf("%s: the answer has %s: %q, and a poster has only %v and Date", what, name, got.header.Get(name), keysOf(map[string]any{
				"Content-Type": nil, "Content-Length": nil, "Cache-Control": nil, "X-Content-Type-Options": nil}))
		}
	}
}

// prefixRouter sends /api/stream/ to stream and the rest to api, as the
// operator's proxy does. rewriteHost gives each the address it forwards to as
// the host, as a proxy does that does not pass the host on.
func prefixRouter(t *testing.T, apiAddress, streamAddress string, rewriteHost bool) http.Handler {
	t.Helper()
	api, stream := forwardTo(t, apiAddress, rewriteHost), forwardTo(t, streamAddress, rewriteHost)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, "/api/stream/") {
			stream.ServeHTTP(writer, request)
			return
		}
		api.ServeHTTP(writer, request)
	})
}

func forwardTo(t *testing.T, address string, rewriteHost bool) *httputil.ReverseProxy {
	t.Helper()
	target, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	if !rewriteHost {
		return proxy
	}
	director := proxy.Director
	proxy.Director = func(request *http.Request) {
		director(request)
		request.Host = target.Host
	}
	return proxy
}

// front is an address an app may reach the server at, and a client that trusts it.
type front struct {
	base   string
	client *http.Client
}

// fronts are the addresses an app may reach the server at: plain HTTP passing
// the host on, and HTTPS ending at a proxy that rewrites the host.
func fronts(t *testing.T, apiAddress, streamAddress string) map[string]front {
	t.Helper()
	plain := httptest.NewServer(prefixRouter(t, apiAddress, streamAddress, false))
	t.Cleanup(plain.Close)
	secure := httptest.NewTLSServer(prefixRouter(t, apiAddress, streamAddress, true))
	t.Cleanup(secure.Close)
	trusting := secure.Client()
	trusting.Timeout, trusting.CheckRedirect = appClient.Timeout, appClient.CheckRedirect
	return map[string]front{"plain": {plain.URL, appClient}, "https": {secure.URL, trusting}}
}

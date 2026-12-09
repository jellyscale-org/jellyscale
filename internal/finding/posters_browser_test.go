//go:build browser

package finding_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/browsertest"
	"jellyscale/internal/testenv/pocketid"
	"jellyscale/internal/testenv/servertest"
)

// gridPosters is how many posters a grid's page asks for at once.
const gridPosters = 60

// Signed in as a browser, a viewer's lists, a title's details and its poster
// load, at the server's plain address and at an HTTPS one whose proxy rewrites
// the host. The poster is loaded as a grid loads posters: sixty image elements
// at once. Over HTTPS the browser sends all sixty together on one HTTP/2
// connection; stream holds every store read until all sixty have taken a read
// or found none free, so that the 28 beyond the 32 reads must wait for one, and
// each must load.
func TestABrowserLoadsListsDetailsAndAGridOfPosters(t *testing.T) {
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		for _, secure := range []bool{false, true} {
			name := map[bool]string{false: "plain", true: "https"}[secure]
			t.Run(name, func(t *testing.T) {
				stack := postersStack(t, secure)
				origin := map[bool]string{false: stack.Front.HTTP, true: stack.Front.HTTPS}[secure]
				person := stack.Viewer("viewer-" + name)
				pass.Run(t, "posters_load", stack, map[string]any{"provider": stack.Provider.Issuer, "origin": origin, "grid": gridPosters},
					map[string]browsertest.Step{
						"login-code": func(*testing.T, json.RawMessage) any { return stack.Provider.LoginCode(person) },
					})
				if secure {
					wantGridOverHTTP2(t, stack.Front.Observed())
				}
			})
		}
	})
}

// wantGridOverHTTP2 fails unless every poster request reached the front over
// HTTP/2 and was answered 200.
func wantGridOverHTTP2(t *testing.T, observed []browsertest.ObservedResponse) {
	t.Helper()
	posters := 0
	for _, answer := range observed {
		if !strings.HasPrefix(answer.Path, "/api/stream/") {
			continue
		}
		posters++
		if answer.Protocol != "HTTP/2.0" || answer.Status != 200 {
			t.Errorf("a poster reached the front over %s and was answered %d; want HTTP/2.0 and 200", answer.Protocol, answer.Status)
		}
	}
	if posters != gridPosters {
		t.Errorf("%d poster requests passed the front, want %d", posters, gridPosters)
	}
}

// postersStack is one installation with a film and a show with posters, its api,
// worker and stream roles, and the test page at the front, signing in at its
// HTTPS address or its plain one. Over HTTPS, stream holds every store read
// until a grid's requests have all reached it.
func postersStack(t *testing.T, secure bool) *browsertest.Stack {
	t.Helper()
	db := servertest.NewDatabase(t)
	provider := pocketid.Start(t)
	front := browsertest.NewFront(t)
	front.Page("/", postersPageHTML)
	stack := &browsertest.Stack{DB: db, Provider: provider, Front: front, Viewers: provider.CreateGroup("viewers")}
	address := map[bool]string{false: front.HTTP, true: front.HTTPS}[secure]
	clientID, secret := provider.CreateClient(address+"/api/v1/sign-in/return", stack.Viewers)
	films := t.TempDir()
	for key, content := range map[string][]byte{
		"Quiet Coast (1961).mkv":                               []byte("not a film, which a list does not need"),
		"Quiet Coast (1961).png":                               posterPNG(t),
		"Harbour (2012)/Season 01/Harbour (2012) - S01E01.mkv": []byte("not an episode either"),
		"Harbour (2012)/poster.png":                            posterPNG(t),
	} {
		path := filepath.Join(films, key)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lines := servertest.Settings(t, db, "127.0.0.1:0")
	lines = servertest.WithSetting(t, lines, "publicAddress", address)
	lines = servertest.WithSetting(t, lines, "identity.issuer", provider.Issuer)
	lines = servertest.WithSetting(t, lines, "identity.clientId", clientID)
	lines = append(lines, "location.films.kind = disk", "location.films.path = "+films,
		"location.made.kind = disk", "location.made.path = "+t.TempDir(), "made.location = made")
	config := servertest.ConfigFile(t, lines)
	stack.Config = config
	stack.Env = servertest.WithEnv(t, servertest.Env(db.Password), "JELLYSCALE_IDENTITY_CLIENT_SECRET", secret)

	api, apiAddress := servertest.Serve(t, stack.Env, config)
	worker := servertest.Start(t, stack.Env, "worker", "--config", config)
	worker.Await(t, "the first scan", servertest.Text(" finished: "))
	var streamAddress string
	var streamOut func() string
	if secure {
		streamAddress = startGatedBrowserStream(t, db.Name, address, films, gridPosters)
		streamOut = func() string { return "(in-process gated stream)" }
	} else {
		stream := servertest.Start(t, stack.Env, "stream", "--config", config)
		streamAddress = "http://" + stream.Await(t, "the stream listening line", servertest.ListenedLine)[1]
		stream.Await(t, "the stream ready line", servertest.Text("Ready: jellyscale stream"))
		streamOut = func() string { return stream.Out().String() }
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("api:\n%s\nworker:\n%s\nstream:\n%s", api.Out(), worker.Out(), streamOut())
		}
	})
	front.ForwardByPrefix(t, apiAddress, streamAddress)
	return stack
}

type browserPosterGate struct {
	mu      sync.Mutex
	want    int
	slots   int
	arrived int
	opened  int
	open    chan struct{}
	closed  bool
}

func (g *browserPosterGate) arrive() {
	g.mu.Lock()
	g.arrived++
	if !g.closed && g.arrived >= g.want && g.opened >= g.slots {
		g.closed = true
		close(g.open)
	}
	g.mu.Unlock()
}

func (g *browserPosterGate) hold(ctx context.Context) {
	g.mu.Lock()
	g.opened++
	if !g.closed && g.arrived >= g.want && g.opened >= g.slots {
		g.closed = true
		close(g.open)
	}
	g.mu.Unlock()
	select {
	case <-g.open:
	case <-ctx.Done():
	}
}

func (g *browserPosterGate) release() {
	g.mu.Lock()
	if !g.closed {
		g.closed = true
		close(g.open)
	}
	g.mu.Unlock()
}

type browserGatedStore struct {
	store.Store
	gate *browserPosterGate
}

func (s browserGatedStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	s.gate.hold(ctx)
	return s.Store.Open(ctx, key, from, version)
}

func startGatedBrowserStream(t *testing.T, dbName, publicAddress, films string, gateAt int) string {
	t.Helper()
	settings, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	settings.ConnConfig.Database = dbName
	settings.MaxConns = db.DefaultMaxConns
	pool, err := pgxpool.NewWithConfig(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	gate := &browserPosterGate{want: gateAt, slots: min(gateAt, 32), open: make(chan struct{})}
	t.Cleanup(gate.release)
	server, err := contract.New(&contract.Dependencies{
		DB:            pool,
		PublicAddress: publicAddress,
		Role:          "stream",
		Stores:        map[string]store.Store{"films": browserGatedStore{Store: store.NewPosix(films), gate: gate}},
		SendProgress:  30 * time.Second,
		Posters:       contract.NewPosterLimits(contract.PosterSends, contract.PosterWait),
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/stream/v1/pictures/") {
			gate.arrive()
		}
		server.ServeHTTP(w, r)
	})
	httpServer, conns := contract.NewHTTPServer(handler, contract.ServerLimits{Role: "stream"})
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

// posterPNG is a picture 20 pixels wide, which the page checks each image by.
func posterPNG(t *testing.T) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, 20, 30))
	for x := range 20 {
		for y := range 30 {
			canvas.Set(x, y, color.RGBA{R: 200, G: 80, B: 40, A: 255})
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, canvas); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// postersPageHTML is what Octave Web does to sign in and browse, and no more.
var postersPageHTML = fmt.Sprintf(`<!doctype html>
<meta charset="utf-8">
<title>Posters</title>
<p id="status">loading</p>
<button id="sign-in" type="button">Sign in</button>
<div id="grid"></div>
<script>
%s
</script>`, postersPageScript)

const postersPageScript = `
const status = document.getElementById("status");

function base64url(bytes) {
  return btoa(String.fromCharCode(...bytes)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/g, "");
}

async function signIn() {
  const key = base64url(crypto.getRandomValues(new Uint8Array(32)));
  const state = base64url(crypto.getRandomValues(new Uint8Array(32)));
  const challenge = base64url(new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(key))));
  sessionStorage.setItem("pendingKey", key);
  sessionStorage.setItem("pendingState", state);
  location.assign("/api/v1/sign-in/web?challenge=" + challenge + "&state=" + state + "&return=%2F");
}

async function finishSignIn() {
  const returned = new URLSearchParams(location.hash.slice(1));
  history.replaceState(null, "", "/");
  if (returned.get("state") !== sessionStorage.getItem("pendingState")) {
    status.textContent = "foreign-return";
    return;
  }
  const key = sessionStorage.getItem("pendingKey");
  const response = await fetch("/api/v1/sign-in/web", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ code: returned.get("code"), pageKey: key, name: "Posters Check" }),
  });
  if (response.status !== 201) {
    status.textContent = "sign-in-refused-" + response.status;
    return;
  }
  sessionStorage.setItem("pageKey", key);
  status.textContent = "signed-in";
}

async function api(path) {
  const response = await fetch(path, { headers: { "Jellyscale-Page-Key": sessionStorage.getItem("pageKey") } });
  return { status: response.status, body: await response.json() };
}

// loaded is the width each image shows once it has loaded, or 0 when it failed.
function loaded(link) {
  return new Promise((resolve) => {
    const poster = document.createElement("img");
    poster.onload = () => resolve(poster.naturalWidth);
    poster.onerror = () => resolve(0);
    poster.src = link;
    document.getElementById("grid").appendChild(poster);
  });
}

// browse reads the lists and a film's details as Octave Web does, then shows the
// film's poster count times at once, each its own address, as a grid does.
window.browse = async function browse(count) {
  const films = await api("/api/v1/films?sort=name");
  const shows = await api("/api/v1/shows?sort=name");
  const film = films.body.films[0];
  const details = await api("/api/v1/titles/" + film.id);
  const withoutKey = (await fetch("/api/v1/films")).status;
  const widths = await Promise.all(Array.from({ length: count }, (_, copy) => loaded(film.poster + "?copy=" + copy)));
  return {
    films: films.status, shows: shows.status, details: details.status, withoutKey,
    filmPoster: film.poster, showPoster: shows.body.shows[0].poster, detailsPoster: details.body.poster,
    widths,
  };
};

document.getElementById("sign-in").addEventListener("click", signIn);
if (location.hash.length > 1) {
  finishSignIn();
} else {
  status.textContent = "signed-out";
}
`

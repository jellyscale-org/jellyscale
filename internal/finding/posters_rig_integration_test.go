//go:build integration

package finding_test

// What the checks of posters share: the stream role beside the api, and the
// addresses an app may reach them at.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// posterLink is the shape of every poster link: a path on the address the app
// reached, naming the title and a digest, and nothing else of the collection.
var posterLink = regexp.MustCompile(`^/api/stream/v1/pictures/[0-9a-f-]{36}/[A-Za-z0-9_-]{43}$`)

// startStream starts a stream replica with the deployment's configuration and
// the seams given, each a JELLYSCALE_TEST_ variable, and returns its own address.
func (deploy *deployment) startStream(seams ...string) string {
	deploy.t.Helper()
	env := append(append([]string{}, deploy.env...), seams...)
	process := servertest.Start(deploy.t, env, "stream", "--config", servertest.ConfigFile(deploy.t, deploy.lines))
	address := "http://" + process.Await(deploy.t, "the stream listening line", servertest.ListenedLine)[1]
	process.Await(deploy.t, "the stream ready line", servertest.Text("Ready: jellyscale stream"))
	deploy.t.Cleanup(func() {
		if deploy.t.Failed() {
			deploy.t.Logf("stream:\n%s", process.Out())
		}
	})
	return address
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

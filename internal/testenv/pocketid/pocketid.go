// Package pocketid runs PocketID, the identity provider the integration tests
// sign in through, in a disposable container, and drives the pages a person
// uses at it. A proxy in front of the container records what reaches the
// provider from the server, and can take the provider down as an outage would.
package pocketid

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Image is the PocketID release the integration tier runs, pinned. The
// release's supported versions are in the operator documentation.
const Image = "ghcr.io/pocket-id/pocket-id:v2.19.3@sha256:189e03bb73bb86d7108fe81cbe2237c408cff2176b14cd7a39cc12a2ee8b2762"

// The keys are for this container only; no check uses them anywhere else.
const (
	staticAPIKey  = "integration-only-static-api-key"
	encryptionKey = "integration-only-encryption-key-0"
)

// Provider is one PocketID container, started for one check, and the proxy
// the server and the person's browser reach it through.
type Provider struct {
	t      *testing.T
	Issuer string // The proxy's address: PocketID's APP_URL, the issuer and identity.issuer.
	proxy  *Proxy
	name   string // The container's name.
}

// Start runs PocketID for one check, and removes it when the check ends. A
// missing docker or image fails the check.
func Start(t *testing.T) *Provider {
	t.Helper()
	proxy := newProxy(t)
	name := fmt.Sprintf("jellyscale-it-pocketid-%d-%s", os.Getpid(), randomHex(t, 4))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-fv", name).Run() })
	out, err := exec.Command("docker", "run", "-d", "--rm", "--name", name,
		"--label", "jellyscale-it-run="+os.Getenv("JELLYSCALE_IT_RUN"),
		"-p", "127.0.0.1::1411",
		"-e", "APP_URL="+proxy.URL,
		"-e", "STATIC_API_KEY="+staticAPIKey,
		"-e", "ENCRYPTION_KEY="+encryptionKey,
		"-e", "DISABLE_RATE_LIMITING=true",
		"-e", "ANALYTICS_DISABLED=true",
		"-e", "VERSION_CHECK_DISABLED=true",
		// Settings load at start, from the same defaults; left to the database, a
		// client made just after discovery answers gets no secret.
		"-e", "UI_CONFIG_DISABLED=true",
		Image).CombinedOutput()
	if err != nil {
		t.Fatalf("this test needs docker and the image %s, which starts PocketID: %v\n%s", Image, err, out)
	}
	port, err := exec.Command("docker", "port", name, "1411/tcp").Output()
	if err != nil {
		t.Fatalf("docker port for PocketID: %v", err)
	}
	proxy.SetTarget(t, "http://"+strings.TrimSpace(strings.Split(string(port), "\n")[0]))
	proxy.waitReady(t, name)
	return &Provider{t: t, Issuer: proxy.URL, proxy: proxy, name: name}
}

// Proxy returns the proxy in front of the provider.
func (provider *Provider) Proxy() *Proxy { return provider.proxy }

// Discovery reads the provider's discovery document.
func (provider *Provider) Discovery(t *testing.T) map[string]any {
	t.Helper()
	status, _, body, err := send(http.MethodGet, provider.Issuer+"/.well-known/openid-configuration", nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("discovery: status %d, error %v: %s", status, err, body)
	}
	return decodeObject(t, body)
}

func randomHex(t *testing.T, size int) string {
	t.Helper()
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buf)
}

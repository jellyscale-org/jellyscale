// The revocation probe is proved without a server: a stand-in deployment
// refuses (or, when the server path is broken, still serves) after the device
// is signed out, and the operator's command words are checked exactly.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRevoker struct {
	revoked  atomic.Bool
	deviceID string
}

func (rev *fakeRevoker) signOut(_ context.Context, deviceID string) error {
	rev.deviceID = deviceID
	rev.revoked.Store(true)
	return nil
}

// probeServer stands in for the three answers asked after revocation: Play,
// the playback's media link and a report. mediaAfter is what the link answers
// once the device has been signed out; a serving answer here is the bug.
func probeServer(revoked *atomic.Bool, mediaAfter int) *httptest.Server {
	link := "/api/stream/v1/playbacks/" + strings.Repeat("a", 43) + "/film.mkv"
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case request.URL.Path == "/api/v1/devices":
			fmt.Fprint(writer, `{"devices":[{"id":"device-1","current":true}]}`)
		case request.URL.Path == "/api/v1/playbacks" && request.Method == http.MethodPost:
			if revoked.Load() {
				writer.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(writer, `{"service":"jellyscale","reason":"not-signed-in","action":"sign-in"}`)
				return
			}
			writer.WriteHeader(http.StatusCreated)
			fmt.Fprintf(writer, `{"id":"play-1","link":%q,"lengthMs":600000}`, link)
		case request.URL.Path == link:
			if revoked.Load() {
				writer.WriteHeader(mediaAfter)
				if mediaAfter >= 400 {
					fmt.Fprint(writer, `{"service":"jellyscale","reason":"playback-ended","action":"play-again"}`)
				} else {
					fmt.Fprint(writer, "media")
				}
				return
			}
			writer.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(writer, "media")
		case request.URL.Path == "/api/v1/playbacks/play-1/reports":
			if revoked.Load() {
				writer.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(writer, `{"service":"jellyscale","reason":"not-signed-in","action":"sign-in"}`)
				return
			}
			writer.WriteHeader(http.StatusNoContent)
		case request.URL.Path == "/api/v1/playbacks/play-1" && request.Method == http.MethodDelete:
			writer.WriteHeader(http.StatusNoContent)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	})
	return httptest.NewServer(handler)
}

func TestRevokedDeviceProbeSeesEveryRefusal(t *testing.T) {
	withServedRefusals(t, []byte(servedContract))
	rev := &fakeRevoker{}
	server := probeServer(&rev.revoked, http.StatusGone)
	defer server.Close()
	api := newClient(server.URL)
	got := probeRevokedDevice(context.Background(), api, rev, "pilot-token", "title-1")
	if got.Status != "pass" {
		t.Fatalf("probe is %s (%s), want pass", got.Status, got.Detail)
	}
	if rev.deviceID != "device-1" {
		t.Errorf("the operator was asked to sign out %q, want the current device", rev.deviceID)
	}
	for _, secret := range []string{"pilot-token", strings.Repeat("a", 43), "title-1"} {
		if strings.Contains(got.Detail, secret) {
			t.Errorf("the result published %q: %s", secret, got.Detail)
		}
	}
}

func TestRevokedDeviceProbeFailsWhenMediaStillServes(t *testing.T) {
	withServedRefusals(t, []byte(servedContract))
	rev := &fakeRevoker{}
	server := probeServer(&rev.revoked, http.StatusPartialContent)
	defer server.Close()
	api := newClient(server.URL)
	got := probeRevokedDevice(context.Background(), api, rev, "pilot-token", "title-1")
	if got.Status != "fail" {
		t.Fatalf("a still-serving link read as %s, want fail", got.Status)
	}
	if !strings.Contains(got.Detail, "206") {
		t.Errorf("the detail does not say what the link answered: %s", got.Detail)
	}
	for _, secret := range []string{"pilot-token", strings.Repeat("a", 43)} {
		if strings.Contains(got.Detail, secret) {
			t.Errorf("the result published %q: %s", secret, got.Detail)
		}
	}
}

// closedLinkTransport sends only media-link requests to an address with no
// listener, leaving the rest of the deployment reachable. The real client
// wraps the dial failure in a *url.Error carrying the link's full address,
// which is how the leak reaches an unguarded detail.
type closedLinkTransport struct {
	base    http.RoundTripper
	address string
}

func (transport closedLinkTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(request.URL.Path, "/api/stream/v1/playbacks/") {
		return transport.base.RoundTrip(request)
	}
	closed := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, transport.address)
	}}
	return closed.RoundTrip(request)
}

func TestAFailedLinkFetchDoesNotPublishItsSecret(t *testing.T) {
	withServedRefusals(t, []byte(servedContract))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	listener.Close()

	rev := &fakeRevoker{}
	server := probeServer(&rev.revoked, http.StatusGone)
	defer server.Close()
	api := newClient(server.URL)
	api.HTTP = &http.Client{
		Transport:     closedLinkTransport{base: http.DefaultTransport, address: closed},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}

	got := probeRevokedDevice(context.Background(), api, rev, "pilot-token", "title-1")
	if got.Status != "fail" {
		t.Fatalf("a link that cannot be fetched read as %s, want fail", got.Status)
	}
	secret := strings.Repeat("a", 43)
	for _, exposed := range []string{secret, "http://"} {
		if strings.Contains(got.Detail, exposed) {
			t.Errorf("the published detail holds %q: %s", exposed, got.Detail)
		}
	}
	if !strings.Contains(got.Detail, "asking the live link") {
		t.Errorf("the detail does not say which ask failed: %s", got.Detail)
	}
}

func TestRequestErrorKeepsTheCauseButDropsTheAddress(t *testing.T) {
	secret := strings.Repeat("a", 43)
	failed := &url.Error{
		Op:  "Get",
		URL: "http://127.0.0.1:1/api/stream/v1/playbacks/" + secret + "/film.mkv",
		Err: errors.New("connection refused"),
	}
	got := plainRequestError(failed).Error()
	if strings.Contains(got, secret) || strings.Contains(got, "http://") {
		t.Errorf("the error still holds the link: %s", got)
	}
	if !strings.Contains(got, "Get") || !strings.Contains(got, "connection refused") {
		t.Errorf("the error lost what made it diagnosable: %s", got)
	}
}

func TestCommandRevokerUsesTheOperatorAccountWords(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "words")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + shellWord(log) + "\n" +
		"case \"$1\" in\n" +
		"  list) printf 'id\\tissuer\\tsubject\\tname\\temail\\tstate\\tisOperator\\tdevices\\tcheck\\nacct-1\\tiss\\tsub\\tName\\tname@example.test\\tactive\\tfalse\\t1\\tok\\n' ;;\n" +
		"  devices) printf 'id\\tapp\\tname\\tsignedInAt\\tlastUsedAt\\ndevice-1\\tandroid-tv\\tPilot A\\t2026-01-01\\t2026-01-01\\n' ;;\n" +
		"  sign-out) printf 'Device device-1 is signed out.\\n' ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(dir, "account"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var captured []string
	rev := &commandRevoker{prefix: filepath.Join(dir, "account"), captured: &captured}
	if err := rev.signOut(context.Background(), "device-1"); err != nil {
		t.Fatal(err)
	}
	words, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(words)), "\n")
	if len(lines) != 3 || lines[0] != "list" || lines[1] != "devices --account acct-1" ||
		lines[2] != "sign-out --account acct-1 --device device-1" {
		t.Fatalf("the account command was asked %q, want list, devices and sign-out with the found account", lines)
	}
	if len(captured) != 3 {
		t.Errorf("%d command outputs were kept for the leak scan, want 3", len(captured))
	}
}

func TestShellWordKeepsQuotesWhole(t *testing.T) {
	if got := shellWord("it's here"); got != `'it'\''s here'` {
		t.Errorf("shellWord is %s, want the quote escaped", got)
	}
}

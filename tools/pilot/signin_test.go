// The pilot's TV sign-in is proved against a stand-in deployment: a proxy's
// transient 502 must not end a pending code, while a real refusal and a code
// past its end still fail. Nothing here signs in against a live server.
package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// tvServer stands in for the TV sign-in endpoints. answers are the finish
// statuses in order, with the last one repeated; a code is given once and
// lives until expiresAt.
type tvServer struct {
	answers   []int
	expiresAt string
	starts    atomic.Int32
	finishes  atomic.Int32
}

func (fake *tvServer) serve(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Content-Type", "application/json")
	switch {
	case request.Method == http.MethodPost && request.URL.Path == "/api/v1/tv-sign-ins":
		fake.starts.Add(1)
		writer.WriteHeader(http.StatusCreated)
		fmt.Fprintf(writer, `{"code":"ABCD-EFGH","approveAt":"http://example.test/tv","pollAfter":1,"expiresAt":%q}`, fake.expiresAt)
	case request.Method == http.MethodPost && request.URL.Path == "/api/v1/tv-sign-ins/finish":
		index := int(fake.finishes.Add(1)) - 1
		status := fake.answers[len(fake.answers)-1]
		if index < len(fake.answers) {
			status = fake.answers[index]
		}
		writer.WriteHeader(status)
		if status == http.StatusCreated {
			fmt.Fprint(writer, `{"credential":"pilot-credential"}`)
		} else if status == http.StatusForbidden {
			fmt.Fprint(writer, `{"reason":"account-off","action":"ask-operator"}`)
		}
	default:
		http.NotFound(writer, request)
	}
}

func tvSignInWith(t *testing.T, fake *tvServer) (*client, string) {
	t.Helper()
	withServedRefusals(t, []byte(servedContract))
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	return newClient(server.URL), filepath.Join(t.TempDir(), "pilot.token")
}

func tvCodeEndingIn(after time.Duration) string {
	return time.Now().Add(after).UTC().Format(time.RFC3339Nano)
}

func TestTVSignInRetriesTransient502(t *testing.T) {
	fake := &tvServer{
		answers:   []int{http.StatusBadGateway, http.StatusBadGateway, http.StatusCreated},
		expiresAt: tvCodeEndingIn(time.Minute),
	}
	api, path := tvSignInWith(t, fake)
	token, err := api.FreshToken(context.Background(), path, "", "Pilot A")
	if err != nil {
		t.Fatal(err)
	}
	if token != "pilot-credential" {
		t.Errorf("the sign-in gave %q, want the collected credential", token)
	}
	if got := fake.starts.Load(); got != 1 {
		t.Errorf("the TV started %d times, want the one code retried", got)
	}
	if got := fake.finishes.Load(); got != 3 {
		t.Errorf("the code was collected %d times, want two 502s then the credential", got)
	}
	stored, err := loadToken(path)
	if err != nil || stored != token {
		t.Errorf("the token file holds %q (%v), want the collected credential", stored, err)
	}
}

func TestTVSignInFailsOnARealRefusal(t *testing.T) {
	fake := &tvServer{
		answers:   []int{http.StatusForbidden},
		expiresAt: tvCodeEndingIn(time.Minute),
	}
	api, path := tvSignInWith(t, fake)
	_, err := api.FreshToken(context.Background(), path, "", "Pilot A")
	if err == nil || !strings.Contains(err.Error(), "status 403") {
		t.Fatalf("a real refusal gave %v, want a clear 403", err)
	}
	if got := fake.finishes.Load(); got != 1 {
		t.Errorf("the code was collected %d times, want the refusal once", got)
	}
}

func TestTVSignInStopsRetryingWhenTheCodeEnds(t *testing.T) {
	fake := &tvServer{
		answers:   []int{http.StatusBadGateway},
		expiresAt: tvCodeEndingIn(150 * time.Millisecond),
	}
	api, path := tvSignInWith(t, fake)
	_, err := api.FreshToken(context.Background(), path, "", "Pilot A")
	if err == nil || !strings.Contains(err.Error(), "status 502") || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("502 past the code's end gave %v, want the 502 and why it stopped", err)
	}
	if got := fake.finishes.Load(); got != 1 {
		t.Errorf("the code was collected %d times, want no retry past its end", got)
	}
}

func TestTVSignInStillStartsAgainWhenTheCodeEndsUnapproved(t *testing.T) {
	fake := &tvServer{
		answers:   []int{http.StatusUnauthorized, http.StatusCreated},
		expiresAt: tvCodeEndingIn(time.Minute),
	}
	api, path := tvSignInWith(t, fake)
	token, err := api.FreshToken(context.Background(), path, "", "Pilot A")
	if err != nil {
		t.Fatal(err)
	}
	if token != "pilot-credential" {
		t.Errorf("the sign-in gave %q, want the second code's credential", token)
	}
	if got := fake.starts.Load(); got != 2 {
		t.Errorf("the TV started %d times, want a new code after sign-in-ended", got)
	}
}

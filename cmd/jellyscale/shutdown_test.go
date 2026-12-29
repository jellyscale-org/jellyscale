package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"jellyscale/internal/contract"
)

// A stuck handler that blocks past the drain timeout has its request context
// cancelled and its connection closed so drainAndStopWith finishes and runs
// cleanup instead of hanging.
func TestDrainAndStopCancelsStuckRequestOnTimeout(t *testing.T) {
	server, err := contract.New(&contract.Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()

	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()

	started := make(chan struct{})
	aborted := make(chan struct{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &http.Server{
		BaseContext: func(net.Listener) context.Context { return reqCtx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(aborted)
		}),
	}
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- httpServer.Serve(listener) }()

	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		resp, err := http.Get("http://" + listener.Addr().String() + "/stuck")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started

	cleaned := false
	drainAndStopWith(server, httpServer, cancelRequests, serveErrors, 0, 50*time.Millisecond, 500*time.Millisecond, func(context.Context) {
		cleaned = true
	})

	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("stuck handler context was not cancelled after drain timeout")
	}
	if !cleaned {
		t.Fatal("cleanup did not run after aborting stuck handler")
	}
	if server.IsReady() {
		t.Fatal("server remained ready after drainAndStopWith")
	}
	<-clientDone
}

// waitBounded returns when ctx ends even if the wrapped cleanup step blocks
// indefinitely (such as closing a pool against a blackholed database).
func TestWaitBoundedStopsWaitingOnContextDone(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitBounded(ctx, "blocked step", func() { <-release })
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waitBounded did not return when context expired")
	}
}

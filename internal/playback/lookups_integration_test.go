//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// The limits on people who aren't signed in still hold: links a replica has not
// accepted wait for one of eight lookups at a time and are refused as too busy
// when none comes free within the wait, while a link the replica has accepted
// is served without waiting for one.
//
// The replica runs in the check's own process so that its lookups can be held
// at the gate, at production timings.
func TestUnknownLinksWaitForALookupAndNeverDelayAnAcceptedLink(t *testing.T) {
	deploy := started(t, map[string][]byte{"Short Tide (2004).mkv": clip(t, ".mkv", "red", 180)})
	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	replica := deploy.streamInProcess(proxy)
	accepted := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Short Tide"), "device": phone()})
	if got := fetch(t, replica, accepted.Link, map[string]string{"Range": "bytes=0-99"}); got.status != http.StatusPartialContent {
		t.Fatalf("the link before the flood: status %d %s", got.status, got.body)
	}

	acceptedSum := sha256.Sum256([]byte(secretOf(t, accepted.Link)))
	acceptedHex := []byte(hex.EncodeToString(acceptedSum[:]))
	var held atomic.Int32
	open := proxy.HoldStatements(
		func(sent []byte) bool {
			return bytes.Contains(sent, []byte("FROM playbacks WHERE link_hash")) && !bytes.Contains(sent, acceptedHex)
		},
		func() { held.Add(1) },
	)
	t.Cleanup(open)
	const flood, slots = 30, 8
	answers := make(chan answer, flood)
	var answered atomic.Int32
	for range flood {
		link := unknownLink(t)
		go func() {
			got := fetchFromAnother(replica, link)
			answered.Add(1)
			answers <- got
		}()
	}
	waitFor(t, "every lookup slot to be held", func() bool { return held.Load() == slots })
	if got := fetch(t, replica, accepted.Link, map[string]string{"Range": "bytes=100-199"}); got.status != http.StatusPartialContent {
		t.Errorf("an accepted link while every lookup slot is held: %d %s, want 206", got.status, got.body)
	}
	waitFor(t, "every link without a lookup slot to be answered", func() bool { return answered.Load() == flood-slots })
	if got := held.Load(); got != slots {
		t.Errorf("%d lookups ran at once, want %d", got, slots)
	}
	open()

	busy, ended := 0, 0
	for range flood {
		got := <-answers
		switch got.status {
		case http.StatusTooManyRequests:
			wantRefused(t, "a link with no lookup slot", got, http.StatusTooManyRequests, "too-busy", "retry")
			busy++
		case http.StatusGone:
			wantRefused(t, "an unknown link once looked up", got, http.StatusGone, "playback-ended", "play-again")
			ended++
		default:
			t.Errorf("an unknown link: %d %s", got.status, got.body)
		}
	}
	if busy != flood-slots || ended != slots {
		t.Errorf("of %d unknown links, %d were too busy and %d looked up; want %d and %d", flood, busy, ended, flood-slots, slots)
	}
}

// streamInProcess runs a stream replica in-process against proxy, on the
// rig's database and films, and returns its address.
func (deploy *rig) streamInProcess(proxy *testenv.DBProxy) string {
	t := deploy.t
	t.Helper()
	settings, err := pgxpool.ParseConfig(proxy.DSN())
	if err != nil {
		t.Fatal(err)
	}
	settings.ConnConfig.Database = deploy.db.Name
	settings.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	settings.MaxConns = db.DefaultMaxConns
	pool, err := pgxpool.NewWithConfig(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	server, err := contract.New(&contract.Dependencies{
		DB: pool, PublicAddress: deploy.base, Role: "stream",
		Playback:       &playbacks.Service{Pool: pool, Silence: playbacks.Silence},
		Stores:         map[string]store.Store{"films": store.NewPosix(deploy.films)},
		SendProgress:   30 * time.Second,
		LinkLookupWait: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	httpServer, conns := contract.NewHTTPServer(server, contract.ServerLimits{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(conns.Wrap(listener)) }()
	t.Cleanup(func() {
		_ = httpServer.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the replica in the check's process stopped: %v", err)
		}
	})
	return "http://" + listener.Addr().String()
}

// fetchFromAnother is fetch for a goroutine of the check's own, which can't end
// the check: a request that gets no answer is answered status 0.
func fetchFromAnother(base, link string) answer {
	response, err := appClient.Get(base + link)
	if err != nil {
		return answer{body: []byte(err.Error())}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return answer{body: []byte(err.Error())}
	}
	return answer{status: response.StatusCode, header: response.Header, body: body}
}

// waitFor waits for a state the check's own requests reach. Only a hang ends it.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(hangBound)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within %v", what, hangBound)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

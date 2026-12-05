//go:build integration

package playback_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// Anyone may ask for posters, and a flood of them leaves the database
// connections a film being played needs: a replica looks up at most four
// posters at once, and the rest wait for a turn, then are too busy. Each poster
// lookup here holds one of the replica's 16 database connections for as long as
// the check likes, as a slow database makes it do; the other requests wait 1 s
// for a turn, not production's 10 s.
//
// The replica runs in the check's own process so that its lookups can be held.
func TestAFilmKeepsPlayingWhileAnyoneFloodsPosters(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Short Tide (2004).mkv": clip(t, ".mkv", "red", 180),
		"Short Tide (2004).jpg": []byte("a poster, as far as the check needs"),
	})
	var holding atomic.Bool
	var held atomic.Int32
	release := make(chan struct{})
	replica := deploy.streamWithPosters(func(pool *pgxpool.Pool) {
		if !holding.Load() {
			return
		}
		conn, err := pool.Acquire(context.Background())
		if err != nil {
			return
		}
		defer conn.Release()
		held.Add(1)
		<-release
	})
	open := sync.OnceFunc(func() { close(release) })
	t.Cleanup(open)
	film := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Short Tide"), "device": phone()})
	if got := fetch(t, replica, film.Link, map[string]string{"Range": "bytes=0-99"}); got.status != http.StatusPartialContent {
		t.Fatalf("the film before the flood: status %d %s", got.status, got.body)
	}
	poster := deploy.posterLink("Short Tide")

	holding.Store(true)
	const flood, lookups = 40, 4
	answers := make(chan answer, flood)
	var answered atomic.Int32
	for range flood {
		go func() {
			got := fetchFromAnother(replica, poster)
			answered.Add(1)
			answers <- got
		}()
	}
	waitFor(t, "the poster lookups to hold their connections", func() bool { return held.Load() >= lookups })
	if got := fetch(t, replica, film.Link, map[string]string{"Range": "bytes=100-199"}); got.status != http.StatusPartialContent {
		t.Errorf("the film while posters are flooded: %d %s, want 206", got.status, got.body)
	}
	waitFor(t, "every poster request without a lookup to be answered", func() bool { return answered.Load() == flood-lookups })
	if got := held.Load(); got != lookups {
		t.Errorf("%d poster lookups held a connection at once, want %d", got, lookups)
	}
	open()

	busy, sent := 0, 0
	for range flood {
		got := <-answers
		switch got.status {
		case http.StatusTooManyRequests:
			wantRefused(t, "a poster with no lookup", got, http.StatusTooManyRequests, "too-busy", "retry")
			busy++
		case http.StatusOK:
			sent++
		default:
			t.Errorf("a poster: %d %s", got.status, got.body)
		}
	}
	if busy != flood-lookups || sent != lookups {
		t.Errorf("of %d posters, %d were too busy and %d sent; want %d and %d", flood, busy, sent, flood-lookups, lookups)
	}
}

// posterLink is the poster link the Films list gives the one film named name.
func (deploy *rig) posterLink(name string) string {
	deploy.t.Helper()
	var list struct {
		Films []struct {
			Name   string  `json:"name"`
			Poster *string `json:"poster"`
		} `json:"films"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/films?sort=name&limit=200", deploy.credential, nil), http.StatusOK, &list)
	for _, film := range list.Films {
		if film.Name == name && film.Poster != nil {
			return *film.Poster
		}
	}
	deploy.t.Fatalf("the Films list gives %q no poster", name)
	return ""
}

// streamWithPosters runs a stream replica in the check's own process, on the
// rig's database and films with production's 16 database connections, with gate
// called inside each poster lookup slot before the lookup, and returns its
// address.
func (deploy *rig) streamWithPosters(gate func(*pgxpool.Pool)) string {
	t := deploy.t
	t.Helper()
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
	server, err := contract.New(&contract.Dependencies{
		DB: pool, PublicAddress: deploy.base, Role: "stream",
		Playback:         &playbacks.Service{Pool: pool, Silence: playbacks.Silence},
		Stores:           map[string]store.Store{"films": store.NewPosix(deploy.films)},
		SendProgress:     30 * time.Second,
		Posters:          contract.NewPosterLimits(contract.PosterSends, time.Second, 0),
		PosterLookupGate: func() { gate(pool) },
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	httpServer, conns := contract.NewHTTPServer(server, contract.ServerLimits{Role: "stream"})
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

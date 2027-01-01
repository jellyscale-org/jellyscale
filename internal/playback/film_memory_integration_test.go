//go:build integration

package playback_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"jellyscale/internal/contract"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
)

// hugeFilm is a film of any length that takes no room anywhere.
type hugeFilm struct {
	store.Store
	size int64
}

func (f hugeFilm) Stat(_ context.Context, key string) (store.Object, error) {
	return store.Object{Key: key, Size: f.size, ETag: "v1"}, nil
}

func (f hugeFilm) Open(ctx context.Context, key string, from int64, _ string) (io.ReadCloser, store.Object, error) {
	object, err := f.Stat(ctx, key)
	return io.NopCloser(io.LimitReader(endlessZeros{}, f.size-from)), object, err
}

type endlessZeros struct{}

func (endlessZeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// sinkWriter takes a response and keeps none of it.
type sinkWriter struct {
	header http.Header
	sent   int64
}

func (w *sinkWriter) Header() http.Header { return w.header }
func (w *sinkWriter) WriteHeader(int)     {}
func (w *sinkWriter) Write(p []byte) (int, error) {
	w.sent += int64(len(p))
	return len(p), nil
}

// The stream role shares its memory with everyone watching, so sending a film
// must not take memory that follows the film's size.
func TestSendingAFilmTakesNoMemoryThatFollowsItsSize(t *testing.T) {
	r := startReplica(t)
	const size = 256 << 20
	link := r.play(playbacks.Plan{
		Location: "films", Key: "film.mkv", Token: "v1", Size: size, Extension: ".mkv", MimeType: "video/x-matroska",
	})
	server, err := contract.New(&contract.Dependencies{
		DB: r.pool, PublicAddress: "http://127.0.0.1", Role: "stream", Playback: r.service,
		Stores:       map[string]store.Store{"films": hugeFilm{size: size}},
		SendProgress: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()

	answer := &sinkWriter{header: http.Header{}}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, link+"film.mkv", nil))
	runtime.ReadMemStats(&after)

	if answer.sent != size {
		t.Fatalf("sent %d of %d bytes", answer.sent, size)
	}
	// Everything else the process does in the meantime is counted too.
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 32 {
		t.Errorf("sending a 256 MiB film allocated %d MiB, want at most 32", got)
	}
}

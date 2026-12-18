//go:build integration

package playback_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"jellyscale/internal/contract"
	"jellyscale/internal/store"
)

// filmsLocation is a films location whose Stat answers as stat says; its other
// calls are the folder's own.
type filmsLocation struct {
	store.Store
	stat func(ctx context.Context) error
}

func (films filmsLocation) Stat(ctx context.Context, _ string) (store.Object, error) {
	return store.Object{}, films.stat(ctx)
}

// serverOver is the replica's server with its films in files.
func (r *replica) serverOver(files store.Store) *contract.Server {
	r.t.Helper()
	server, err := contract.New(&contract.Dependencies{
		DB: r.pool, PublicAddress: "http://127.0.0.1", Role: "stream", Playback: r.service,
		Stores:       map[string]store.Store{"films": files},
		SendProgress: 30 * time.Second,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	server.Ready()
	return server
}

// A viewer who leaves while the film's location is being asked is not there to
// be told it did not answer: nothing is sent to them.
func TestAViewerWhoLeavesWhileTheFilmIsLookedUpIsNotAnswered(t *testing.T) {
	r := startReplica(t)
	link := r.play(r.filmPlan())
	asked := make(chan struct{})
	server := r.serverOver(filmsLocation{Store: store.NewPosix(r.films), stat: func(ctx context.Context) error {
		close(asked)
		<-ctx.Done() // The location answers only when the request ends.
		return ctx.Err()
	}})
	viewer, leave := context.WithCancel(context.Background())
	t.Cleanup(leave)
	recorder, answered := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(answered)
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, link+"film.mkv", nil).WithContext(viewer))
	}()
	select {
	case <-asked:
	case <-answered:
		t.Fatalf("the request was answered before its film's location was asked: %d %s", recorder.Code, recorder.Body)
	}
	leave()
	<-answered
	if recorder.Code != http.StatusOK || recorder.Body.Len() != 0 {
		t.Errorf("a viewer who left while the film's location was asked was answered %d %s, want nothing", recorder.Code, recorder.Body)
	}
}

// A location that fails while the viewer waits is still answered unavailable:
// it is leaving that goes unanswered, not failing.
func TestAFilmIsAnsweredUnavailableWhenItsLocationFailsForAViewerWhoWaits(t *testing.T) {
	r := startReplica(t)
	link := r.play(r.filmPlan())
	server := r.serverOver(filmsLocation{Store: store.NewPosix(r.films), stat: func(context.Context) error {
		return errors.New("the disk failed")
	}})
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, link+"film.mkv", nil))
	wantRefused(t, "a film whose location failed", answer{status: recorder.Code, body: recorder.Body.Bytes()},
		http.StatusServiceUnavailable, "unavailable", "retry")
}

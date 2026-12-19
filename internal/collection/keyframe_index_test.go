package collection_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// A keyframe index that could not be read is an error, not a film without one:
// the first is a reason to ask again, the second ends a playback.
func TestAKeyframeIndexThatCouldNotBeReadIsAnError(t *testing.T) {
	// A pool opens no connection until it is asked for one, and a caller that has
	// already given up is never answered, so no Postgres is reached.
	pool, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	gaveUp, cancel := context.WithCancel(context.Background())
	cancel()
	version := uuid.NewString()
	for name, read := range map[string]func() ([]int64, int64, error){
		"the version's index": func() ([]int64, int64, error) { return collection.KeyframeIndex(gaveUp, pool, version) },
		"the dropped index":   func() ([]int64, int64, error) { return collection.DroppedKeyframeIndex(gaveUp, pool, version) },
	} {
		if keyframes, end, err := read(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s, read by a caller that gave up: %v, %d keyframes, end %d; want its cancellation", name, err, len(keyframes), end)
		}
	}
}

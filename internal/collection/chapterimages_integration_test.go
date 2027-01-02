//go:build integration

package collection_test

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

func TestChapterPicturesUseTheCheckedReadingsChaptersAndPicture(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	const key = "Chaptered (2001).mp4"
	deploy.put("films", key, markedFilm(t, ".mp4"))
	deploy.startOn()
	found := deploy.awaitRead("films", key)
	if len(found.chapters(t)) != 3 {
		t.Fatalf("the reading has %d chapters; want three", len(found.chapters(t)))
	}

	cfg, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = deploy.db.Name
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var sourceID string
	if err := conn.QueryRow(context.Background(), "SELECT id::text FROM media_sources WHERE store_key = $1", key).Scan(&sourceID); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	settings := library.ChapterSettings{Locations: []string{"films"}}
	if err := library.EnqueueChapterImages(ctx, pool, settings); err != nil {
		t.Fatal(err)
	}
	if queued := deploy.number("SELECT count(*) FROM subtitle_jobs WHERE kind = 'chapters' AND state = 'queued'"); queued != 1 {
		t.Fatalf("%d chapter jobs queued; want one from the checked reading", queued)
	}
	open := func(name string) (store.Store, error) {
		placed, ok := deploy.places[name]
		if !ok {
			return nil, fmt.Errorf("no test store named %q", name)
		}
		return placed.remote, nil
	}
	sources := &library.Sources{Pool: pool, Made: "made"}
	if err := library.SyncChapterImages(ctx, sources, sourceID, settings, open, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	var keys []string
	if err := conn.QueryRow(ctx, "SELECT keys FROM chapter_images WHERE source_id = $1", sourceID).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 3 {
		t.Fatalf("the job stored %d chapter pictures; want three", len(keys))
	}
	for index, key := range keys {
		if key == "" {
			t.Errorf("chapter %d has no picture", index)
		}
	}
}

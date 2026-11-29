// Package librarytest stores what the engine reads of the films in a store, for
// tests that need films as workers find them. It reads each film with the
// engine's own reading, and is not a scanner: a film is known by its key, and
// one that has gone is removed at once.
package librarytest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/library/librarytest/storetest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

var filmExtensions = []string{".mkv", ".mp4", ".ts"}

// Library is the films of one store, and the store of what is made from them. A
// test may replace Media to watch what reading the films asks of the store.
type Library struct {
	ID                  string
	Media, Assets       store.Store
	MediaURI, AssetsURI string
	// ChapterImages says whether the films are to have chapter pictures.
	ChapterImages bool
	pool          *pgxpool.Pool
	// folders is what each film's folder held when the film was last read.
	folders map[string]string
}

// New opens the two stores.
func New(t testing.TB, pool *pgxpool.Pool, mediaURI, assetsURI string, chapterImages bool) *Library {
	t.Helper()
	films, err := storetest.Open(mediaURI)
	if err != nil {
		t.Fatal(err)
	}
	assets, err := storetest.Open(assetsURI)
	if err != nil {
		t.Fatal(err)
	}
	return &Library{ID: uuid.NewString(), Media: films, Assets: assets, MediaURI: mediaURI, AssetsURI: assetsURI,
		ChapterImages: chapterImages, pool: pool, folders: map[string]string{}}
}

// Read brings the rows up to date with the media store and queues the chapter
// image jobs. A film is read when its row is gone or its folder has changed. A
// film keeps its id, which is its item's and its source's, while its key stays.
func (l *Library) Read(t testing.TB) {
	t.Helper()
	if err := l.read(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (l *Library) read(ctx context.Context) error {
	objects, _, err := l.Media.List(ctx, "")
	if err != nil {
		return err
	}
	folders := map[string][]store.Object{}
	for _, object := range objects {
		folders[path.Dir(object.Key)] = append(folders[path.Dir(object.Key)], object)
	}
	ids := []string{}
	for _, object := range objects {
		if !slices.Contains(filmExtensions, strings.ToLower(path.Ext(object.Key))) {
			continue
		}
		id := uuid.NewSHA1(uuid.MustParse(l.ID), []byte(object.Key)).String()
		ids = append(ids, id)
		if err := l.readFilm(ctx, id, object, folders[path.Dir(object.Key)]); err != nil {
			return fmt.Errorf("%s: %w", object.Key, err)
		}
	}
	if _, err := l.pool.Exec(ctx, "DELETE FROM items WHERE id IN (SELECT item_id FROM media_sources WHERE location = $1) AND id::text <> ALL($2)", l.MediaURI, ids); err != nil {
		return err
	}
	return library.EnqueueChapterImages(ctx, l.pool, l.ChapterImages)
}

func (l *Library) readFilm(ctx context.Context, id string, film store.Object, folder []store.Object) error {
	var old []media.MediaStream
	var counter int
	err := l.pool.QueryRow(ctx, "SELECT streams, next_index FROM media_sources WHERE id = $1", id).Scan(&old, &counter)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	held := fmt.Sprint(folder)
	if err == nil && l.folders[film.Key] == held {
		return nil
	}
	log := slog.New(slog.DiscardHandler)
	probe, err := library.ReadFilm(ctx, l.Media, film, log)
	if err != nil {
		return err
	}
	streams, next, _ := library.ListSidecars(ctx, l.Media, film, folder, probe.Streams, old, counter, log)
	err = pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO items (id, run_time_ticks) VALUES ($1, $2)
			ON CONFLICT (id) DO UPDATE SET run_time_ticks = excluded.run_time_ticks`, id, probe.RunTimeTicks); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM media_sources WHERE id = $1", id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO media_sources (id, item_id, store_key, size, object_etag, container, streams, keyframes, video_end, next_index, chapters, image_cues, location)
			VALUES ($1, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			id, film.Key, film.Size, film.ETag, probe.Container, streams, probe.Keyframes, probe.VideoEnd, next, probe.Chapters, probe.ImageCues, l.MediaURI)
		return err
	})
	if err == nil {
		l.folders[film.Key] = held
	}
	return err
}
